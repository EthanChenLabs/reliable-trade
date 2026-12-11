package httpserver

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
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

// WriteError 把 *Error 按其状态码返回；其他错误记录日志并返回 500，不向客户端暴露细节。
func WriteError(c *gin.Context, err error) {
	var e *Error
	if errors.As(err, &e) {
		c.AbortWithStatusJSON(e.Status, gin.H{"code": e.Code, "message": e.Message})
		return
	}
	logger.FromContext(c.Request.Context()).Error("request failed", "error", err, "route", c.FullPath())
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "INTERNAL", "message": "internal error"})
}
