package integration

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
)

// TestCrossVersionCallbacks covers both delivery directions. CI uses two server
// instances; RT_TEST_STABLE_URL and RT_TEST_CANARY_URL select two released builds.
func TestCrossVersionCallbacks(t *testing.T) {
	stable, canary := coexistenceBackends(t)
	for _, tc := range []struct{ name, origin, receiver string }{
		{"stable-to-canary", stable, canary},
		{"canary-to-stable", canary, stable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTenant(t, 10)
			orderNo, amount := createCoexistenceOrder(t, f, tc.origin)
			paymentNo := createCoexistencePayment(t, f, tc.origin, orderNo)
			secret := env.cfg.Payment.MockSecret
			paid := paySuccess(t, paymentNo, amount)
			requireCallbackResult(t, callbackURL(t, tc.receiver, paid, secret), "APPLIED")
			requireCallbackResult(t, callbackURL(t, tc.origin, paid, secret), "DUPLICATE")
			if f.orderStatus(t, orderNo) != "PAID" || f.paymentStatus(t, paymentNo) != "SUCCEEDED" {
				t.Fatal("cross-version payment did not settle")
			}

			refundNo := createCoexistenceRefund(t, f, tc.origin, orderNo)
			refunded := mockchannel.RefundNotification{RefundNo: refundNo, ChannelTxnID: "RF" + randHex(8),
				Attempt: 1, Amount: amount, Currency: paid.Currency, Result: mockchannel.ResultSuccess}
			requireCallbackResult(t, refundCallbackURL(t, tc.receiver, refunded, secret), "APPLIED")
			requireCallbackResult(t, refundCallbackURL(t, tc.origin, refunded, secret), "DUPLICATE")
			assertCoexistenceRefund(t, f, orderNo, paymentNo, refundNo)
			f.assertStockInvariants(t, "SKU-A", 10)
			f.assertReconciled(t)
		})
	}
}

// TestCrossVersionWorkers drives real workers started outside the test process.
// Run once with stable, again with overlapping workers, and once with canary.
func TestCrossVersionWorkers(t *testing.T) {
	if os.Getenv("RT_TEST_COMPAT_WORKERS") != "1" {
		t.Skip("requires RT_TEST_COMPAT_WORKERS=1 and running workers")
	}
	if os.Getenv("RT_TEST_STABLE_URL") == "" || os.Getenv("RT_TEST_CANARY_URL") == "" {
		t.Fatal("worker verification requires both versioned server URLs")
	}
	stable, canary := coexistenceBackends(t)
	type work struct {
		f                                                *fixture
		expiring, expiringPayment, paid, payment, refund string
	}
	var jobs []work
	for _, base := range []string{stable, canary, stable, canary} {
		f := newTenant(t, 10)
		expiring, _ := createCoexistenceOrder(t, f, base)
		expiringPayment := createCoexistencePayment(t, f, base, expiring)
		paid, amount := createCoexistenceOrder(t, f, base)
		paymentNo := createCoexistencePayment(t, f, base, paid)
		requireCallbackResult(t, callbackURL(t, base, paySuccess(t, paymentNo, amount), env.cfg.Payment.MockSecret), "APPLIED")
		refund := createCoexistenceRefund(t, f, base, paid)
		must(t, env.db.Exec("UPDATE orders SET expires_at=UTC_TIMESTAMP(3) WHERE tenant_id=? AND order_no=?", f.TenantID, expiring).Error)
		jobs = append(jobs, work{f, expiring, expiringPayment, paid, paymentNo, refund})
	}
	deadline := time.Now().Add(20 * time.Second)
	for _, job := range jobs {
		for {
			expiring, paid := job.f.orderStatus(t, job.expiring), job.f.orderStatus(t, job.paid)
			if expiring == "CLOSED" && paid == "REFUNDED" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("tenant %d: expiry=%s refund=%s, want CLOSED and REFUNDED", job.f.TenantID, expiring, paid)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if status := job.f.paymentStatus(t, job.expiringPayment); status != "CLOSED" {
			t.Errorf("expired payment status = %s, want CLOSED", status)
		}
		if n := job.f.count(t, "SELECT COUNT(*) FROM order_status_logs WHERE tenant_id=? AND event='TIMEOUT'"); n != 1 {
			t.Errorf("timeout transitions = %d, want 1", n)
		}
		assertCoexistenceRefund(t, job.f, job.paid, job.payment, job.refund)
		job.f.assertStockInvariants(t, "SKU-A", 10)
		job.f.assertReconciled(t)
	}
}

func coexistenceBackends(t *testing.T) (stable, canary string) {
	t.Helper()
	stable, canary = os.Getenv("RT_TEST_STABLE_URL"), os.Getenv("RT_TEST_CANARY_URL")
	if stable == "" && canary == "" {
		deps := &app.Deps{Config: env.cfg, Log: slog.New(slog.DiscardHandler), DB: env.db, Auth: env.auth}
		engine, _ := newEngine(deps)
		server := httptest.NewServer(engine)
		t.Cleanup(server.Close)
		return env.srv.URL, server.URL
	}
	var versions []string
	for _, base := range []string{stable, canary} {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			t.Fatal("both compatibility URLs must point to HTTP servers")
		}
		r := doURL(t, strings.TrimRight(base, "/"), http.MethodGet, "/healthz", "", nil, nil)
		version, _ := r.Body["version"].(string)
		if r.Code != http.StatusOK || version == "" {
			t.Fatalf("health check must identify the server version: %d %s", r.Code, r.Raw)
		}
		versions = append(versions, version)
	}
	if versions[0] == versions[1] {
		t.Fatalf("both URLs report version %q", versions[0])
	}
	t.Logf("stable=%s canary=%s", versions[0], versions[1])
	return strings.TrimRight(stable, "/"), strings.TrimRight(canary, "/")
}

