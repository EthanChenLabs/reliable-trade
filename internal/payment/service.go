package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

// Service 是 payment 模块的业务服务。
type Service struct {
	orders *order.Service
	now    func() time.Time
}

// NewService 创建 Service。
func NewService(orders *order.Service) *Service {
	return &Service{orders: orders, now: func() time.Time { return time.Now().UTC() }}
}

// Create 为订单发起支付。在同一事务内锁定订单（SELECT ... FOR UPDATE），
// 已有 PENDING 支付单则直接返回它（created = false），保证一个订单同一时刻最多一个 PENDING 支付单。
func (s *Service) Create(ctx context.Context, db *gorm.DB, userID uint64, orderNo string) (View, bool, error) {
	tid, err := tenant.MustID(ctx)
	if err != nil {
		return View{}, false, err
	}
	var (
		p       Payment
		created bool
	)
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.orders.LockForPayment(ctx, tx, userID, orderNo)
		if err != nil {
			return err
		}
		err = tx.Scopes(tenant.Scope(ctx)).Where("order_id = ? AND status = ?", o.ID, StatusPending).Take(&p).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		now := s.now()
		p = Payment{TenantID: uint64(tid), PaymentNo: order.NewNo("P"), OrderID: o.ID, Channel: mockchannel.Channel,
			Amount: o.TotalAmount, Currency: o.Currency, Status: StatusPending, CreatedAt: now, UpdatedAt: now}
		created = true
		return tx.Create(&p).Error
	})
	if err != nil {
		return View{}, false, err
	}
	if created {
		logger.FromContext(ctx).Info("payment created", "order_no", orderNo, "payment_no", p.PaymentNo, "amount", p.Amount)
	}
	return View{PaymentNo: p.PaymentNo, OrderNo: orderNo, Channel: p.Channel, Amount: p.Amount,
		Currency: p.Currency, Status: p.Status, CreatedAt: p.CreatedAt}, created, nil
}

// CloseOpenPayments 实现 order.PaymentCloser，在订单取消或超时时同事务关闭其 PENDING 支付单。
func (s *Service) CloseOpenPayments(ctx context.Context, tx *gorm.DB, orderID uint64) error {
	return tx.WithContext(ctx).Model(&Payment{}).Scopes(tenant.Scope(ctx)).
		Where("order_id = ? AND status = ?", orderID, StatusPending).
		Updates(map[string]any{"status": StatusClosed, "version": gorm.Expr("version + 1")}).Error
}

// CallbackOutcome 是一次回调的处理结果。
type CallbackOutcome struct {
	Result string // APPLIED / DUPLICATE / REJECTED
	Reason string // REJECTED 的原因，或 APPLIED 的附加说明（如 late_payment_refund）
}

var errDuplicateCallback = errors.New("payment: duplicate callback")

// ErrInvalidCallback 表示回调报文缺字段或超长。
var ErrInvalidCallback = httpserver.NewError(http.StatusBadRequest, "INVALID_CALLBACK", "invalid callback payload")

// HandlePaymentCallback 处理支付结果通知（状态机 §3"回调处理规则"）。调用方已校验签名。
//
// 整个处理在一个事务里完成，顺序是：
//  1. 插入 payment_callbacks（唯一键 (channel, channel_txn_id, kind)）。冲突说明是重投 → DUPLICATE。
//     去重记录与状态迁移同事务提交：进程在中途崩溃时两者一起回滚，渠道重投时会被重新处理，不会"只去重不处理"。
//  2. 按 payment_no 反查支付单得到租户（ADR 0001 回调例外），以该租户建立 context。
//  3. 先锁订单、再锁支付单（与取消订单的加锁顺序一致，避免死锁），校验金额币种后迁移状态。
//
// 对渠道而言，除签名错误、报文错误外一律返回 2xx：REJECTED 的回调留给对账处理，渠道重试也不会改变结果。
func (s *Service) HandlePaymentCallback(ctx context.Context, db *gorm.DB, raw []byte, n mockchannel.PaymentNotification) (CallbackOutcome, error) {
	if n.PaymentNo == "" || len(n.PaymentNo) > 32 || n.ChannelTxnID == "" || len(n.ChannelTxnID) > 64 ||
		(n.Result != mockchannel.ResultSuccess && n.Result != mockchannel.ResultFailed) {
		return CallbackOutcome{}, ErrInvalidCallback
	}
	return s.recordCallback(ctx, db, raw, KindPayment, n.PaymentNo, n.ChannelTxnID, func(tx *gorm.DB, rec *Callback) (CallbackOutcome, error) {
		p, err := s.WithTenantFromPayment(ctx, tx, n.PaymentNo)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return CallbackOutcome{Result: CallbackRejected, Reason: "unknown_payment"}, nil
		}
		if err != nil {
			return CallbackOutcome{}, err
		}
		rec.TenantID = &p.TenantID
		tctx := tenant.WithID(ctx, tenant.ID(p.TenantID))

		o, err := s.orders.LockByID(tctx, tx, p.OrderID)
		if err != nil {
			return CallbackOutcome{}, fmt.Errorf("lock order %d of payment %s: %w", p.OrderID, p.PaymentNo, err)
		}
		if err := tx.Scopes(tenant.Scope(tctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", p.ID).Take(&p).Error; err != nil {
			return CallbackOutcome{}, err
		}
		return s.apply(tctx, tx, &p, &o, n)
	})
}

