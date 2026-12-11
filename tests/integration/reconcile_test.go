package integration

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
)

// 正常业务路径产生的数据，对账只应报迟到支付（WARN，且带退款单号）。
func TestReconcileCleanBusinessFlows(t *testing.T) {
	f := newTenant(t, 100, 100)
	secret := env.cfg.Payment.MockSecret

	f.mustCreateOrder(t, line{"SKU-A", 1}) // 待支付

	paid, total := f.mustCreateOrder(t, line{"SKU-A", 2}, line{"SKU-B", 1})
	callback(t, paySuccess(t, f.mustCreatePayment(t, paid), total), secret)

	cancelled, _ := f.mustCreateOrder(t, line{"SKU-B", 3})
	f.mustCreatePayment(t, cancelled)
	do(t, http.MethodPost, "/api/v1/orders/"+cancelled+"/cancel", f.Token, nil, nil)

	retried, total := f.mustCreateOrder(t, line{"SKU-A", 1})
	failed := paySuccess(t, f.mustCreatePayment(t, retried), total)
	failed.Result = mockchannel.ResultFailed
	callback(t, failed, secret)
	callback(t, paySuccess(t, f.mustCreatePayment(t, retried), total), secret)

	late, total := f.mustCreateOrder(t, line{"SKU-B", 1})
	latePay := f.mustCreatePayment(t, late)
	do(t, http.MethodPost, "/api/v1/orders/"+late+"/cancel", f.Token, nil, nil)
	callback(t, paySuccess(t, latePay, total), secret)

	rep := f.assertReconciled(t, reconcile.TypeLatePayment)
	if rep.OrdersChecked != 5 || rep.SKUsChecked != 2 || rep.Tenants != 1 {
		t.Errorf("checked orders=%d skus=%d tenants=%d", rep.OrdersChecked, rep.SKUsChecked, rep.Tenants)
	}
	if len(rep.Issues) != 1 {
		t.Fatalf("issues %+v", rep.Issues)
	}
	is := rep.Issues[0]
	if is.RefNo != latePay || is.Severity != reconcile.SeverityWarn || is.Detail["refund_status"] != "PENDING" ||
		is.Detail["refund_no"] == "" || is.Detail["order_no"] != late || is.TenantID != f.TenantID {
		t.Errorf("late payment issue %+v", is)
	}
}

