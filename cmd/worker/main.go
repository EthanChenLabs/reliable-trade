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
	log.Info("shutdown signal received, waiting for in-flight jobs", "timeout", cfg.App.ShutdownTimeout.String())
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		log.Info("worker stopped")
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
