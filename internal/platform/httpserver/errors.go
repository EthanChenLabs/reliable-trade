package httpserver

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

// Error 是可直接返回给客户端的业务错误：HTTP 状态码 + 稳定的错误码 + 可读信息。
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// NewError 创建业务错误。
func NewError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// 常用错误。
var (
	ErrNotFound = NewError(http.StatusNotFound, "NOT_FOUND", "resource not found")
)

// WriteError 把 *Error 按其状态码返回；锁等待超时或死锁返回 503 BUSY（事务已回滚，客户端可原样重试）；
// 数据库连接类错误（断连、拒绝连接、连接数已满、超时）返回 503 DB_UNAVAILABLE，客户端用同一个
// Idempotency-Key 重试；其他错误记录日志并返回 500，不向客户端暴露细节。
func WriteError(c *gin.Context, err error) {
	var e *Error
	if errors.As(err, &e) {
		c.AbortWithStatusJSON(e.Status, gin.H{"code": e.Code, "message": e.Message})
		return
	}
	if database.IsDeadlock(err) {
		metrics.DBLockConflicts.WithLabelValues(routeOf(c)).Inc()
		logger.FromContext(c.Request.Context()).Warn("request hit lock contention", "error", err, "route", c.FullPath())
		c.Header("Retry-After", "1")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"code": "BUSY", "message": "resource busy, retry later"})
		return
	}
	if database.IsUnavailable(err) {
		metrics.DBUnavailable.WithLabelValues(routeOf(c)).Inc()
		logger.FromContext(c.Request.Context()).Error("database unavailable", "error", err, "route", c.FullPath())
		c.Header("Retry-After", "2")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"code": "DB_UNAVAILABLE", "message": "database unavailable, retry later"})
		return
	}
	logger.FromContext(c.Request.Context()).Error("request failed", "error", err, "route", c.FullPath())
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "INTERNAL", "message": "internal error"})
}

// ErrorCode 返回 WriteError 对该错误会使用的 HTTP 状态码与错误码，供业务指标分类。
func ErrorCode(err error) (int, string) {
	var e *Error
	switch {
	case errors.As(err, &e):
		return e.Status, e.Code
	case database.IsDeadlock(err):
		return http.StatusServiceUnavailable, "BUSY"
	case database.IsUnavailable(err):
		return http.StatusServiceUnavailable, "DB_UNAVAILABLE"
	default:
		return http.StatusInternalServerError, "INTERNAL"
	}
}
