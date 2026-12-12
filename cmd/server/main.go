// Command server 启动 HTTP API 服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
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

	srv := httpserver.New(cfg.HTTP, engine, log)
	if err := srv.Run(serveCtx, cfg.App.ShutdownTimeout); err != nil {
		return err
	}
	log.Info("server stopped")
	return nil
}
