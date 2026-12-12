package payment

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

type RefundCandidate struct {
	ID       uint64
	TenantID uint64
}

// SystemScanRefunds 按到期时间跨租户扫描。只读取主键和租户，实际领取时重新检查。
func (s *Service) SystemScanRefunds(ctx context.Context, db *gorm.DB, limit int) ([]RefundCandidate, error) {
	if limit <= 0 {
		return nil, errors.New("refund batch size must be positive")
	}
	var batch []RefundCandidate
	err := db.WithContext(ctx).Model(&Refund{}).Select("id, tenant_id").
		Where("status IN ? AND next_attempt_at <= ?", []string{RefundPending, RefundProcessing}, s.now()).
		Order("next_attempt_at, id").Limit(limit).Find(&batch).Error
	return batch, err
}

// ExecuteRefund 先提交领取事务，再调用渠道。进程中断后复用同一尝试序号和渠道流水。
func (s *Service) ExecuteRefund(ctx context.Context, db *gorm.DB, c RefundCandidate, secret, result string) (bool, error) {
	ctx = tenant.WithID(ctx, tenant.ID(c.TenantID))
	var r Refund
	var p Payment
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := s.now()
		err := tx.Scopes(tenant.Scope(ctx)).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("id = ? AND status IN ? AND next_attempt_at <= ?", c.ID, []string{RefundPending, RefundProcessing}, now).
			Take(&r).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// 此处只读支付快照，不能在持有退款行锁后再锁支付单。
		if err := tx.Scopes(tenant.Scope(ctx)).Where("id = ? AND order_id = ?", r.PaymentID, r.OrderID).Take(&p).Error; err != nil {
			return err
		}
		if p.Status != StatusSucceeded || r.Amount != p.Amount || (r.Reason != RefundReasonLatePay && r.Reason != RefundReasonUser) {
			return errors.New("refund does not match a captured payment")
		}
		if r.Status == RefundPending {
			r.Attempts++
		}
		if r.Attempts < 1 || r.Attempts > maxRefundAttempts {
			return errors.New("invalid refund attempt")
		}
		return updateRefund(ctx, tx, r, RefundProcessing, r.Attempts, now.Add(time.Minute))
	})
	if err != nil || r.ID == 0 {
		return false, err
	}
	raw, sig := mockchannel.SubmitRefund(secret, r.RefundNo, r.Attempts, r.Amount, p.Currency, result)
	out, err := s.HandleMockRefund(ctx, db, secret, raw, sig)
	if err != nil {
		return false, err
	}
	if out.Result == CallbackRejected {
		return false, fmt.Errorf("refund callback rejected: %s", out.Reason)
	}
	return out.Result == CallbackApplied, nil
}
