package main

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
)

type expiryService interface {
	SystemScanExpired(context.Context, *gorm.DB, time.Time, order.ExpiryCandidate, int) ([]order.ExpiryCandidate, error)
	CloseExpired(context.Context, *gorm.DB, order.ExpiryCandidate) (bool, error)
}

// runExpiry 启动时立即扫描，积压时连续翻页，扫完一轮才等待。各副本可安全重复扫描。
func runExpiry(stop, work context.Context, d *app.Deps, svc expiryService) {
	cfg := d.Config.Order
	for stop.Err() == nil {
		cutoff := time.Now().UTC()
		var after order.ExpiryCandidate
		for stop.Err() == nil {
			batch, err := svc.SystemScanExpired(work, d.DB, cutoff, after, cfg.ExpiryBatchSize)
			if err != nil {
				d.Log.Error("scan expired orders", "error", err)
				break
			}
			closed := 0
			for _, candidate := range batch {
				if work.Err() != nil {
					return
				}
				ok, err := svc.CloseExpired(work, d.DB, candidate)
				if err != nil {
					d.Log.Error("close expired order", "tenant_id", candidate.TenantID, "order_id", candidate.ID, "error", err)
					continue
				}
				if ok {
					closed++
				}
			}
			if len(batch) > 0 {
				d.Log.Info("order expiry batch finished", "scanned", len(batch), "closed", closed)
			}
			if len(batch) < cfg.ExpiryBatchSize {
				break
			}
			after = batch[len(batch)-1]
		}
		select {
		case <-stop.Done():
			return
		case <-time.After(cfg.ExpiryScanInterval):
		}
	}
}
