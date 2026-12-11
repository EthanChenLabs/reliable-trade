package integration

import (
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
)

func TestPaySuccessConfirmsStock(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 2})
	pno := f.mustCreatePayment(t, no)

	// 重复发起支付返回同一个 PENDING 支付单。
	r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/payments", f.Token, nil, nil)
	if r.Code != http.StatusOK || r.Body["payment_no"] != pno {
		t.Fatalf("second create payment: %d %s", r.Code, r.Raw)
	}

	cb := callback(t, paySuccess(t, pno, total), env.cfg.Payment.MockSecret)
	if cb.Code != http.StatusOK || cb.Body["result"] != "APPLIED" {
		t.Fatalf("callback: %d %s", cb.Code, cb.Raw)
	}
	if st := f.orderStatus(t, no); st != "PAID" {
		t.Errorf("order %s", st)
	}
	if st := f.paymentStatus(t, pno); st != "SUCCEEDED" {
		t.Errorf("payment %s", st)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{8, 0}) {
		t.Errorf("stock %+v", s)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM order_status_logs WHERE tenant_id = ? AND event = 'PAY_SUCCEEDED' AND operator = 'system:payment-callback'`); n != 1 {
		t.Errorf("pay logs=%d", n)
	}
	// 支付后不能取消。
	if r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil); r.Code != http.StatusConflict {
		t.Errorf("cancel paid order: %d", r.Code)
	}
	f.assertStockInvariants(t, "SKU-A", 10)
}

func TestDuplicateCallbacksAppliedOnce(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 1})
	pno := f.mustCreatePayment(t, no)
	n := paySuccess(t, pno, total)

	const deliveries = 10
	var wg sync.WaitGroup
	results := make([]string, deliveries)
	for i := range deliveries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := callback(t, n, env.cfg.Payment.MockSecret)
			if r.Code != http.StatusOK {
				t.Errorf("delivery %d: %d %s", i, r.Code, r.Raw)
			}
			results[i], _ = r.Body["result"].(string)
		}()
	}
	wg.Wait()
	applied := 0
	for _, r := range results {
		if r == "APPLIED" {
			applied++
		} else if r != "DUPLICATE" {
			t.Errorf("result %q", r)
		}
	}
	if applied != 1 {
		t.Errorf("applied=%d, want 1", applied)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM order_status_logs WHERE tenant_id = ? AND event = 'PAY_SUCCEEDED'`); n != 1 {
		t.Errorf("pay logs=%d", n)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{9, 0}) {
		t.Errorf("stock %+v", s)
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t)
}