// 逐项破坏数据，确认每类不一致都能被发现，且问题归属到正确的单据。
func TestReconcileDetectsInjectedFaults(t *testing.T) {
	f := newTenant(t, 100, 100)
	secret := env.cfg.Payment.MockSecret
	exec := func(q string, args ...any) {
		t.Helper()
		must(t, env.db.Exec(q, append(args, f.TenantID)...).Error)
	}

	// 超时未关闭 + 一条被拒的回调（金额不符）。
	overdue, total := f.mustCreateOrder(t, line{"SKU-A", 1})
	rejectedPay := f.mustCreatePayment(t, overdue)
	if r := callback(t, paySuccess(t, rejectedPay, total+1), secret); r.Body["result"] != "REJECTED" {
		t.Fatalf("expected rejected callback: %s", r.Raw)
	}
	exec(`UPDATE orders SET expires_at = NOW(3) - INTERVAL 1 HOUR WHERE order_no = ? AND tenant_id = ?`, overdue)

	// 订单被直接改成 PAID：没有支付单、预占仍是 RESERVED、日志不符。
	fakePaid, _ := f.mustCreateOrder(t, line{"SKU-A", 1})
	exec(`UPDATE orders SET status = 'PAID' WHERE order_no = ? AND tenant_id = ?`, fakePaid)

	// 支付单金额被改。
	amount, total := f.mustCreateOrder(t, line{"SKU-B", 1})
	amountPay := f.mustCreatePayment(t, amount)
	callback(t, paySuccess(t, amountPay, total), secret)
	exec(`UPDATE payments SET amount = amount + 1 WHERE payment_no = ? AND tenant_id = ?`, amountPay)

	// 迟到支付的退款单丢失。
	lateNo, total := f.mustCreateOrder(t, line{"SKU-B", 1})
	latePay := f.mustCreatePayment(t, lateNo)
	do(t, http.MethodPost, "/api/v1/orders/"+lateNo+"/cancel", f.Token, nil, nil)
	callback(t, paySuccess(t, latePay, total), secret)
	exec(`DELETE FROM refunds WHERE idempotency_key = ? AND tenant_id = ?`, "LATE_PAYMENT:"+latePay)

	// 已取消订单的支付单回到 PENDING。
	cancelled, _ := f.mustCreateOrder(t, line{"SKU-B", 1})
	pendingPay := f.mustCreatePayment(t, cancelled)
	do(t, http.MethodPost, "/api/v1/orders/"+cancelled+"/cancel", f.Token, nil, nil)
	exec(`UPDATE payments SET status = 'PENDING' WHERE payment_no = ? AND tenant_id = ?`, pendingPay)

	// 支付单成功但订单没跟着迁移（模拟只提交了一半）。
	half, _ := f.mustCreateOrder(t, line{"SKU-B", 1})
	halfPay := f.mustCreatePayment(t, half)
	exec(`UPDATE payments SET status = 'SUCCEEDED', succeeded_at = NOW(3) WHERE payment_no = ? AND tenant_id = ?`, halfPay)

	// 库存计数漂移。
	exec(`UPDATE inventories i JOIN products p ON p.id = i.product_id SET i.reserved = i.reserved + 1
		WHERE p.sku = 'SKU-B' AND i.tenant_id = ?`)

	// 订单总额被改。
	totalNo, _ := f.mustCreateOrder(t, line{"SKU-A", 1})
	exec(`UPDATE orders SET total_amount = total_amount + 5 WHERE order_no = ? AND tenant_id = ?`, totalNo)

	want := map[string]string{ // type → ref_no
		reconcile.TypeOrderOverdue:          overdue,
		reconcile.TypeCallbackRejected:      rejectedPay,
		reconcile.TypePaidWithoutPayment:    fakePaid,
		reconcile.TypeReservationMismatch:   fakePaid,
		reconcile.TypeStatusLogMismatch:     fakePaid,
		reconcile.TypeLatePaymentNoRefund:   latePay,
		reconcile.TypePaymentStateMismatch:  pendingPay,
		reconcile.TypePaymentNotApplied:     halfPay,
		reconcile.TypeStockReservedDrift:    "SKU-B",
		reconcile.TypeOrderTotalMismatch:    totalNo,
		reconcile.TypePaymentAmountMismatch: amountPay,
	}
	rep := f.reconcileTenant(t)
	got := map[string][]string{}
	for _, is := range rep.Issues {
		got[is.Type] = append(got[is.Type], is.RefNo)
	}
	for typ, ref := range want {
		if refs := got[typ]; len(refs) != 1 || refs[0] != ref {
			t.Errorf("%s: got %v, want [%s]", typ, refs, ref)
		}
	}
	for typ := range got {
		if _, ok := want[typ]; !ok {
			t.Errorf("unexpected issue type %s: %v", typ, got[typ])
		}
	}
	if rep.Count(reconcile.SeverityWarn) != 2 { // ORDER_OVERDUE、CALLBACK_REJECTED
		t.Errorf("warnings=%d", rep.Count(reconcile.SeverityWarn))
	}

	// 非 dry-run：写入运行记录与问题清单。
	now := time.Now().UTC()
	persisted, err := reconcile.Run(context.Background(), env.db, reconcile.Options{
		TenantID: f.TenantID, From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	must(t, err)
	if persisted.RunID == 0 || len(persisted.Issues) != len(rep.Issues) {
		t.Fatalf("persisted run %d issues %d", persisted.RunID, len(persisted.Issues))
	}
	var run struct {
		TenantID   *uint64
		Status     string
		IssueCount int
	}
	must(t, env.db.Raw(`SELECT tenant_id, status, issue_count FROM reconciliation_runs WHERE id = ?`, persisted.RunID).Scan(&run).Error)
	if run.Status != "DONE" || run.IssueCount != len(rep.Issues) || run.TenantID == nil || *run.TenantID != f.TenantID {
		t.Errorf("run row %+v", run)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM reconciliation_issues WHERE tenant_id = ? AND run_id = ? AND status = 'OPEN'
		AND JSON_EXTRACT(detail, '$.severity') IS NOT NULL`, persisted.RunID); n != int64(len(rep.Issues)) {
		t.Errorf("issue rows=%d", n)
	}
}

// 窗口外的订单不检查；分页（BatchSize=7）不漏单、不重单。
func TestReconcileWindowAndPaging(t *testing.T) {
	f := newTenant(t, 100)
	var nos []string
	for range 16 {
		no, _ := f.mustCreateOrder(t, line{"SKU-A", 1})
		nos = append(nos, no)
	}
	// 让两张单落在同一毫秒，验证 (created_at, id) 键集分页。
	must(t, env.db.Exec(`UPDATE orders SET created_at = (SELECT c FROM (SELECT MIN(created_at) c FROM orders WHERE tenant_id = ?) x)
		WHERE tenant_id = ? AND order_no IN ?`, f.TenantID, f.TenantID, nos[6:9]).Error)
	// 一张移到窗口外，并把它弄坏：窗口外的问题不该出现。
	must(t, env.db.Exec(`UPDATE orders SET created_at = NOW(3) - INTERVAL 3 DAY, total_amount = 1 WHERE tenant_id = ? AND order_no = ?`,
		f.TenantID, nos[0]).Error)

	rep := f.assertReconciled(t)
	if rep.OrdersChecked != 15 {
		t.Errorf("orders checked=%d, want 15", rep.OrdersChecked)
	}
	now := time.Now().UTC()
	wide, err := reconcile.Run(context.Background(), env.db, reconcile.Options{
		TenantID: f.TenantID, From: now.Add(-4 * 24 * time.Hour), To: now.Add(time.Minute), DryRun: true, BatchSize: 4})
	must(t, err)
	if wide.OrdersChecked != 16 || len(wide.Issues) != 1 || wide.Issues[0].Type != reconcile.TypeOrderTotalMismatch {
		t.Errorf("wide window: orders=%d issues=%+v", wide.OrdersChecked, wide.Issues)
	}
}

// 全租户运行：未知 payment_no 的被拒回调归到 tenant_id = 0。
func TestReconcileAllTenantsUnattributedCallback(t *testing.T) {
	f := newTenant(t, 10)
	f.mustCreateOrder(t, line{"SKU-A", 1})
	pno := "P-UNKNOWN-" + randHex(4)
	if r := callback(t, paySuccess(t, pno, 100), env.cfg.Payment.MockSecret); r.Body["result"] != "REJECTED" {
		t.Fatalf("callback %s", r.Raw)
	}
	now := time.Now().UTC()
	rep, err := reconcile.Run(context.Background(), env.db, reconcile.Options{From: now.Add(-time.Minute), To: now.Add(time.Minute), DryRun: true})
	must(t, err)
	found := false
	for _, is := range rep.Issues {
		if is.RefNo == pno && is.TenantID == 0 && is.Type == reconcile.TypeCallbackRejected {
			found = true
		}
		if is.TenantID == f.TenantID {
			t.Errorf("tenant %d should be clean: %+v", f.TenantID, is)
		}
	}
	if !found {
		t.Errorf("unattributed rejected callback not reported")
	}
	if rep.Tenants < 1 || rep.OrdersChecked < 1 {
		t.Errorf("tenants=%d orders=%d", rep.Tenants, rep.OrdersChecked)
	}
	if _, err := reconcile.Run(context.Background(), env.db, reconcile.Options{TenantID: 1 << 62, From: now.Add(-time.Minute), To: now}); !errors.Is(err, reconcile.ErrUnknownTenant) {
		t.Errorf("unknown tenant: %v", err)
	}
}

// 混合并发负载：多个用户随机下单、支付（含重投、失败重试）、取消、取消与支付竞争、迟到支付。
// 结束后库存守恒、对账只剩迟到支付，且迟到支付数 = LATE_PAYMENT 退款单数。
func TestMixedWorkloadReconciles(t *testing.T) {
	const workers, opsPerWorker, initial = 12, 15, 60
	f := newTenant(t, initial, initial, initial)
	secret := env.cfg.Payment.MockSecret
	var mu sync.Mutex
	scenarios := map[string]int{}
	note := func(s string) { mu.Lock(); scenarios[s]++; mu.Unlock() }

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), uint64(time.Now().UnixNano())))
			for range opsPerWorker {
				lines := []line{{f.SKUs[rng.IntN(3)], 1 + rng.IntN(3)}}
				if rng.IntN(2) == 0 {
					lines = append(lines, line{f.SKUs[rng.IntN(3)], 1})
				}
				r := f.createOrder(t, "mix-"+randHex(8), lines...)
				if r.Code == http.StatusConflict {
					note("sold_out")
					continue
				}
				if r.Code != http.StatusCreated {
					t.Errorf("create: %d %s", r.Code, r.Raw)
					return
				}
				no, total := r.Body["order_no"].(string), int64(r.Body["total_amount"].(float64))
				cancel := func() int { return do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil).Code }
				pay := func() string {
					pr := do(t, http.MethodPost, "/api/v1/orders/"+no+"/payments", f.Token, nil, nil)
					if pr.Code != http.StatusCreated && pr.Code != http.StatusOK {
						t.Errorf("create payment: %d %s", pr.Code, pr.Raw)
						return ""
					}
					return pr.Body["payment_no"].(string)
				}
				switch s := rng.IntN(6); s {
				case 0:
					note("pending")
				case 1:
					n := paySuccess(t, pay(), total)
					for range 1 + rng.IntN(3) {
						callback(t, n, secret)
					}
					note("paid")
				case 2:
					cancel()
					note("cancelled")
				case 3:
					failed := paySuccess(t, pay(), total)
					failed.Result = mockchannel.ResultFailed
					callback(t, failed, secret)
					callback(t, paySuccess(t, pay(), total), secret)
					note("failed_then_paid")
				case 4:
					n := paySuccess(t, pay(), total)
					var inner sync.WaitGroup
					inner.Add(2)
					go func() { defer inner.Done(); cancel() }()
					go func() { defer inner.Done(); callback(t, n, secret) }()
					inner.Wait()
					note("race")
				case 5:
					pno := pay()
					cancel()
					callback(t, paySuccess(t, pno, total), secret)
					note("late_payment")
				}
			}
		}()
	}
	wg.Wait()
	t.Logf("scenarios: %v", scenarios)

	for _, sku := range f.SKUs {
		f.assertStockInvariants(t, sku, initial)
	}
	rep := f.assertReconciled(t, reconcile.TypeLatePayment)
	latePayments := f.count(t, `SELECT COUNT(*) FROM refunds WHERE tenant_id = ? AND reason = 'LATE_PAYMENT'`)
	if got := int64(rep.ByType()[reconcile.TypeLatePayment]); got != latePayments {
		t.Errorf("LATE_PAYMENT issues=%d, refunds=%d", got, latePayments)
	}
	orders := f.count(t, `SELECT COUNT(*) FROM orders WHERE tenant_id = ?`)
	if int64(rep.OrdersChecked) != orders {
		t.Errorf("orders checked=%d, in db=%d", rep.OrdersChecked, orders)
	}
	if scenarios["late_payment"] > 0 && latePayments < int64(scenarios["late_payment"]) {
		t.Errorf("late payments=%d < scenario count %d", latePayments, scenarios["late_payment"])
	}
	t.Logf("reconciled %d orders, %d late payments", rep.OrdersChecked, latePayments)
}
