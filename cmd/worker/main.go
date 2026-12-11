// Command worker 运行后台任务（订单超时关闭、支付过期、对账，以及 V0.4 起的 Outbox 投递与 MQ 消费）。
//
// 当前为骨架：建立依赖连接、周期性心跳，并实现优雅退出——收到 SIGTERM 后不再领取新任务，
// 等待在途任务完成（最长 ShutdownTimeout）再关闭连接。具体任务随计划 §09 第 4 项加入。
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

	var wg sync.WaitGroup
	wg.Add(1)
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
		log.Warn("worker shutdown timed out")
	}
	return nil
}

// heartbeat 是占位任务：定期检查依赖可用性，后续替换为真实的调度循环。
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
