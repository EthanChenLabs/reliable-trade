// Package inventory 是 inventory 业务模块。
//
// 商品与库存：查询、预扣、确认、释放；库存预占状态机见 docs/architecture/state-machines.md。
//
// 当前为骨架：只注册路由分组，业务实现见计划 §09 第 4 项。
package inventory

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
func (m *Module) Name() string { return "inventory" }

// RegisterRoutes 注册本模块路由（尚未实现）。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	_ = rg.Group("/inventories")
}