func createCoexistenceOrder(t *testing.T, f *fixture, base string) (string, int64) {
	t.Helper()
	r := doURL(t, base, http.MethodPost, "/api/v1/orders", f.Token,
		map[string]any{"items": []line{{SKU: "SKU-A", Quantity: 2}}}, map[string]string{"Idempotency-Key": "order-" + randHex(8)})
	if r.Code != http.StatusCreated {
		t.Fatalf("create order: %d %s", r.Code, r.Raw)
	}
	return r.Body["order_no"].(string), int64(r.Body["total_amount"].(float64))
}

func createCoexistencePayment(t *testing.T, f *fixture, base, orderNo string) string {
	t.Helper()
	r := doURL(t, base, http.MethodPost, "/api/v1/orders/"+orderNo+"/payments", f.Token, nil, nil)
	if r.Code != http.StatusCreated {
		t.Fatalf("create payment: %d %s", r.Code, r.Raw)
	}
	return r.Body["payment_no"].(string)
}

func createCoexistenceRefund(t *testing.T, f *fixture, base, orderNo string) string {
	t.Helper()
	r := doURL(t, base, http.MethodPost, "/api/v1/orders/"+orderNo+"/refunds", f.Token, nil,
		map[string]string{"Idempotency-Key": "refund-" + randHex(8)})
	if r.Code != http.StatusCreated {
		t.Fatalf("request refund: %d %s", r.Code, r.Raw)
	}
	return r.Body["refund_no"].(string)
}

func requireCallbackResult(t *testing.T, r resp, result string) {
	t.Helper()
	if r.Code != http.StatusOK || r.Body["result"] != result {
		t.Fatalf("callback result: %d %s, want 200 %s", r.Code, r.Raw, result)
	}
}

func assertCoexistenceRefund(t *testing.T, f *fixture, orderNo, paymentNo, refundNo string) {
	t.Helper()
	if f.orderStatus(t, orderNo) != "REFUNDED" || f.paymentStatus(t, paymentNo) != "REFUNDED" || f.stock(t, "SKU-A") != (stock{10, 0}) {
		t.Fatal("order, payment and stock diverged after refund")
	}
	if n := f.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id=? AND refund_no=? AND status='SUCCEEDED' AND attempts=1", refundNo); n != 1 {
		t.Errorf("successful first-attempt refunds = %d, want 1", n)
	}
	for _, kind := range []string{"PAYMENT", "REFUND"} {
		if n := f.count(t, "SELECT COUNT(*) FROM payment_callbacks WHERE tenant_id=? AND kind=? AND result='APPLIED'", kind); n != 1 {
			t.Errorf("applied %s callbacks = %d, want 1", kind, n)
		}
	}
	for _, event := range []string{"PAY_SUCCEEDED", "REFUND_SUCCEEDED"} {
		if n := f.count(t, "SELECT COUNT(*) FROM order_status_logs WHERE tenant_id=? AND event=?", event); n != 1 {
			t.Errorf("%s transitions = %d, want 1", event, n)
		}
	}
}
