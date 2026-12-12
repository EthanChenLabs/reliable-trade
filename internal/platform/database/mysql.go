// Package database 创建 MySQL 连接（GORM + database/sql 连接池）。
package database

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// Open 打开连接池并 Ping 一次。调用方负责在退出时关闭（见 Close）。
func Open(ctx context.Context, cfg config.MySQLConfig, log *slog.Logger) (*gorm.DB, error) {
	dsn, err := SessionDSN(cfg)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{
		Logger:                 newGormLogger(log, cfg.SlowThreshold),
		SkipDefaultTransaction: true, // 事务边界由业务代码显式控制
		DisableAutomaticPing:   true,
		NowFunc:                func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return db, nil
}

// SessionDSN 在 DSN 中加入会话级系统变量（每个新连接建立时由驱动执行 SET）：
//   - wait_timeout = SessionWaitTimeout：应用与 MySQL 网络中断时，服务端收不到断开信号，
//     遗留事务会一直持有行锁；有了它，服务端在连接空闲超时后主动断开并回滚事务。
//   - innodb_lock_wait_timeout = LockWaitTimeout：等锁的请求尽早失败（1205），由调用方重试。
//
// DSN 里已显式写了同名参数时以 DSN 为准。
func SessionDSN(cfg config.MySQLConfig) (string, error) {
	dc, err := gomysql.ParseDSN(cfg.DSN)
	if err != nil {
		return "", fmt.Errorf("parse mysql dsn: %w", err)
	}
	if dc.Params == nil {
		dc.Params = map[string]string{}
	}
	set := func(name string, d time.Duration) {
		if d <= 0 {
			return
		}
		if _, ok := dc.Params[name]; ok {
			return
		}
		dc.Params[name] = strconv.FormatInt(int64(d/time.Second), 10)
	}
	set("wait_timeout", cfg.SessionWaitTimeout)
	set("innodb_lock_wait_timeout", cfg.LockWaitTimeout)
	return dc.FormatDSN(), nil
}

// Close 关闭底层连接池。
func Close(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Ping 用于就绪探针。
func Ping(ctx context.Context, db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}

func newGormLogger(log *slog.Logger, slow time.Duration) gormlogger.Interface {
	return gormlogger.NewSlogLogger(log.With("component", "gorm"), gormlogger.Config{
		SlowThreshold:             slow,
		LogLevel:                  gormlogger.Warn,
		IgnoreRecordNotFoundError: true,
		ParameterizedQueries:      true, // 日志中不输出参数值，避免泄露敏感数据
	})
}
