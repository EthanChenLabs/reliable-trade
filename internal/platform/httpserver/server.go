// Package httpserver 组装 Gin 引擎与 http.Server，并实现优雅退出。
package httpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
	r.Use(RequestID(log), AccessLog("/healthz", "/readyz"), Recovery())
	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"code": "NOT_FOUND", "message": "route not found"})
	})
	return r
}

// Server 包装 http.Server。
type Server struct {
	srv *http.Server
	log *slog.Logger
}

// New 创建 Server。
func New(cfg config.HTTPConfig, h http.Handler, log *slog.Logger) *Server {
	return &Server{
		srv: &http.Server{
			Addr:              cfg.Addr,
			Handler:           h,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout,
			ReadTimeout:       cfg.ReadTimeout,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       cfg.IdleTimeout,
		},
		log: log,
	}
}

// Run 启动监听，阻塞直到 ctx 取消，然后在 timeout 内优雅关闭：
// 停止接收新连接，等待在途请求完成。
func (s *Server) Run(ctx context.Context, timeout time.Duration) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http server listening", "addr", s.srv.Addr)
		if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
		return err
	}
	return <-errCh
}
