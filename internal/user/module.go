// Package user 是 user 业务模块。
//
// 用户与租户：注册、登录、JWT 签发与校验；鉴权中间件从 JWT 取出 tenant_id 写入 context（ADR 0001）。
//
// 当前为骨架：只注册路由分组，业务实现见计划 §09 第 4 项。
package user

import (
	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
)

// Module 实现 app.Module。
type Module struct {
	deps *app.Deps
}

// New 创建模块。
func New(deps *app.Deps) *Module { return &Module{deps: deps} }

// Name 返回模块名。
func (m *Module) Name() string { return "user" }

// RegisterRoutes 注册本模块路由（尚未实现）。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	_ = rg.Group("/users")
}
