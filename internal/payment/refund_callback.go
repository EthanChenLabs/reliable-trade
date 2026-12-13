package payment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

const maxRefundAttempts = 3

var (
	errInvalidSignature = httpserver.NewError(http.StatusUnauthorized, "INVALID_SIGNATURE", "invalid signature")
	errRefundNotReady   = httpserver.NewError(http.StatusServiceUnavailable, "REFUND_NOT_READY", "refund not visible yet, retry later")
)

// HandleMockRefund 是 HTTP 回调和进程内模拟渠道共用的验签入口。
func (s *Service) HandleMockRefund(ctx context.Context, db *gorm.DB, secret string, raw []byte, sig string) (out CallbackOutcome, err error) {
	defer func() { observeCallback(KindRefund, out, err) }()
	if !mockchannel.Verify(secret, raw, sig) {
		return CallbackOutcome{}, errInvalidSignature
	}
	var n mockchannel.RefundNotification
	if json.Unmarshal(raw, &n) != nil || n.RefundNo == "" || len(n.RefundNo) > 32 || n.ChannelTxnID == "" || len(n.ChannelTxnID) > 64 ||
		n.Amount <= 0 || n.Currency == "" || n.Attempt < 1 || n.Attempt > maxRefundAttempts ||
		(n.Result != mockchannel.ResultSuccess && n.Result != mockchannel.ResultFailed) {
		return CallbackOutcome{}, ErrInvalidCallback
	}
	return s.recordCallback(ctx, db, raw, KindRefund, n.RefundNo, n.ChannelTxnID, func(tx *gorm.DB, rec *Callback) (CallbackOutcome, error) {
		ref, err := s.WithTenantFromRefund(ctx, tx, n.RefundNo)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 回调可能比创建事务提交更早，不能永久占用这次投递的去重键。
			return CallbackOutcome{}, errRefundNotReady
		}
		if err != nil {
			return CallbackOutcome{}, err
		}
		rec.TenantID = &ref.TenantID
		tctx := tenant.WithID(ctx, tenant.ID(ref.TenantID))
		o, err := s.orders.LockByID(tctx, tx, ref.OrderID)
		if err != nil {
			return CallbackOutcome{}, err
		}
		var p Payment
		if err := tx.Scopes(tenant.Scope(tctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND order_id = ?", ref.PaymentID, o.ID).Take(&p).Error; err != nil {
			return CallbackOutcome{}, err
		}
		var r Refund
		if err := tx.Scopes(tenant.Scope(tctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND payment_id = ? AND order_id = ?", ref.ID, p.ID, o.ID).Take(&r).Error; err != nil {
			return CallbackOutcome{}, err
		}
		return s.applyRefund(tctx, tx, &o, &p, r, n)
	})
}

// WithTenantFromRefund 仅供已验签的渠道回调按全局唯一退款号反查租户（ADR 0001）。
func (s *Service) WithTenantFromRefund(ctx context.Context, tx *gorm.DB, no string) (Refund, error) {
	var ref Refund
	err := tx.WithContext(ctx).Select("id, tenant_id, payment_id, order_id").Where("refund_no = ?", no).Take(&ref).Error
	return ref, err
}

func (s *Service) applyRefund(ctx context.Context, tx *gorm.DB, o *order.Order, p *Payment, r Refund, n mockchannel.RefundNotification) (CallbackOutcome, error) {
	if n.Amount != r.Amount || r.Amount != p.Amount || n.Currency != p.Currency {
		return CallbackOutcome{Result: CallbackRejected, Reason: "amount_mismatch"}, nil
	}
	if r.Status == RefundSucceeded || r.Status == RefundFailed {
		return CallbackOutcome{Result: CallbackDuplicate, Reason: "refund_final"}, nil
	}
	if p.Status != StatusSucceeded || (r.Reason == RefundReasonUser && o.Status != order.StatusRefunding) ||
		(r.Reason != RefundReasonUser && r.Reason != RefundReasonLatePay) {
		return CallbackOutcome{Result: CallbackRejected, Reason: "state_mismatch"}, nil
	}
	// 允许渠道比领取记录更早通知；旧尝试的失败不能消耗下一次重试。
	attempt := r.Attempts
	if r.Status == RefundPending {
		attempt++
	}
	if (r.Status != RefundPending && r.Status != RefundProcessing) || n.Attempt != attempt {
		return CallbackOutcome{Result: CallbackRejected, Reason: "attempt_mismatch"}, nil
	}
	now := s.now()
	success := n.Result == mockchannel.ResultSuccess
	if !success && attempt < maxRefundAttempts {
		due := now.Add(time.Duration(attempt) * 5 * time.Second)
		return CallbackOutcome{Result: CallbackApplied, Reason: "retry_scheduled"}, updateRefund(ctx, tx, r, RefundPending, attempt, due)
	}
	status := RefundFailed
	if success {
		status = RefundSucceeded
		if err := s.transition(ctx, tx, p, StatusRefunded, nil); err != nil {
			return CallbackOutcome{}, err
		}
	}
	if err := updateRefund(ctx, tx, r, status, attempt, now); err != nil {
		return CallbackOutcome{}, err
	}
	if r.Reason == RefundReasonUser {
		meta := order.Meta{Operator: "system:refund-callback", RequestID: httpserver.RequestIDFromContext(ctx)}
		if err := s.orders.FinishRefund(ctx, tx, o, success, meta); err != nil {
			return CallbackOutcome{}, err
		}
	}
	return CallbackOutcome{Result: CallbackApplied}, nil
}
