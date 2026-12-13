package integration

import (
	"net/http"
	"sync"
	"testing"

	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
)

func (f *fixture) paidOrder(t *testing.T) (string, string, int64) {
	t.Helper()
	no, total := f.mustCreateOrder(t, line{"SKU-A", 2})
	pno := f.mustCreatePayment(t, no)
	if r := callback(t, paySuccess(t, pno, total), env.cfg.Payment.MockSecret); r.Body["result"] != "APPLIED" {
		t.Fatalf("pay: %s", r.Raw)
	}
	return no, pno, total
}

func requestRefund(t *testing.T, token, no, key string) resp {
	t.Helper()
	return do(t, http.MethodPost, "/api/v1/orders/"+no+"/refunds", token, nil, map[string]string{"Idempotency-Key": key})
}

func refundCallback(t *testing.T, n mockchannel.RefundNotification, secret string) resp {
	t.Helper()
	return refundCallbackURL(t, env.srv.URL, n, secret)
}

func refundCallbackURL(t *testing.T, base string, n mockchannel.RefundNotification, secret string) resp {
	t.Helper()
	_, sig := mockchannel.EncodeRefund(secret, n)
	return doURL(t, base, http.MethodPost, "/api/v1/refunds/callbacks/mock", "", n, map[string]string{mockchannel.SignatureHeader: sig})
}

func (f *fixture) dueRefund(t *testing.T) payment.RefundCandidate {
	t.Helper()
	svc := payment.NewService(env.orders)
	batch, err := svc.SystemScanRefunds(t.Context(), env.db.Where("tenant_id = ?", f.TenantID), 10)
	must(t, err)
	if len(batch) != 1 || batch[0].TenantID != f.TenantID {
		t.Fatalf("expected one due refund, got %+v", batch)
	}
	return batch[0]
}

func TestRefundUserAndConcurrentWorkers(t *testing.T) {
	f, other := newTenant(t, 10), newTenant(t, 10)
	no, pno, amount := f.paidOrder(t)
	key := "user-refund-0001"
	for _, token := range []string{other.Token, f.tokenFor(f.UserID + 1)} {
		if r := requestRefund(t, token, no, key); r.Code != 404 {
			t.Fatalf("unauthorized refund: %d %s", r.Code, r.Raw)
		}
	}
	if r := requestRefund(t, f.Token, no, ""); r.Code != 400 {
		t.Fatalf("missing key: %s", r.Raw)
	}
	partial := do(t, http.MethodPost, "/api/v1/orders/"+no+"/refunds", f.Token, map[string]int{"amount": 1}, map[string]string{"Idempotency-Key": key})
	if partial.Code != 400 || partial.Body["code"] != "FULL_REFUND_ONLY" {
		t.Fatal(partial.Raw)
	}
	r := requestRefund(t, f.Token, no, key)
	if r.Code != 201 || r.Body["amount"] != float64(amount) || f.orderStatus(t, no) != "REFUNDING" {
		t.Fatalf("request: %d %s", r.Code, r.Raw)
	}
	if r2 := requestRefund(t, f.Token, no, "another-key"); r2.Code != 409 {
		t.Fatalf("another refund: %s", r2.Raw)
	}
	f.assertReconciled(t)
	c := f.dueRefund(t)
	svc := payment.NewService(env.orders)
	const workers = 8
	var wg sync.WaitGroup
	var applied [workers]bool
	start := make(chan struct{})
	for i := range workers {
		wg.Go(func() {
			<-start
			ok, err := svc.ExecuteRefund(t.Context(), env.db, c, env.cfg.Payment.MockSecret, mockchannel.ResultSuccess)
			if err != nil {
				t.Errorf("execute refund: %v", err)
			}
			applied[i] = ok
		})
	}
	close(start)
	wg.Wait()
	count := 0
	for _, ok := range applied {
		if ok {
			count++
		}
	}
	if count != 1 || f.orderStatus(t, no) != "REFUNDED" || f.paymentStatus(t, pno) != "REFUNDED" || f.stock(t, "SKU-A") != (stock{10, 0}) {
		t.Fatalf("applied=%d order=%s payment=%s stock=%+v", count, f.orderStatus(t, no), f.paymentStatus(t, pno), f.stock(t, "SKU-A"))
	}
	if got := requestRefund(t, f.Token, no, key); got.Code != 200 || got.Header.Get("Idempotent-Replayed") != "true" || got.Body["refund_no"] != r.Body["refund_no"] || got.Body["status"] != "SUCCEEDED" {
		t.Fatalf("replay: %s", got.Raw)
	}
	if f.count(t, "SELECT COUNT(*) FROM order_status_logs WHERE tenant_id=? AND event='REFUND_SUCCEEDED'") != 1 {
		t.Fatal("expected one refund event")
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t)
	second, _, _ := f.paidOrder(t)
	if got := requestRefund(t, f.Token, second, key); got.Code != 422 {
		t.Fatalf("key reused: %s", got.Raw)
	}
}

