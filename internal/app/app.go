// Package app 负责组装基础设施依赖，并定义业务模块的统一接口。
//
// 模块化单体的边界约定：
//   - 每个业务模块（internal/user、order、payment、inventory）只通过自己导出的服务接口被其他模块调用，
//     不直接访问其他模块的表或内部包；
//   - 模块不依赖 cmd/，也不互相依赖仓储实现；跨模块的同事务操作由调用方模块通过显式传入的事务句柄完成；
//   - 本包不导入任何业务模块，装配在 cmd/ 中完成，避免循环依赖。
package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/health"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/mq"
)

// Deps 是各模块共享的基础设施依赖。
type Deps struct {
	Config config.Config
	Log    *slog.Logger
	DB     *gorm.DB
	Redis  *cache.Client
	MQ     *mq.Conn
	// Auth 校验 JWT 并把租户、用户写入 context；需要登录的路由挂 Auth.Middleware()。
	Auth *auth.Verifier
}

// Module 是一个业务模块。
type Module interface {
	// Name 返回模块名，用于日志与路由分组。
	Name() string
	// RegisterRoutes 在 /api/v1 分组下注册本模块的 HTTP 路由。
	RegisterRoutes(rg *gin.RouterGroup)
}

// Open 建立 MySQL、Redis、RabbitMQ 连接。MySQL 或 RabbitMQ 失败会关闭已打开的连接并返回错误；
// Redis 为可降级依赖，启动探测失败不会阻塞进程启动，而是以熔断降级态运行并在恢复后自动切回。
// 返回的 close 函数按打开的逆序关闭连接。
func Open(ctx context.Context, cfg config.Config, log *slog.Logger) (*Deps, func() error, error) {
	verifier, err := auth.NewHS256(cfg.Auth.JWTSecret)
	if err != nil {
		return nil, nil, err
	}
	d := &Deps{Config: cfg, Log: log, Auth: verifier}
	var closers []func() error
	closeAll := func() error {
		var errs []error
		for i := len(closers) - 1; i >= 0; i-- {
			errs = append(errs, closers[i]())
		}
		return errors.Join(errs...)
	}

	db, err := database.Open(ctx, cfg.MySQL, log)
	if err != nil {
		return nil, nil, err
	}
	d.DB = db
	closers = append(closers, func() error { return database.Close(db) })

	rdb := cache.Open(ctx, cfg.Redis, log)
	d.Redis = rdb
	closers = append(closers, rdb.Close)

	conn, err := mq.Dial(cfg.RabbitMQ, log)
	if err != nil {
		_ = closeAll()
		return nil, nil, err
	}
	d.MQ = conn
	closers = append(closers, conn.Close)

	return d, closeAll, nil
}

// RegisterHealthChecks 把各依赖注册到就绪检查。失败详情写日志，不回显给调用方。
// MySQL 与 RabbitMQ 为必须依赖；Redis 为可降级依赖，失败时 /readyz 仍返回 200（status="degraded"）。
func (d *Deps) RegisterHealthChecks(c *health.Checker) {
	c.Add("mysql", d.logged("mysql", func(ctx context.Context) error { return database.Ping(ctx, d.DB) }))
	if d.Redis != nil {
		c.AddOptional("redis", d.logged("redis", d.Redis.Ping))
	}
	c.Add("rabbitmq", d.logged("rabbitmq", d.MQ.Ping))
}

// RegisterMetrics 导出 MySQL 连接池、Redis 降级状态与 RabbitMQ 连接状态指标。
func (d *Deps) RegisterMetrics(r *metrics.Registry) error {
	sqlDB, err := d.DB.DB()
	if err != nil {
		return err
	}
	r.RegisterDB("mysql", sqlDB)
	if d.Redis != nil {
		r.RegisterRedis(d.Redis)
	}
	r.RegisterMQ(d.MQ)
	return nil
}

func (d *Deps) logged(name string, fn health.CheckFunc) health.CheckFunc {
	return func(ctx context.Context) error {
		err := fn(ctx)
		if err != nil {
			d.Log.Warn("readiness check failed", "dependency", name, "error", err)
		}
		return err
	}
}
