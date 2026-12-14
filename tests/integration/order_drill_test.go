package integration

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

func TestOrderDrillFaults(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		delay  time.Duration
		status int
		code   string
	}{
		{mode: "5xx", status: http.StatusServiceUnavailable, code: "DRILL_UNAVAILABLE"},
		{mode: "amount", status: http.StatusInternalServerError, code: "ORDER_AMOUNT_MISMATCH"},
		{mode: "latency", delay: 100 * time.Millisecond, status: http.StatusCreated},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newTenant(t, 10)
			cfg := env.cfg
			cfg.Order.DrillFault = config.OrderDrillFault{Mode: tc.mode, Percent: 100, Delay: tc.delay}
			must(t, cfg.Validate())
			engine, _ := newEngine(&app.Deps{Config: cfg, DB: env.db, Auth: env.auth, Log: slog.New(slog.DiscardHandler)})
			server := httptest.NewServer(engine)
			defer server.Close()

			items := []line{{f.SKUs[0], 2}}
			key := "drill-" + randHex(8)
			create := func() resp {
				return doURL(t, server.URL, http.MethodPost, "/api/v1/orders", f.Token,
					map[string]any{"items": items}, map[string]string{"Idempotency-Key": key})
			}
			start := time.Now()
			created := create()
			if created.Code != tc.status || (tc.code != "" && created.Body["code"] != tc.code) {
				t.Fatalf("fault response = %d %s", created.Code, created.Raw)
			}
			if time.Since(start) < tc.delay {
				t.Fatalf("latency fault returned before %s", tc.delay)
			}
			if tc.code != "" {
				if count := f.count(t, `SELECT COUNT(*) FROM orders WHERE tenant_id = ?`); count != 0 {
					t.Fatalf("failed request committed %d order(s)", count)
				}
				f.assertStockInvariants(t, f.SKUs[0], 10)
				created = f.createOrder(t, key, items...)
				if created.Code != http.StatusCreated {
					t.Fatalf("healthy retry = %d %s", created.Code, created.Raw)
				}
			}
			if created.Body["total_amount"] != float64(2000) {
				t.Fatalf("unexpected charged amount: %s", created.Raw)
			}
			replayed := create()
			if replayed.Code != http.StatusOK || replayed.Body["order_no"] != created.Body["order_no"] {
				t.Fatalf("replay = %d %s, want %s", replayed.Code, replayed.Raw, created.Raw)
			}
			f.assertStockInvariants(t, f.SKUs[0], 10)
			f.assertReconciled(t)
		})
	}
}