func TestRefundEarlyCallbackAndDuplicate(t *testing.T) {
	f := newTenant(t, 10)
	no, pno, amount := f.paidOrder(t)
	n := mockchannel.RefundNotification{RefundNo: "R" + randHex(8), ChannelTxnID: "RT" + randHex(8), Attempt: 1, Amount: amount, Currency: "CNY", Result: "SUCCESS"}
	secret := env.cfg.Payment.MockSecret
	if r := refundCallback(t, n, secret); r.Code != 503 {
		t.Fatalf("before insert: %d %s", r.Code, r.Raw)
	}
	req := requestRefund(t, f.Token, no, "early-refund")
	if req.Code != 201 {
		t.Fatal(req.Raw)
	}
	// 模拟退款单在渠道重投前才可见，使用原始报文和流水重试。
	must(t, env.db.Exec("UPDATE refunds SET refund_no=? WHERE tenant_id=? AND refund_no=?", n.RefundNo, f.TenantID, req.Body["refund_no"]).Error)
	c := f.dueRefund(t)
	if r := refundCallback(t, n, "wrong"); r.Code != 401 {
		t.Fatalf("invalid signature: %s", r.Raw)
	}
	for _, field := range []string{"amount", "currency", "attempt"} {
		bad := n
		bad.ChannelTxnID = "RT" + randHex(8)
		switch field {
		case "amount":
			bad.Amount--
		case "currency":
			bad.Currency = "USD"
		case "attempt":
			bad.Attempt = 2
		}
		if r := refundCallback(t, bad, secret); r.Body["result"] != "REJECTED" {
			t.Fatalf("invalid %s: %s", field, r.Raw)
		}
	}
	if f.orderStatus(t, no) != "REFUNDING" || f.paymentStatus(t, pno) != "SUCCEEDED" {
		t.Fatal("rejected callback changed state")
	}
	if r := refundCallback(t, n, secret); r.Body["result"] != "APPLIED" {
		t.Fatalf("before claim: %s", r.Raw)
	}
	if r := refundCallback(t, n, secret); r.Body["result"] != "DUPLICATE" {
		t.Fatalf("duplicate: %s", r.Raw)
	}
	n.ChannelTxnID = "RT" + randHex(8)
	if r := refundCallback(t, n, secret); r.Body["result"] != "DUPLICATE" {
		t.Fatalf("second success: %s", r.Raw)
	}
	ok, err := payment.NewService(env.orders).ExecuteRefund(t.Context(), env.db, c, secret, "SUCCESS")
	must(t, err)
	if ok || f.stock(t, "SKU-A") != (stock{10, 0}) || f.paymentStatus(t, pno) != "REFUNDED" {
		t.Fatal("stale claim or duplicate callback changed state")
	}
	if rep := f.assertReconciled(t, reconcile.TypeCallbackRejected); len(rep.Issues) != 3 {
		t.Fatalf("rejected: %+v", rep.Issues)
	}
}

func TestRefundRetryLimitAndRecovery(t *testing.T) {
	f := newTenant(t, 10)
	no, pno, _ := f.paidOrder(t)
	if r := requestRefund(t, f.Token, no, "refund-failed"); r.Code != 201 {
		t.Fatal(r.Raw)
	}
	svc := payment.NewService(env.orders)
	c := f.dueRefund(t)
	for i := 1; i <= 3; i++ {
		ok, err := svc.ExecuteRefund(t.Context(), env.db, c, env.cfg.Payment.MockSecret, "FAILED")
		must(t, err)
		if !ok {
			t.Fatalf("attempt %d skipped", i)
		}
		if ok, err := svc.ExecuteRefund(t.Context(), env.db, c, env.cfg.Payment.MockSecret, "SUCCESS"); err != nil || ok {
			t.Fatalf("bypassed backoff or terminal: %v %v", ok, err)
		}
		if i < 3 {
			if f.orderStatus(t, no) != "REFUNDING" {
				t.Fatal("premature failure")
			}
			must(t, env.db.Exec("UPDATE refunds SET next_attempt_at=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=?", f.TenantID, c.ID).Error)
		}
	}
	if f.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id=? AND attempts=3 AND status='FAILED'") != 1 || f.orderStatus(t, no) != "PAID" || f.paymentStatus(t, pno) != "SUCCEEDED" || f.stock(t, "SKU-A") != (stock{8, 0}) {
		t.Fatal("incorrect final failure state")
	}
	f.assertReconciled(t)
	if r := requestRefund(t, f.Token, no, "refund-second"); r.Code != 201 {
		t.Fatal(r.Raw)
	}
	c = f.dueRefund(t)
	// 领取后宕机，超时续领应沿用原流水与尝试次数。
	must(t, env.db.Exec("UPDATE refunds SET status='PROCESSING', attempts=1, next_attempt_at=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=?", f.TenantID, c.ID).Error)
	ok, err := svc.ExecuteRefund(t.Context(), env.db, f.dueRefund(t), env.cfg.Payment.MockSecret, "SUCCESS")
	must(t, err)
	if !ok || f.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id=? AND status='SUCCEEDED' AND attempts=1") != 1 {
		t.Fatal("lost interrupted attempt")
	}
	f.assertReconciled(t)
}

