// Command server 启动 HTTP API 服务。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/health"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/user"
)

// version 在构建时通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "配置文件路径（也可用 RT_CONFIG）")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	log := logger.New(os.Stdout, cfg.Log.Level, cfg.Log.Format,
		"service", cfg.App.Name, "component", "server", "env", cfg.App.Env, "version", version)
	slog.SetDefault(log)
	if f := cfg.Order.DrillFault; f.Mode != "" {
		log.Warn("order drill fault enabled", "mode", f.Mode, "percent", f.Percent, "delay", f.Delay)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps, closeDeps, err := app.Open(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeDeps(); err != nil {
			log.Error("close dependencies", "error", err)
		}
	}()

	reg := metrics.Init(version, "server")
	if err := deps.RegisterMetrics(reg); err != nil {
		return err
	}

	checker := health.New(2 * time.Second)
	deps.RegisterHealthChecks(checker)

	engine := httpserver.NewEngine(cfg.App.Env, log)
	engine.Use(checker.CloseWhenUnready())
	checker.Register(engine, version)
	api := engine.Group("/api/v1")
	inv := inventory.New(deps)
	ord := order.New(deps, inv.Service())
	pay := payment.New(deps, ord.Service())
	ord.Service().SetPaymentCloser(pay.Service())
	users := user.New(deps)
	users.RegisterRoutes(engine.Group("/v1"))
	modules := []app.Module{users, inv, ord, pay}
	for _, m := range modules {
		m.RegisterRoutes(api)
		log.Debug("module registered", "module", m.Name())
	}

	// 收到信号后：先让 /readyz 返回 503 并等待 DrainDelay，确保上游摘流，再关闭监听、等待在途请求。
	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	go func() {
		<-ctx.Done()
		log.Info("shutdown signal received, draining", "drain_delay", cfg.App.DrainDelay.String())
		checker.SetDraining()
		time.Sleep(cfg.App.DrainDelay)
		cancelServe()
	}()

	// /metrics 在独立端口提供，不挂在业务引擎上；停机期间保持可抓取，业务服务退出后再关闭。
	metricsCtx, stopMetrics := context.WithCancel(context.Background())
	defer stopMetrics()
	var metricsWG sync.WaitGroup
	var metricsErr error
	if cfg.Metrics.Addr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", reg.Handler())
		metricsCfg := cfg.HTTP
		metricsCfg.Addr = cfg.Metrics.Addr
		ms := httpserver.New(metricsCfg, mux, log)
		metricsWG.Add(1)
		go func() {
			defer metricsWG.Done()
			if err := ms.Run(metricsCtx, 2*time.Second); err != nil {
				metricsErr = fmt.Errorf("metrics server: %w", err)
				stop() // 指标端口监听失败时按正常流程停机，避免实例在不可观测状态下接流量。
			}
		}()
	}

	srv := httpserver.New(cfg.HTTP, engine, log)
	err = srv.Run(serveCtx, cfg.App.ShutdownTimeout)
	stopMetrics()
	metricsWG.Wait()
	if err := errors.Join(err, metricsErr); err != nil {
		return err
	}
	log.Info("server stopped")
	return nil
}
