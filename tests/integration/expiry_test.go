package integration

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
)

func (f *fixture) expire(t *testing.T, no string, at time.Time) {
	t.Helper()
	must(t, env.db.Exec("UPDATE orders SET expires_at = ? WHERE tenant_id = ? AND order_no = ?", at, f.TenantID, no).Error)
}

// 测试只扫描本次创建的租户，避免触碰共享开发库中的其他订单。
func expiredPage(t *testing.T, cutoff time.Time, after order.ExpiryCandidate, tids ...uint64) order.ExpiryCandidate {
	t.Helper()
	db := env.db.Where("tenant_id IN ?", tids)
	page, err := env.orders.SystemScanExpired(t.Context(), db, cutoff, after, 1)
	must(t, err)
	if len(page) != 1 {
		t.Fatalf("expected one expired order, got %+v", page)
	}
	return page[0]
}

func TestExpiryPaginationAndLatePayment(t *testing.T) {
	a, b := newTenant(t, 10, 5), newTenant(t, 7)
	no, total := a.mustCreateOrder(t, line{"SKU-A", 2}, line{"SKU-B", 3})
	pno := a.mustCreatePayment(t, no)
	other, _ := b.mustCreateOrder(t, line{"SKU-A", 1})
	fresh, _ := b.mustCreateOrder(t, line{"SKU-A", 2})
	cutoff := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	a.expire(t, no, cutoff)
	b.expire(t, other, cutoff)

	first := expiredPage(t, cutoff, order.ExpiryCandidate{}, a.TenantID, b.TenantID)
	second := expiredPage(t, cutoff, first, a.TenantID, b.TenantID)
	if first.TenantID != a.TenantID || second.TenantID != b.TenantID {
		t.Fatalf("wrong page order: %+v %+v", first, second)
	}
	for _, c := range []order.ExpiryCandidate{first, second} {
		closed, err := env.orders.CloseExpired(t.Context(), env.db, c)
		must(t, err)
		if !closed {
			t.Fatalf("did not close %+v", c)
		}
	}
	if a.orderStatus(t, no) != "CLOSED" || a.paymentStatus(t, pno) != "CLOSED" ||
		b.orderStatus(t, other) != "CLOSED" || b.orderStatus(t, fresh) != "PENDING_PAYMENT" {
		t.Fatal("unexpected order or payment state after expiry")
	}
	if a.stock(t, "SKU-A") != (stock{10, 0}) || a.stock(t, "SKU-B") != (stock{5, 0}) || b.stock(t, "SKU-A") != (stock{5, 2}) {
		t.Fatal("incorrect stock after expiry")
	}
	a.assertReconciled(t)
	b.assertReconciled(t)

	n := paySuccess(t, pno, total)
	if r := callback(t, n, env.cfg.Payment.MockSecret); r.Body["reason"] != "late_payment_refund" {
		t.Fatalf("late callback: %s", r.Raw)
	}
	if r := callback(t, n, env.cfg.Payment.MockSecret); r.Body["result"] != "DUPLICATE" {
		t.Fatalf("duplicate: %s", r.Raw)
	}
	if a.orderStatus(t, no) != "CLOSED" || a.paymentStatus(t, pno) != "SUCCEEDED" ||
		a.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id = ? AND amount = ? AND status = 'PENDING'", total) != 1 {
		t.Fatal("expected one full refund for the closed order")
	}
	a.assertReconciled(t, "LATE_PAYMENT")
}

func TestExpiryConcurrentWorkers(t *testing.T) {
	f := newTenant(t, 10)
	no, _ := f.mustCreateOrder(t, line{"SKU-A", 3})
	pno := f.mustCreatePayment(t, no)
	now := time.Now().UTC()
	f.expire(t, no, now.Add(-time.Minute))
	c := expiredPage(t, now, order.ExpiryCandidate{}, f.TenantID)
	const workers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]bool, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			ok, err := env.orders.CloseExpired(t.Context(), env.db, c)
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
			}
			results[i] = ok
		})
	}
	close(start)
	wg.Wait()
	closed := 0
	for _, ok := range results {
		if ok {
			closed++
		}
	}
	logs := f.count(t, "SELECT COUNT(*) FROM order_status_logs WHERE tenant_id = ? AND event = 'TIMEOUT' AND operator = 'system:order-timeout'")
	if closed != 1 || logs != 1 || f.paymentStatus(t, pno) != "CLOSED" || f.stock(t, "SKU-A") != (stock{10, 0}) {
		t.Fatalf("closed=%d logs=%d payment=%s stock=%+v", closed, logs, f.paymentStatus(t, pno), f.stock(t, "SKU-A"))
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t)
}

