// Package httpserver 组装 Gin 引擎与 http.Server，并实现优雅退出。
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// NewEngine 创建带公共中间件的 Gin 引擎。
func NewEngine(env string, log *slog.Logger) *gin.Engine {
	if env == "local" || env == "dev" {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
	gin.DefaultWriter = io.Discard // 路由注册日志不走 stdout，统一用 slog
	r := gin.New()
	r.HandleMethodNotAllowed = true
	_ = r.SetTrustedProxies(nil) // 默认不信任 X-Forwarded-For；接入网关后按需配置
	r.Use(RequestID(log), Metrics("/healthz", "/readyz", "/metrics"), AccessLog("/healthz", "/readyz"), Recovery())
	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"code": "NOT_FOUND", "message": "route not found"})
	})
	return r
}

// Server 包装 http.Server。
type Server struct {
	srv *http.Server
	log *slog.Logger
	// abort 取消所有请求 context 的父 context，只在优雅关闭超时后调用。
	abort context.CancelFunc
}

// New 创建 Server。
func New(cfg config.HTTPConfig, h http.Handler, log *slog.Logger) *Server {
	base, abort := context.WithCancel(context.Background())
	return &Server{
		srv: &http.Server{
			Addr:              cfg.Addr,
			Handler:           h,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout,
			ReadTimeout:       cfg.ReadTimeout,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       cfg.IdleTimeout,
			BaseContext:       func(net.Listener) context.Context { return base },
		},
		log:   log,
		abort: abort,
	}
}

// Run 启动监听，阻塞直到 ctx 取消，然后在 timeout 内优雅关闭：
// 停止接收新连接，等待在途请求完成；超时则取消剩余请求并返回错误。
func (s *Server) Run(ctx context.Context, timeout time.Duration) error {
	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln, timeout)
}

// Serve 与 Run 相同，但使用调用方提供的监听器（测试用随机端口）。
func (s *Server) Serve(ctx context.Context, ln net.Listener, timeout time.Duration) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http server listening", "addr", ln.Addr().String())
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s.log.Info("http server shutting down", "timeout", timeout.String())
	if err := s.srv.Shutdown(sctx); err != nil {
		// 超时仍有请求未完成：强制关闭连接，取消这些请求的 context，
		// 让其中的数据库事务回滚，而不是在连接池关闭后留下半处理状态。
		s.log.Warn("http server shutdown timed out, closing remaining connections", "error", err)
		s.abort()
		_ = s.srv.Close()
		return fmt.Errorf("httpserver: graceful shutdown: %w", err)
	}
	return <-errCh
}
