// Package user 提供注册、登录和 JWT 签发。交易接口只信任通过校验的令牌。
package user

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

// Module 实现 app.Module。
type Module struct {
	deps  *app.Deps
	limit rateLimit
}

// New 创建模块。
func New(deps *app.Deps) *Module { return &Module{deps: deps} }

// Name 返回模块名。
func (m *Module) Name() string { return "user" }

// RegisterRoutes 两个 API 前缀使用同一个模块实例，共享限流计数。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	g := rg.Group("/auth", m.throttle)
	g.POST("/register", m.register)
	g.POST("/login", m.login)
}

func (m *Module) register(c *gin.Context) {
	in, ok := readCredentials(c)
	if !ok {
		httpserver.WriteError(c, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT", "valid tenant_code, email and password (8-72 bytes) required"))
		return
	}
	uid, err := register(c.Request.Context(), m.deps.DB, in)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"user_id": uid})
}

func (m *Module) login(c *gin.Context) {
	in, ok := readCredentials(c)
	if !ok {
		httpserver.WriteError(c, errCredentials)
		return
	}
	u, err := authenticate(c.Request.Context(), m.deps.DB, in)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	now := time.Now().UTC()
	expires := now.Add(m.deps.Config.Auth.TokenTTL)
	token, err := m.deps.Auth.Sign(auth.Claims{Subject: strconv.FormatUint(u.ID, 10), TenantID: u.TenantID,
		IssuedAt: now.Unix(), ExpiresAt: expires.Unix()})
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"access_token": token, "token_type": "Bearer", "expires_at": expires.Unix()})
}