// recordCallback 将去重、业务状态迁移和处理结果一起提交。内部错误回滚去重行，允许重投。
func (s *Service) recordCallback(ctx context.Context, db *gorm.DB, raw []byte, kind, ref, txn string,
	apply func(*gorm.DB, *Callback) (CallbackOutcome, error)) (CallbackOutcome, error) {
	log := logger.FromContext(ctx).With("kind", kind, "ref_no", ref, "channel_txn_id", txn)
	var out CallbackOutcome
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := s.now()
		rec := Callback{Channel: mockchannel.Channel, ChannelTxnID: txn, Kind: kind, RefNo: ref,
			Payload: string(raw), Result: CallbackApplied, ReceivedAt: now, CreatedAt: now, UpdatedAt: now}
		if err := tx.Create(&rec).Error; err != nil {
			if database.IsDuplicateKey(err) {
				return errDuplicateCallback
			}
			return err
		}
		var err error
		out, err = apply(tx, &rec)
		if err != nil {
			return err
		}
		return tx.Model(&rec).Updates(map[string]any{"result": out.Result, "tenant_id": rec.TenantID}).Error
	})
	if errors.Is(err, errDuplicateCallback) {
		log.Info("duplicate callback ignored")
		return CallbackOutcome{Result: CallbackDuplicate}, nil
	}
	if err != nil {
		return CallbackOutcome{}, err
	}
	if out.Result == CallbackRejected {
		log.Warn("callback rejected", "reason", out.Reason)
	} else {
		log.Info("callback applied", "reason", out.Reason)
	}
	return out, nil
}

// WithTenantFromPayment 是回调入口专用的跨租户查询（ADR 0001 例外）：按全局唯一的 payment_no 找到支付单，
// 调用方随后必须以返回记录的 tenant_id 建立租户上下文再做其他操作。不加锁，加锁在确定租户之后按固定顺序进行。
func (s *Service) WithTenantFromPayment(ctx context.Context, tx *gorm.DB, paymentNo string) (Payment, error) {
	var p Payment
	err := tx.WithContext(ctx).Where("payment_no = ?", paymentNo).Take(&p).Error
	return p, err
}

