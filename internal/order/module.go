// Package order 是 order 业务模块。
//
// 订单：创建（同事务预占库存）、取消、查询；状态机见 docs/architecture/state-machines.md 第 2 节。
// 超时关闭由 worker 定时任务负责。
package order

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

// Module 实现 app.Module。
type Module struct {
	deps *app.Deps
	svc  *Service
}

// New 创建模块。
func New(deps *app.Deps, inv *inventory.Service) *Module {
	svc := NewService(inv, deps.Config.Order.PayTimeout)
	svc.drillFault = deps.Config.Order.DrillFault
	return &Module{deps: deps, svc: svc}
}

// Name 返回模块名。
func (m *Module) Name() string { return "order" }

// Service 返回供其他模块使用的服务。
func (m *Module) Service() *Service { return m.svc }

// RegisterRoutes 注册本模块路由。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	g := rg.Group("/orders", m.deps.Auth.Middleware())
	g.POST("", m.create)
	g.GET("/:order_no", m.get)
	g.POST("/:order_no/cancel", m.cancel)
}

type createRequest struct {
	Items []LineInput `json:"items"`
}

// MetaFrom 构造当前登录用户发起的迁移审计信息。
func MetaFrom(c *gin.Context) (uint64, Meta) {
	uid, _ := auth.UserID(c.Request.Context())
	return uid, Meta{Operator: fmt.Sprintf("user:%d", uid), RequestID: httpserver.GetRequestID(c)}
}

func (m *Module) create(c *gin.Context) {
	replayed, err := m.doCreate(c)
	observeCreate(replayed, err)
	if err != nil {
		httpserver.WriteError(c, err)
	}
}

func (m *Module) doCreate(c *gin.Context) (bool, error) {
	key, err := idempotency.Key(c)
	if err != nil {
		return false, err
	}
	var req createRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return false, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT", "invalid JSON body")
	}
	uid, meta := MetaFrom(c)
	v, replayed, err := m.svc.Create(c.Request.Context(), m.deps.DB,
		CreateInput{UserID: uid, IdempotencyKey: key, Lines: req.Items, Meta: meta})
	if err != nil {
		return false, err
	}
	if replayed {
		c.Header(idempotency.ReplayedHeader, "true")
		c.JSON(http.StatusOK, v)
		return true, nil
	}
	c.JSON(http.StatusCreated, v)
	return false, nil
}

// observeCreate 按结果分类计数：success / replayed / rejected（4xx）/ error（5xx，含 BUSY、DB_UNAVAILABLE）。
func observeCreate(replayed bool, err error) {
	switch {
	case err == nil && replayed:
		metrics.OrderCreate.WithLabelValues("replayed", "").Inc()
	case err == nil:
		metrics.OrderCreate.WithLabelValues("success", "").Inc()
	default:
		status, code := httpserver.ErrorCode(err)
		result := "rejected"
		if status >= http.StatusInternalServerError {
			result = "error"
		}
		metrics.OrderCreate.WithLabelValues(result, code).Inc()
	}
}

func (m *Module) get(c *gin.Context) {
	uid, _ := MetaFrom(c)
	v, err := m.svc.Get(c.Request.Context(), m.deps.DB, uid, c.Param("order_no"))
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (m *Module) cancel(c *gin.Context) {
	uid, meta := MetaFrom(c)
	v, err := m.svc.Cancel(c.Request.Context(), m.deps.DB, uid, c.Param("order_no"), meta)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}
