package integration

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

// TestBusinessMetrics 走真实 HTTP 链路，检查下单与支付回调的关键计数。集成测试串行执行，可按差值断言。
func TestBusinessMetrics(t *testing.T) {
	created := func(result, code string) float64 {
		return testutil.ToFloat64(metrics.OrderCreate.WithLabelValues(result, code))
	}
	callbacks := func(result string) float64 {
		return testutil.ToFloat64(metrics.PaymentCallbacks.WithLabelValues("payment", result))
	}
	success0, replayed0, rejected0 := created("success", ""), created("replayed", ""), created("rejected", "INSUFFICIENT_STOCK")
	applied0, dup0, invalid0 := callbacks("APPLIED"), callbacks("DUPLICATE"), callbacks("invalid")
	route0 := testutil.ToFloat64(metrics.HTTPRequests.WithLabelValues("POST", "/api/v1/orders", "201"))

	f := newTenant(t, 3)
	r := f.createOrder(t, "metrics-01", line{"SKU-A", 1})
	if r.Code != 201 {
		t.Fatalf("create: %d %s", r.Code, r.Raw)
	}
	if r := f.createOrder(t, "metrics-01", line{"SKU-A", 1}); r.Code != 200 {
		t.Fatalf("replay: %d %s", r.Code, r.Raw)
	}
	if r := f.createOrder(t, "metrics-02", line{"SKU-A", 99}); r.Code != 409 {
		t.Fatalf("insufficient: %d %s", r.Code, r.Raw)
	}
	no, total := r.Body["order_no"].(string), int64(r.Body["total_amount"].(float64))
	pno := f.mustCreatePayment(t, no)
	n := paySuccess(t, pno, total)
	callback(t, n, env.cfg.Payment.MockSecret)
	callback(t, n, env.cfg.Payment.MockSecret)
	callback(t, n, "wrong-secret-wrong-secret-wrong-secret")

	for _, c := range []struct {
		name      string
		got, want float64
	}{
		{"order success", created("success", "") - success0, 1},
		{"order replayed", created("replayed", "") - replayed0, 1},
		{"order rejected", created("rejected", "INSUFFICIENT_STOCK") - rejected0, 1},
		{"callback applied", callbacks("APPLIED") - applied0, 1},
		{"callback duplicate", callbacks("DUPLICATE") - dup0, 1},
		{"callback invalid", callbacks("invalid") - invalid0, 1},
		{"http route template", testutil.ToFloat64(metrics.HTTPRequests.WithLabelValues("POST", "/api/v1/orders", "201")) - route0, 1},
	} {
		if c.got != c.want {
			t.Errorf("%s: delta %v, want %v", c.name, c.got, c.want)
		}
	}
}
