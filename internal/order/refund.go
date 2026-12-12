package order

import (
	"context"

	"gorm.io/gorm"
)

// BeginRefund 在用户申请全额退款的事务中迁移已锁定的订单。
func (s *Service) BeginRefund(ctx context.Context, tx *gorm.DB, o *Order, meta Meta) error {
	if o.Status != StatusPaid {
		return ErrStateConflict
	}
	if err := s.transition(ctx, tx, o, StatusRefunding, nil); err != nil {
		return err
	}
	return s.writeLog(ctx, tx, o.ID, StatusPaid, StatusRefunding, EventRefundRequested, meta)
}

// FinishRefund 只处理用户退款的最终结果。迟到支付不能改变订单或库存。
func (s *Service) FinishRefund(ctx context.Context, tx *gorm.DB, o *Order, success bool, meta Meta) error {
	if o.Status != StatusRefunding {
		return ErrStateConflict
	}
	to, event := StatusPaid, EventRefundFailed
	if success {
		to, event = StatusRefunded, EventRefundSucceeded
	}
	if err := s.transition(ctx, tx, o, to, nil); err != nil {
		return err
	}
	if success {
		if err := s.inv.Restock(ctx, tx, o.ID); err != nil {
			return err
		}
	}
	return s.writeLog(ctx, tx, o.ID, StatusRefunding, to, event, meta)
}