// apply 在订单、支付单都已加锁的前提下迁移状态。
func (s *Service) apply(ctx context.Context, tx *gorm.DB, p *Payment, o *order.Order, n mockchannel.PaymentNotification) (CallbackOutcome, error) {
	log := logger.FromContext(ctx).With("payment_no", p.PaymentNo, "order_no", o.OrderNo)
	if n.Amount != p.Amount || n.Currency != p.Currency {
		log.Error("payment callback amount mismatch, left for reconciliation",
			"expected_amount", p.Amount, "got_amount", n.Amount, "expected_currency", p.Currency, "got_currency", n.Currency)
		return CallbackOutcome{Result: CallbackRejected, Reason: "amount_mismatch"}, nil
	}
	meta := order.Meta{Operator: "system:payment-callback", RequestID: httpserver.RequestIDFromContext(ctx)}

	if n.Result == mockchannel.ResultFailed {
		if p.Status != StatusPending {
			return CallbackOutcome{Result: CallbackRejected, Reason: "failed_callback_in_status_" + p.Status}, nil
		}
		if err := s.transition(ctx, tx, p, StatusFailed, map[string]any{"channel_txn_id": n.ChannelTxnID}); err != nil {
			return CallbackOutcome{}, err
		}
		return CallbackOutcome{Result: CallbackApplied}, nil
	}

	switch p.Status {
	case StatusPending, StatusClosed:
	default:
		// SUCCEEDED 但渠道流水号不同、或 FAILED 后又来 success：渠道侧异常，不改状态，交给对账。
		log.Error("success callback for payment in unexpected status", "status", p.Status)
		return CallbackOutcome{Result: CallbackRejected, Reason: "success_callback_in_status_" + p.Status}, nil
	}
	wasClosed := p.Status == StatusClosed
	now := s.now()
	// 以渠道事实为准：渠道已扣款，支付单记为 SUCCEEDED（CLOSED → SUCCEEDED 是状态机里唯一"从终态出来"的例外）。
	if err := s.transition(ctx, tx, p, StatusSucceeded, map[string]any{"channel_txn_id": n.ChannelTxnID, "succeeded_at": now}); err != nil {
		return CallbackOutcome{}, err
	}
	if wasClosed {
		log.Warn("success callback for CLOSED payment, reopening as SUCCEEDED for refund")
	} else {
		paid, err := s.orders.MarkPaid(ctx, tx, o, meta)
		if err != nil {
			return CallbackOutcome{}, err
		}
		if paid {
			if err := outbox.Write(ctx, tx, outbox.WriteInput{
				TenantID:      o.TenantID,
				EventID:       "evt_order_paid_" + o.OrderNo,
				EventType:     outbox.EventOrderPaid,
				SchemaVersion: outbox.SchemaV1,
				AggregateType: "order",
				AggregateID:   o.OrderNo,
				Payload: outbox.OrderPaidPayload{
					OrderNo:   o.OrderNo,
					PaymentNo: p.PaymentNo,
					Amount:    p.Amount,
					Currency:  p.Currency,
					PaidAt:    now,
				},
			}); err != nil {
				return CallbackOutcome{}, err
			}
			return CallbackOutcome{Result: CallbackApplied}, nil
		}
	}
	// 迟到支付：订单已取消 / 关闭（或已被另一笔支付付清）。订单保持原状态，自动创建全额退款单。
	refundNo, err := s.createLatePaymentRefund(ctx, tx, p)
	if err != nil {
		return CallbackOutcome{}, err
	}
	log.Warn("late payment, order unchanged, refund created", "order_status", o.Status, "refund_no", refundNo)
	return CallbackOutcome{Result: CallbackApplied, Reason: "late_payment_refund"}, nil
}

// createLatePaymentRefund 创建迟到支付的退款单。幂等键 LATE_PAYMENT:<payment_no> 保证一笔支付最多一张自动退款单。
func (s *Service) createLatePaymentRefund(ctx context.Context, tx *gorm.DB, p *Payment) (string, error) {
	now := s.now()
	r := Refund{TenantID: p.TenantID, RefundNo: order.NewNo("R"), IdempotencyKey: "LATE_PAYMENT:" + p.PaymentNo,
		PaymentID: p.ID, OrderID: p.OrderID, Amount: p.Amount, Reason: RefundReasonLatePay, Status: RefundPending,
		CreatedAt: now, UpdatedAt: now}
	res := tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&r)
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected > 0 {
		if err := outbox.Write(ctx, tx, outbox.WriteInput{
			TenantID:      r.TenantID,
			EventID:       "evt_refund_req_" + r.RefundNo,
			EventType:     outbox.EventRefundRequested,
			SchemaVersion: outbox.SchemaV1,
			AggregateType: "refund",
			AggregateID:   r.RefundNo,
			Payload: outbox.RefundRequestedPayload{
				RefundID:  r.ID,
				RefundNo:  r.RefundNo,
				OrderID:   r.OrderID,
				PaymentID: r.PaymentID,
				Amount:    r.Amount,
				Reason:    r.Reason,
			},
		}); err != nil {
			return "", err
		}
	}
	return r.RefundNo, nil
}

func (s *Service) transition(ctx context.Context, tx *gorm.DB, p *Payment, to string, extra map[string]any) error {
	upd := map[string]any{"status": to, "version": gorm.Expr("version + 1")}
	for k, v := range extra {
		upd[k] = v
	}
	res := tx.WithContext(ctx).Model(&Payment{}).Scopes(tenant.Scope(ctx)).
		Where("id = ? AND status = ? AND version = ?", p.ID, p.Status, p.Version).Updates(upd)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("payment %s: concurrent modification while locked", p.PaymentNo)
	}
	p.Status = to
	p.Version++
	return nil
}
