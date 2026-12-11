package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

type userKey struct{}

// WithUserID 返回带用户 ID 的 context（仅鉴权中间件与测试使用）。
func WithUserID(ctx context.Context, id uint64) context.Context {
	return context.WithValue(ctx, userKey{}, id)
}

// UserID 读取当前用户 ID。
func UserID(ctx context.Context) (uint64, bool) {
	id, ok := ctx.Value(userKey{}).(uint64)
	return id, ok && id != 0
}

// Middleware 要求 `Authorization: Bearer <JWT>`，校验通过后把租户与用户写入 request context，
// 并给 context 中的 logger 追加 tenant_id、user_id。失败统一返回 401，不说明原因。
func (v *Verifier) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		raw, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		if !ok || raw == "" {
			abort(c)
			return
		}
		claims, err := v.Verify(strings.TrimSpace(raw))
		if err != nil {
			logger.FromContext(ctx).Info("authentication failed", "reason", err.Error())
			abort(c)
			return
		}
		uid, _ := claims.UserID()
		ctx = tenant.WithID(ctx, tenant.ID(claims.TenantID))
		ctx = WithUserID(ctx, uid)
		ctx = logger.WithContext(ctx, logger.FromContext(ctx).With("tenant_id", claims.TenantID, "user_id", uid))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func abort(c *gin.Context) {
	c.Header("WWW-Authenticate", `Bearer realm="reliable-trade"`)
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "UNAUTHENTICATED", "message": "missing or invalid token"})
}
