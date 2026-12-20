// Command worker 定时关单和执行模拟退款，收到 SIGTERM 后等待当前批次完成。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/health"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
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
	healthAddr := flag.String("health-addr", "", "健康探针与 /metrics 的监听地址，默认关闭")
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

	reg := metrics.Init(version, "worker")
	if err := deps.RegisterMetrics(reg); err != nil {
		return err
	}

	orders := order.NewService(inventory.NewService(), cfg.Order.PayTimeout)
	payments := payment.NewService(orders)
	orders.SetPaymentCloser(payments)
	// 停止调度与取消在途事务分开，只有超过退出时限才中断当前批次。
	work, cancelWork := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWork()
	// 探针在任务全部退出后才关闭：停机期间 /healthz 保持 200，避免 liveness 在排空批次时误杀；
	// /readyz 收到信号即返回 503。
	probeCtx, stopProbes := context.WithCancel(context.Background())
	defer stopProbes()
	var probeWG sync.WaitGroup
	var probeErr error
	var checker *health.Checker
	if *healthAddr != "" {
		checker = health.New(2 * time.Second)
		deps.RegisterHealthChecks(checker)
		engine := httpserver.NewEngine(cfg.App.Env, log)
		checker.Register(engine, version)
		// 探针端口同时提供 /metrics；worker 没有业务路由，该端口不对外暴露。
		engine.GET("/metrics", gin.WrapH(reg.Handler()))
		httpCfg := cfg.HTTP
		httpCfg.Addr = *healthAddr
		probes := httpserver.New(httpCfg, engine, log)
		probeWG.Add(1)
		go func() {
			defer probeWG.Done()
			if err := probes.Run(probeCtx, 2*time.Second); err != nil {
				probeErr = fmt.Errorf("worker probes: %w", err)
				stop() // 探针监听失败时停止调度，等待当前批次退出。
			}
		}()
	}
	if err := outbox.EnsureTopology(ctx, deps.MQ, orderNotifierSpec(deps), refundExecutorSpec(deps)); err != nil {
		log.Warn("declare rabbitmq topology at startup failed, consumers will retry", "error", err)
	}

	var wg sync.WaitGroup
	wg.Add(6)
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
		runOutboxRelay(ctx, work, deps, version)
	}()
	go func() {
		defer wg.Done()
		runOrderNotifier(ctx, work, deps)
	}()
	go func() {
		defer wg.Done()
		runRefundConsumer(ctx, work, deps, payments)
	}()
	go func() {
		defer wg.Done()
		heartbeat(ctx, deps, 30*time.Second)
	}()
	log.Info("worker started")

	<-ctx.Done()
	if checker != nil {
		checker.SetDraining()
	}
	log.Info("waiting for in-flight jobs", "timeout", cfg.App.ShutdownTimeout.String())
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	var shutdownErr error
	select {
	case <-done:
		log.Info("worker stopped")
	case <-time.After(cfg.App.ShutdownTimeout):
		// 取消当前事务后仍等它们回滚完成，再关闭连接池，避免留下半处理状态。
		cancelWork()
		log.Warn("worker shutdown timed out, canceling in-flight jobs", "grace", abortGrace.String())
		select {
		case <-done:
			log.Warn("in-flight jobs canceled")
		case <-time.After(abortGrace):
			log.Error("in-flight jobs did not stop after cancel")
		}
		shutdownErr = errors.New("worker shutdown timed out")
	}
	stopProbes()
	probeWG.Wait()
	return errors.Join(shutdownErr, probeErr)
}

// abortGrace 是退出超时、取消在途事务后，等待其回滚的时间。
// K8s 终止宽限期需覆盖 preStop + ShutdownTimeout + abortGrace。
const abortGrace = 5 * time.Second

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