func TestRefundLatePaymentNoRestock(t *testing.T) {
	f := newTenant(t, 10)
	no, total := f.mustCreateOrder(t, line{"SKU-A", 2})
	pno := f.mustCreatePayment(t, no)
	if r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil); r.Code != 200 {
		t.Fatal(r.Raw)
	}
	if r := callback(t, paySuccess(t, pno, total), env.cfg.Payment.MockSecret); r.Body["reason"] != "late_payment_refund" {
		t.Fatal(r.Raw)
	}
	c := f.dueRefund(t)
	ok, err := payment.NewService(env.orders).ExecuteRefund(t.Context(), env.db, c, env.cfg.Payment.MockSecret, "SUCCESS")
	must(t, err)
	if !ok || f.orderStatus(t, no) != "CANCELLED" || f.paymentStatus(t, pno) != "REFUNDED" || f.stock(t, "SKU-A") != (stock{10, 0}) {
		t.Fatal("late payment must not restock")
	}
	f.assertReconciled(t)
	must(t, env.db.Exec("UPDATE refunds SET amount=amount+1 WHERE tenant_id=? AND id=?", f.TenantID, c.ID).Error)
	if rep := f.assertReconciled(t, reconcile.TypeRefundMismatch); len(rep.Issues) != 1 {
		t.Fatalf("expected amount mismatch %+v", rep.Issues)
	}
}

func TestRefundCallbackRollsBackAndCanRedeliver(t *testing.T) {
	f := newTenant(t, 10)
	no, pno, amount := f.paidOrder(t)
	r := requestRefund(t, f.Token, no, "rollback-refund")
	if r.Code != 201 {
		t.Fatal(r.Raw)
	}
	n := mockchannel.RefundNotification{RefundNo: r.Body["refund_no"].(string), ChannelTxnID: "RT" + randHex(8),
		Attempt: 1, Amount: amount, Currency: "CNY", Result: "SUCCESS"}
	// 暂时让预占找不到库存行，在回调事务的最后一步触发失败。
	must(t, env.db.Exec("UPDATE inventories SET product_id=0 WHERE tenant_id=?", f.TenantID).Error)
	if failed := refundCallback(t, n, env.cfg.Payment.MockSecret); failed.Code != 500 {
		t.Fatalf("missing inventory: %s", failed.Raw)
	}
	if f.count(t, "SELECT COUNT(*) FROM payment_callbacks WHERE tenant_id=? AND kind='REFUND'") != 0 ||
		f.orderStatus(t, no) != "REFUNDING" || f.paymentStatus(t, pno) != "SUCCEEDED" ||
		f.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id=? AND status='PENDING'") != 1 {
		t.Fatal("partial callback commit")
	}
	must(t, env.db.Exec("UPDATE inventories i JOIN products p ON p.tenant_id=i.tenant_id SET i.product_id=p.id WHERE i.tenant_id=?", f.TenantID).Error)
	var wg sync.WaitGroup
	var results [6]resp
	for i := range results {
		wg.Go(func() { results[i] = refundCallback(t, n, env.cfg.Payment.MockSecret) })
	}
	wg.Wait()
	applied := 0
	for _, got := range results {
		switch got.Body["result"] {
		case "APPLIED":
			applied++
		case "DUPLICATE":
		default:
			t.Fatalf("callback: %d %s", got.Code, got.Raw)
		}
	}
	if applied != 1 || f.stock(t, "SKU-A") != (stock{10, 0}) {
		t.Fatalf("applied=%d stock=%+v", applied, f.stock(t, "SKU-A"))
	}
	f.assertReconciled(t)
}