func TestExpiryVersusPaymentRace(t *testing.T) {
	const rounds = 12
	f := newTenant(t, rounds)
	closedCount := 0
	for range rounds {
		no, amount := f.mustCreateOrder(t, line{"SKU-A", 1})
		pno := f.mustCreatePayment(t, no)
		now := time.Now().UTC()
		f.expire(t, no, now.Add(-time.Minute))
		c := expiredPage(t, now, order.ExpiryCandidate{}, f.TenantID)
		var closed bool
		var err error
		var wg sync.WaitGroup
		wg.Go(func() { closed, err = env.orders.CloseExpired(t.Context(), env.db, c) })
		r := callback(t, paySuccess(t, pno, amount), env.cfg.Payment.MockSecret)
		wg.Wait()
		must(t, err)
		if r.Body["result"] != "APPLIED" || f.paymentStatus(t, pno) != "SUCCEEDED" {
			t.Fatalf("callback: %s", r.Raw)
		}
		st := f.orderStatus(t, no)
		if closed {
			closedCount++
			if st != "CLOSED" || r.Body["reason"] != "late_payment_refund" {
				t.Fatalf("expiry won: order=%s callback=%s", st, r.Raw)
			}
		} else if st != "PAID" {
			t.Fatalf("callback won: order=%s", st)
		}
	}
	if n := f.count(t, "SELECT COUNT(*) FROM refunds WHERE tenant_id = ?"); n != int64(closedCount) {
		t.Errorf("refunds=%d closed=%d", n, closedCount)
	}
	f.assertStockInvariants(t, "SKU-A", rounds)
	if rep := f.assertReconciled(t, "LATE_PAYMENT"); len(rep.Issues) != closedCount {
		t.Errorf("issues=%d closed=%d", len(rep.Issues), closedCount)
	}
}

type failingCloser struct{ order.PaymentCloser }

func (f failingCloser) CloseOpenPayments(ctx context.Context, tx *gorm.DB, id uint64) error {
	if err := f.PaymentCloser.CloseOpenPayments(ctx, tx, id); err != nil {
		return err
	}
	return errors.New("injected payment failure")
}

func TestExpiryRollbackAndDeadlineRecheck(t *testing.T) {
	f := newTenant(t, 10)
	no, amount := f.mustCreateOrder(t, line{"SKU-A", 3})
	pno := f.mustCreatePayment(t, no)
	now := time.Now().UTC()
	f.expire(t, no, now.Add(-time.Minute))
	c := expiredPage(t, now, order.ExpiryCandidate{}, f.TenantID)
	svc := order.NewService(inventory.NewService(), env.cfg.Order.PayTimeout)
	svc.SetPaymentCloser(failingCloser{payment.NewService(svc)})
	if closed, err := svc.CloseExpired(t.Context(), env.db, c); err == nil || closed {
		t.Fatalf("failure did not roll back: closed=%v err=%v", closed, err)
	}
	f.expire(t, no, now.Add(time.Minute))
	closed, err := env.orders.CloseExpired(t.Context(), env.db, c)
	must(t, err)
	if closed || f.orderStatus(t, no) != "PENDING_PAYMENT" || f.paymentStatus(t, pno) != "PENDING" || f.stock(t, "SKU-A") != (stock{7, 3}) {
		t.Fatal("failed transaction or stale candidate changed order, payment or stock")
	}
	// 已扫描但尚未关单时支付成功，旧候选不能再释放已确认的库存。
	f.expire(t, no, c.ExpiresAt)
	if r := callback(t, paySuccess(t, pno, amount), env.cfg.Payment.MockSecret); r.Body["result"] != "APPLIED" {
		t.Fatalf("callback: %s", r.Raw)
	}
	closed, err = env.orders.CloseExpired(t.Context(), env.db, c)
	must(t, err)
	if closed || f.orderStatus(t, no) != "PAID" || f.stock(t, "SKU-A") != (stock{7, 0}) {
		t.Fatal("expiry changed a paid order")
	}
	f.assertReconciled(t)
}