func TestCallbackRejections(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 1})
	pno := f.mustCreatePayment(t, no)

	if r := callback(t, paySuccess(t, pno, total), "wrong-secret"); r.Code != http.StatusUnauthorized {
		t.Errorf("bad signature: %d", r.Code)
	}
	if r := callback(t, paySuccess(t, pno, total-1), env.cfg.Payment.MockSecret); r.Body["result"] != "REJECTED" || r.Body["reason"] != "amount_mismatch" {
		t.Errorf("amount mismatch: %s", r.Raw)
	}
	if r := callback(t, paySuccess(t, "P-NOT-EXIST", total), env.cfg.Payment.MockSecret); r.Body["result"] != "REJECTED" {
		t.Errorf("unknown payment: %s", r.Raw)
	}
	if st := f.orderStatus(t, no); st != "PENDING_PAYMENT" {
		t.Errorf("order should be untouched, got %s", st)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM payment_callbacks WHERE tenant_id = ? AND result = 'REJECTED'`); n != 1 {
		t.Errorf("rejected callbacks recorded=%d", n)
	}
	// 被拒的回调交给对账：只报这一条（未知 payment_no 的那条无法归属租户，不在租户对账里）。
	if rep := f.assertReconciled(t, "CALLBACK_REJECTED"); len(rep.Issues) != 1 || rep.Issues[0].RefNo != pno {
		t.Errorf("reconcile issues %+v", rep.Issues)
	}
}

func TestFailedCallbackAllowsRetry(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 1})
	p1 := f.mustCreatePayment(t, no)
	failed := paySuccess(t, p1, total)
	failed.Result = mockchannel.ResultFailed
	if r := callback(t, failed, env.cfg.Payment.MockSecret); r.Body["result"] != "APPLIED" {
		t.Fatalf("failed callback: %s", r.Raw)
	}
	if st := f.paymentStatus(t, p1); st != "FAILED" {
		t.Fatalf("payment %s", st)
	}
	if st := f.orderStatus(t, no); st != "PENDING_PAYMENT" {
		t.Fatalf("order %s", st)
	}
	p2 := f.mustCreatePayment(t, no)
	if p2 == p1 {
		t.Fatal("expected a new payment after failure")
	}
	if r := callback(t, paySuccess(t, p2, total), env.cfg.Payment.MockSecret); r.Body["result"] != "APPLIED" {
		t.Fatalf("second payment: %s", r.Raw)
	}
	if st := f.orderStatus(t, no); st != "PAID" {
		t.Errorf("order %s", st)
	}
	f.assertReconciled(t)
}

func TestLatePaymentAfterCancelIsRefunded(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 4})
	pno := f.mustCreatePayment(t, no)
	if r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil); r.Code != http.StatusOK {
		t.Fatalf("cancel: %d", r.Code)
	}
	n := paySuccess(t, pno, total)
	r := callback(t, n, env.cfg.Payment.MockSecret)
	if r.Body["result"] != "APPLIED" || r.Body["reason"] != "late_payment_refund" {
		t.Fatalf("late callback: %s", r.Raw)
	}
	if st := f.orderStatus(t, no); st != "CANCELLED" {
		t.Errorf("order must stay CANCELLED, got %s", st)
	}
	if st := f.paymentStatus(t, pno); st != "SUCCEEDED" {
		t.Errorf("payment should follow channel fact, got %s", st)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM refunds WHERE tenant_id = ? AND reason = 'LATE_PAYMENT' AND status = 'PENDING' AND amount = ?`, total); n != 1 {
		t.Errorf("late payment refunds=%d", n)
	}
	// 重投不会生成第二张退款单。
	if r := callback(t, n, env.cfg.Payment.MockSecret); r.Body["result"] != "DUPLICATE" {
		t.Errorf("redelivery: %s", r.Raw)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM refunds WHERE tenant_id = ?`); n != 1 {
		t.Errorf("refunds=%d", n)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{10, 0}) {
		t.Errorf("stock must stay released: %+v", s)
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t, "LATE_PAYMENT")
}

func TestExpiredOrderCannotStartPayment(t *testing.T) {
	f := newTenant(t, 10)
	no, _ := f.mustCreateOrder(t, line{"SKU-A", 1})
	must(t, env.db.Exec(`UPDATE orders SET expires_at = NOW(3) - INTERVAL 1 SECOND WHERE tenant_id = ? AND order_no = ?`, f.TenantID, no).Error)
	r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/payments", f.Token, nil, nil)
	if r.Code != http.StatusConflict || r.Body["code"] != "ORDER_EXPIRED" {
		t.Fatalf("got %d %s", r.Code, r.Raw)
	}
}

// 取消与支付成功回调并发：结果只能是"已支付、无退款"或"已取消、迟到支付退款"之一，库存守恒。
func TestCancelVersusPaymentRace(t *testing.T) {
	const rounds = 20
	f := newTenant(t, rounds)
	paid, cancelled := 0, 0
	for i := range rounds {
		// 交替给一方加一点延迟，让两种结果都能出现；无论谁先，断言都必须成立。
		cancelDelay, cbDelay := time.Duration(0), time.Duration(0)
		if i%2 == 0 {
			cancelDelay = time.Duration(rand.IntN(4000)) * time.Microsecond
		} else {
			cbDelay = time.Duration(rand.IntN(4000)) * time.Microsecond
		}
		no, total := f.mustCreateOrder(t, line{"SKU-A", 1})
		pno := f.mustCreatePayment(t, no)
		var wg sync.WaitGroup
		var cancelCode int
		var cb resp
		wg.Add(2)
		go func() {
			defer wg.Done()
			time.Sleep(cancelDelay)
			cancelCode = do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil).Code
		}()
		go func() {
			defer wg.Done()
			time.Sleep(cbDelay)
			cb = callback(t, paySuccess(t, pno, total), env.cfg.Payment.MockSecret)
		}()
		wg.Wait()
		if cb.Code != http.StatusOK {
			t.Fatalf("callback: %d %s", cb.Code, cb.Raw)
		}
		refunds := f.count(t, `SELECT COUNT(*) FROM refunds r JOIN payments p ON p.id = r.payment_id
			WHERE r.tenant_id = ? AND p.payment_no = ?`, pno)
		switch st := f.orderStatus(t, no); st {
		case "PAID":
			paid++
			if cancelCode != http.StatusConflict || refunds != 0 {
				t.Errorf("PAID: cancel=%d refunds=%d", cancelCode, refunds)
			}
		case "CANCELLED":
			cancelled++
			if cancelCode != http.StatusOK || refunds != 1 || cb.Body["reason"] != "late_payment_refund" {
				t.Errorf("CANCELLED: cancel=%d refunds=%d cb=%s", cancelCode, refunds, cb.Raw)
			}
		default:
			t.Fatalf("unexpected order status %s", st)
		}
	}
	t.Logf("paid=%d cancelled=%d", paid, cancelled)
	f.assertStockInvariants(t, "SKU-A", rounds)
	if rep := f.assertReconciled(t, "LATE_PAYMENT"); len(rep.Issues) != cancelled {
		t.Errorf("late payment issues=%d, cancelled=%d", len(rep.Issues), cancelled)
	}
}
