// Package order 是 order 业务模块。
//
// 订单：创建（同事务预占库存）、取消、查询、超时关闭；状态机见 docs/architecture/state-machines.md 第 2 节。
//
// 当前为骨架：只注册路由分组，业务实现见计划 §09 第 4 项。
package order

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
func (m *Module) Name() string { return "order" }

// RegisterRoutes 注册本模块路由（尚未实现）。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	_ = rg.Group("/orders")
}
