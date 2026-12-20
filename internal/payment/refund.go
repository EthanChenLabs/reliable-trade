package payment

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

type RefundView struct {
	RefundNo  string    `json:"refund_no"`
	OrderNo   string    `json:"order_no"`
	Amount    int64     `json:"amount"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// RequestRefund 用户仅能申请本人已支付订单的全额退款。锁订单后先查重，终态也可重放。
func (s *Service) RequestRefund(ctx context.Context, db *gorm.DB, uid uint64, no, key string, meta order.Meta) (RefundView, bool, error) {
	// 用固定长度的摘要隔离用户键和系统生成的 LATE_PAYMENT: 键。
	key = idempotency.Fingerprint(key)
	var r Refund
	var replay bool
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.orders.LockByNo(ctx, tx, uid, no)
		if err != nil {
			return err
		}
		err = tx.Scopes(tenant.Scope(ctx)).Where("idempotency_key = ?", key).Take(&r).Error
		if err == nil {
			if r.OrderID != o.ID || r.Reason != RefundReasonUser {
				return idempotency.ErrKeyReused
			}
			replay = true
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if o.Status != order.StatusPaid {
			return order.ErrStateConflict
		}
		var p Payment
		err = tx.Scopes(tenant.Scope(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("order_id = ? AND status = ?", o.ID, StatusSucceeded).
			Order("succeeded_at, id").Take(&p).Error
		if err != nil {
			return err
		}
		if p.Amount != o.TotalAmount || p.Currency != o.Currency {
			return order.ErrStateConflict
		}
		if err := s.orders.BeginRefund(ctx, tx, &o, meta); err != nil {
			return err
		}
		now := s.now()
		r = Refund{TenantID: o.TenantID, RefundNo: order.NewNo("R"), IdempotencyKey: key,
			PaymentID: p.ID, OrderID: o.ID, Amount: p.Amount, Reason: RefundReasonUser,
			Status: RefundPending, CreatedAt: now, UpdatedAt: now}
		err = tx.Create(&r).Error
		if database.IsDuplicateKey(err) {
			return idempotency.ErrKeyReused
		}
		if err != nil {
			return err
		}
		return outbox.Write(ctx, tx, outbox.WriteInput{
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
		})
	})
	if err != nil {
		return RefundView{}, false, err
	}
	return RefundView{RefundNo: r.RefundNo, OrderNo: no, Amount: r.Amount, Status: r.Status, CreatedAt: r.CreatedAt}, replay, nil
}

// updateRefund 领取和回调均使用原状态和版本作条件，避免过期的执行结果覆盖回调。
func updateRefund(ctx context.Context, tx *gorm.DB, r Refund, status string, attempts int, due time.Time) error {
	res := tx.Model(&Refund{}).Scopes(tenant.Scope(ctx)).
		Where("id = ? AND status = ? AND version = ?", r.ID, r.Status, r.Version).
		Updates(map[string]any{"status": status, "attempts": attempts, "next_attempt_at": due, "version": gorm.Expr("version + 1")})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return order.ErrStateConflict
	}
	return nil
}
