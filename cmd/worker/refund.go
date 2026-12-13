package main

import (
	"context"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

func runRefunds(stop, work context.Context, d *app.Deps, svc *payment.Service) {
	cfg := d.Config.Payment
	for stop.Err() == nil {
		batch, err := svc.SystemScanRefunds(work, d.DB, 100)
		if err != nil {
			d.Log.Error("scan refunds", "error", err)
		}
		for _, c := range batch {
			if work.Err() != nil {
				return
			}
			applied, err := svc.ExecuteRefund(work, d.DB, c, cfg.MockSecret, cfg.MockRefundResult)
			switch {
			case err != nil:
				metrics.RefundExecutions.WithLabelValues("error").Inc()
				d.Log.Error("execute refund", "tenant_id", c.TenantID, "refund_id", c.ID, "error", err)
			case applied:
				metrics.RefundExecutions.WithLabelValues("applied").Inc()
				d.Log.Info("refund callback applied", "tenant_id", c.TenantID, "refund_id", c.ID, "result", cfg.MockRefundResult)
			default:
				metrics.RefundExecutions.WithLabelValues("skipped").Inc()
			}
		}
		select {
		case <-stop.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}
