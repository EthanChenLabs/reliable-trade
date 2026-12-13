package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

type fakeExpiry struct {
	stop      context.CancelFunc
	stopAt    uint64
	scans     []uint64
	processed []uint64
}

func (f *fakeExpiry) SystemScanExpired(_ context.Context, _ *gorm.DB, _ time.Time, after order.ExpiryCandidate, limit int) ([]order.ExpiryCandidate, error) {
	f.scans = append(f.scans, after.ID)
	if len(f.scans) > 2 {
		f.stop()
		return nil, errors.New("unexpected extra scan")
	}
	batch := make([]order.ExpiryCandidate, limit)
	for i := range batch {
		batch[i].ID = after.ID + uint64(i) + 1
	}
	return batch, nil
}

func (f *fakeExpiry) SystemCountExpired(context.Context, *gorm.DB, time.Time) (int64, error) {
	return 7, nil
}

func (f *fakeExpiry) CloseExpired(ctx context.Context, _ *gorm.DB, c order.ExpiryCandidate) (bool, error) {
	if c.ID == f.stopAt {
		f.stop()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.processed = append(f.processed, c.ID)
	if c.ID == 1 {
		return false, errors.New("single order failure")
	}
	return true, nil
}

func TestExpiryDrainsCurrentBatch(t *testing.T) {
	for _, tc := range []struct {
		name             string
		stopAt           uint64
		scans, processed []uint64
		closed, failures float64
	}{
		{"stop in first batch", 1, []uint64{0}, []uint64{1, 2}, 1, 1},
		{"continue past failure", 3, []uint64{0, 2}, []uint64{1, 2, 3, 4}, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &app.Deps{Config: config.Default(), Log: slog.New(slog.DiscardHandler)}
			d.Config.Order.ExpiryBatchSize = 2
			stop, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			svc := &fakeExpiry{stop: cancel, stopAt: tc.stopAt}
			closed0 := testutil.ToFloat64(metrics.OrderExpiryClosed)
			failures0 := testutil.ToFloat64(metrics.OrderExpiryFailures)
			runExpiry(stop, t.Context(), d, svc)
			if !slices.Equal(svc.scans, tc.scans) || !slices.Equal(svc.processed, tc.processed) {
				t.Fatalf("scans=%v processed=%v", svc.scans, svc.processed)
			}
			if got := testutil.ToFloat64(metrics.OrderExpiryClosed) - closed0; got != tc.closed {
				t.Errorf("closed metric delta = %v, want %v", got, tc.closed)
			}
			if got := testutil.ToFloat64(metrics.OrderExpiryFailures) - failures0; got != tc.failures {
				t.Errorf("failures metric delta = %v, want %v", got, tc.failures)
			}
			if got := testutil.ToFloat64(metrics.OrderExpiryBacklog); got != 7 {
				t.Errorf("backlog = %v, want 7", got)
			}
		})
	}
}
