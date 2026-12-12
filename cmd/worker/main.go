// Command worker 定时关单和执行模拟退款，收到 SIGTERM 后等待当前批次完成。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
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
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "配置文件路径（也可用 RT_CONFIG）")
	healthAddr := flag.String("health-addr", "", "仅监听健康探针的地址，默认关闭")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	log := logger.New(os.Stdout, cfg.Log.Level, cfg.Log.Format,
		"service", cfg.App.Name, "component", "worker", "env", cfg.App.Env, "version", version)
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

	orders := order.NewService(inventory.NewService(), cfg.Order.PayTimeout)
	payments := payment.NewService(orders)
	orders.SetPaymentCloser(payments)
	// 停止调度与取消在途事务分开，只有超过退出时限才中断当前批次。
	work, cancelWork := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWork()
	var wg sync.WaitGroup
	var probeErr error
	if *healthAddr != "" {
		checker := health.New(2 * time.Second)
		deps.RegisterHealthChecks(checker)
		engine := httpserver.NewEngine(cfg.App.Env, log)
		checker.Register(engine, version)
		httpCfg := cfg.HTTP
		httpCfg.Addr = *healthAddr
		probes := httpserver.New(httpCfg, engine, log)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := probes.Run(ctx, cfg.App.ShutdownTimeout); err != nil {
				probeErr = fmt.Errorf("worker probes: %w", err)
				stop() // 探针监听失败时停止调度，等待当前批次退出。
			}
		}()
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		runRefunds(ctx, work, deps, payments)
	}()
	go func() {
		defer wg.Done()
		runExpiry(ctx, work, deps, orders)
	}()
	go func() {
		defer wg.Done()
		heartbeat(ctx, deps, 30*time.Second)
	}()
	log.Info("worker started")

	<-ctx.Done()
	log.Info("waiting for in-flight jobs", "timeout", cfg.App.ShutdownTimeout.String())
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		log.Info("worker stopped")
		return probeErr
	case <-time.After(cfg.App.ShutdownTimeout):
		cancelWork()
		log.Warn("worker shutdown timed out")
	}
	return nil
}

// heartbeat 定期检查 RabbitMQ 连接。
func heartbeat(ctx context.Context, d *app.Deps, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := d.MQ.Ping(ctx); err != nil {
				d.Log.Warn("rabbitmq unavailable", "error", err)
			}
		}
	}
}
