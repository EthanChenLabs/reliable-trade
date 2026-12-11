// Package inventory 是 inventory 业务模块。
//
// 商品与库存：查询、预扣、确认、释放；库存预占状态机见 docs/architecture/state-machines.md 第 4 节。
// 其他模块通过 Service 在自己的事务中调用预扣 / 确认 / 释放，不直接访问本模块的表。
package inventory

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

// Module 实现 app.Module。
type Module struct {
	deps *app.Deps
	svc  *Service
}

// New 创建模块。
func New(deps *app.Deps) *Module { return &Module{deps: deps, svc: NewService()} }

// Name 返回模块名。
func (m *Module) Name() string { return "inventory" }

// Service 返回供其他模块使用的服务。
func (m *Module) Service() *Service { return m.svc }

// RegisterRoutes 注册本模块路由。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	g := rg.Group("/inventories", m.deps.Auth.Middleware())
	g.GET("/:sku", m.getStock)
}

func (m *Module) getStock(c *gin.Context) {
	v, err := m.svc.Stock(c.Request.Context(), m.deps.DB, c.Param("sku"))
	if errors.Is(err, ErrNotFound) {
		httpserver.WriteError(c, httpserver.ErrNotFound)
		return
	}
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}
