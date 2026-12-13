package order

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

// ExpiryCandidate 只包含定位订单和翻页需要的字段。
type ExpiryCandidate struct {
	ID        uint64
	TenantID  uint64
	ExpiresAt time.Time
}

// SystemScanExpired 是 worker 专用的跨租户只读扫描（ADR 0001）。
// 每轮固定截止时间，按 (expires_at, id) 翻页，单笔失败不阻塞后续批次。
func (s *Service) SystemScanExpired(ctx context.Context, db *gorm.DB, cutoff time.Time, after ExpiryCandidate, limit int) ([]ExpiryCandidate, error) {
	if limit <= 0 {
		return nil, errors.New("order: expiry batch size must be positive")
	}
	q := db.WithContext(ctx).Model(&Order{}).Select("id, tenant_id, expires_at").
		Where("status = ? AND expires_at <= ?", StatusPendingPayment, cutoff.UTC())
	if after.ID != 0 {
		q = q.Where("expires_at > ? OR (expires_at = ? AND id > ?)", after.ExpiresAt, after.ExpiresAt, after.ID)
	}
	var batch []ExpiryCandidate
	err := q.Order("expires_at, id").Limit(limit).Find(&batch).Error
	return batch, err
}

// SystemCountExpired 统计已过截止时间仍待支付的订单数（跨租户，走 idx_orders_status_expires），用于积压指标。
func (s *Service) SystemCountExpired(ctx context.Context, db *gorm.DB, cutoff time.Time) (int64, error) {
	var n int64
	err := db.WithContext(ctx).Model(&Order{}).
		Where("status = ? AND expires_at <= ?", StatusPendingPayment, cutoff.UTC()).Count(&n).Error
	return n, err
}

// CloseExpired 每单独立事务。扫描结果可能已过时，按主键锁定后重新检查状态和截止时间。
// 其他 worker、取消或支付回调已先处理时返回 false。
func (s *Service) CloseExpired(ctx context.Context, db *gorm.DB, candidate ExpiryCandidate) (bool, error) {
	ctx = tenant.WithID(ctx, tenant.ID(candidate.TenantID))
	closed := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.LockByID(ctx, tx, candidate.ID)
		if err != nil {
			return err
		}
		if o.Status != StatusPendingPayment || s.now().Before(o.ExpiresAt) {
			return nil
		}
		if err := s.closePending(ctx, tx, &o, StatusClosed, EventTimeout, Meta{Operator: "system:order-timeout"}); err != nil {
			return err
		}
		closed = true
		return nil
	})
	return closed && err == nil, err
}
