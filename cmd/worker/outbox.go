package main

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
)

const (
	consumerOrderNotifier  = "order.notifier"
	consumerRefundExecutor = "refund.executor"
)

func orderNotifierSpec(d *app.Deps) outbox.ConsumerSpec {
	cfg := d.Config.Outbox
	return outbox.ConsumerSpec{
		Name:           consumerOrderNotifier,
		RoutingKeys:    []string{outbox.EventOrderPaid},
		MinVersion:     outbox.SchemaV1,
		MaxVersion:     outbox.SchemaV1,
		MaxRetries:     cfg.ConsumerMaxRetries,
		RetryBaseDelay: cfg.ConsumerRetryDelay,
		Prefetch:       cfg.ConsumerPrefetch,
	}
}

func refundExecutorSpec(d *app.Deps) outbox.ConsumerSpec {
	cfg := d.Config.Outbox
	return outbox.ConsumerSpec{
		Name:           consumerRefundExecutor,
		RoutingKeys:    []string{outbox.EventRefundRequested},
		MinVersion:     outbox.SchemaV1,
		MaxVersion:     outbox.SchemaV1,
		MaxRetries:     cfg.ConsumerMaxRetries,
		RetryBaseDelay: cfg.ConsumerRetryDelay,
		Prefetch:       cfg.ConsumerPrefetch,
	}
}

func runOutboxRelay(stop, work context.Context, d *app.Deps, ver string) {
	relay := outbox.NewRelay(d.DB, d.MQ, d.Config.Outbox, ver, d.Log)
	relay.Run(stop, work)
}

func runOrderNotifier(stop, work context.Context, d *app.Deps) {
	c := outbox.NewConsumer(d.DB, d.MQ, orderNotifierSpec(d), d.Log)
	c.RunTx(stop, work, handleOrderPaidTx)
}

// handleOrderPaidTx 在与 mq_consumed_events 相同的事务中写入订单支付通知。
func handleOrderPaidTx(ctx context.Context, tx *gorm.DB, env outbox.Envelope) error {
	p, err := outbox.DecodePayload[outbox.OrderPaidPayload](env)
	if err != nil {
		return err
	}
	if p.OrderNo == "" || p.PaymentNo == "" || p.Amount <= 0 || p.Currency == "" {
		return fmt.Errorf("%w: incomplete order.paid payload", outbox.ErrInvalidEnvelope)
	}
	rec := outbox.OrderNotification{
		TenantID:      env.TenantID,
		EventID:       env.EventID,
		OrderNo:       p.OrderNo,
		PaymentNo:     p.PaymentNo,
		Amount:        p.Amount,
		Currency:      p.Currency,
		SchemaVersion: env.SchemaVersion,
		Note:          p.Note,
		CreatedAt:     time.Now().UTC(),
	}
	return tx.WithContext(ctx).Create(&rec).Error
}

func runRefundConsumer(stop, work context.Context, d *app.Deps, svc *payment.Service) {
	cfg := d.Config.Payment
	c := outbox.NewConsumer(d.DB, d.MQ, refundExecutorSpec(d), d.Log)
	c.RunDirect(stop, work, func(ctx context.Context, env outbox.Envelope) (bool, error) {
		p, err := outbox.DecodePayload[outbox.RefundRequestedPayload](env)
		if err != nil {
			return false, err
		}
		if p.RefundID == 0 || p.RefundNo == "" {
			return false, fmt.Errorf("%w: incomplete refund.requested payload", outbox.ErrInvalidEnvelope)
		}
		consumed, err := outbox.IsConsumed(ctx, d.DB, consumerRefundExecutor, env.EventID)
		if err != nil {
			return false, err
		}
		if consumed {
			return true, nil
		}
		applied, err := svc.ExecuteRefund(ctx, d.DB, payment.RefundCandidate{
			ID:       p.RefundID,
			TenantID: env.TenantID,
		}, cfg.MockSecret, cfg.MockRefundResult)
		if err != nil {
			metrics.RefundExecutions.WithLabelValues("error").Inc()
			return false, err
		}
		if applied {
			metrics.RefundExecutions.WithLabelValues("applied").Inc()
		} else {
			metrics.RefundExecutions.WithLabelValues("skipped").Inc()
		}
		var dup bool
		err = d.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var rerr error
			dup, rerr = outbox.RecordConsumed(ctx, tx, consumerRefundExecutor, env, time.Now().UTC())
			return rerr
		})
		return dup, err
	})
}
