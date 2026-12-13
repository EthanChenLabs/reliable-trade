// Package payment 是 payment 业务模块。
//
// 支付：发起支付、模拟渠道回调（按 payment_no 反查租户）、迟到支付自动退款；
// 状态机见 docs/architecture/state-machines.md 第 3 节。
package payment

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
)

const maxCallbackBody = 64 << 10

// Module 实现 app.Module。
type Module struct {
	deps *app.Deps
	svc  *Service
}

// New 创建模块。
func New(deps *app.Deps, orders *order.Service) *Module {
	return &Module{deps: deps, svc: NewService(orders)}
}

// Name 返回模块名。
func (m *Module) Name() string { return "payment" }

// Service 返回供其他模块使用的服务。
func (m *Module) Service() *Service { return m.svc }

// RegisterRoutes 注册本模块路由。回调入口不挂 JWT 鉴权，改为校验渠道签名。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	rg.POST("/orders/:order_no/payments", m.deps.Auth.Middleware(), m.create)
	rg.POST("/payments/callbacks/mock", m.mockCallback)
	rg.POST("/orders/:order_no/refunds", m.deps.Auth.Middleware(), m.requestRefund)
	rg.POST("/refunds/callbacks/mock", m.mockRefundCallback)
}

func (m *Module) requestRefund(c *gin.Context) {
	// 全额退款没有请求体，不能把指定部分金额的请求静默处理为全额退款。
	if c.Request.ContentLength != 0 {
		httpserver.WriteError(c, httpserver.NewError(http.StatusBadRequest, "FULL_REFUND_ONLY", "send an empty body for a full refund"))
		return
	}
	key, err := idempotency.Key(c)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	uid, meta := order.MetaFrom(c)
	view, replayed, err := m.svc.RequestRefund(c.Request.Context(), m.deps.DB, uid, c.Param("order_no"), key, meta)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	if replayed {
		c.Header(idempotency.ReplayedHeader, "true")
		c.JSON(http.StatusOK, view)
		return
	}
	c.JSON(http.StatusCreated, view)
}

func (m *Module) mockRefundCallback(c *gin.Context) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxCallbackBody))
	if err != nil {
		httpserver.WriteError(c, ErrInvalidCallback)
		return
	}
	out, err := m.svc.HandleMockRefund(c.Request.Context(), m.deps.DB, m.deps.Config.Payment.MockSecret, raw, c.GetHeader(mockchannel.SignatureHeader))
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"result": out.Result, "reason": out.Reason})
}

func (m *Module) create(c *gin.Context) {
	uid, _ := order.MetaFrom(c)
	v, created, err := m.svc.Create(c.Request.Context(), m.deps.DB, uid, c.Param("order_no"))
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, v)
}

func (m *Module) mockCallback(c *gin.Context) {
	out, err := m.handleMockCallback(c)
	observeCallback(KindPayment, out, err)
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"result": out.Result, "reason": out.Reason})
}

func (m *Module) handleMockCallback(c *gin.Context) (CallbackOutcome, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxCallbackBody))
	if err != nil {
		return CallbackOutcome{}, ErrInvalidCallback
	}
	if !mockchannel.Verify(m.deps.Config.Payment.MockSecret, raw, c.GetHeader(mockchannel.SignatureHeader)) {
		logger.FromContext(c.Request.Context()).Warn("payment callback signature invalid")
		return CallbackOutcome{}, errInvalidSignature
	}
	var n mockchannel.PaymentNotification
	if err := json.Unmarshal(raw, &n); err != nil {
		return CallbackOutcome{}, ErrInvalidCallback
	}
	return m.svc.HandlePaymentCallback(c.Request.Context(), m.deps.DB, raw, n)
}
