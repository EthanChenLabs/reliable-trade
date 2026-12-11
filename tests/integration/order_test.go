package integration

import (
	"net/http"
	"sync"
	"testing"
)

func TestCreateOrderReservesStock(t *testing.T) {
	f := newTenant(t, 100, 50)
	r := f.createOrder(t, "create-ok-0001", line{"SKU-A", 2}, line{"SKU-B", 1}, line{"SKU-A", 1})
	if r.Code != http.StatusCreated {
		t.Fatalf("got %d %s", r.Code, r.Raw)
	}
	if r.Body["status"] != "PENDING_PAYMENT" || r.Body["total_amount"].(float64) != 3*1000+2000 {
		t.Fatalf("unexpected body %s", r.Raw)
	}
	if items := r.Body["items"].([]any); len(items) != 2 {
		t.Fatalf("same sku should be merged, items=%v", items)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{97, 3}) {
		t.Errorf("SKU-A stock %+v", s)
	}
	if s := f.stock(t, "SKU-B"); s != (stock{49, 1}) {
		t.Errorf("SKU-B stock %+v", s)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE tenant_id = ? AND status = 'RESERVED'`); n != 2 {
		t.Errorf("reservations=%d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM order_status_logs WHERE tenant_id = ? AND event = 'CREATE' AND request_id IS NOT NULL`); n != 1 {
		t.Errorf("status logs=%d", n)
	}
	f.assertStockInvariants(t, "SKU-A", 100)
	f.assertStockInvariants(t, "SKU-B", 50)
}

func TestCreateOrderRequiresAuthAndKey(t *testing.T) {
	f := newTenant(t, 10)
	if r := do(t, http.MethodPost, "/api/v1/orders", "", map[string]any{"items": []line{{"SKU-A", 1}}},
		map[string]string{"Idempotency-Key": "no-token-0001"}); r.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", r.Code)
	}
	if r := do(t, http.MethodPost, "/api/v1/orders", f.Token, map[string]any{"items": []line{{"SKU-A", 1}}}, nil); r.Code != http.StatusBadRequest {
		t.Errorf("no idempotency key: %d %s", r.Code, r.Raw)
	}
	if r := f.createOrder(t, "bad-qty-0001", line{"SKU-A", 0}); r.Code != http.StatusBadRequest {
		t.Errorf("zero quantity: %d", r.Code)
	}
	if r := f.createOrder(t, "unknown-sku-01", line{"NOPE", 1}); r.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown sku: %d", r.Code)
	}
}

func TestCreateOrderIdempotentReplay(t *testing.T) {
	f := newTenant(t, 10)
	first := f.createOrder(t, "same-key-0001", line{"SKU-A", 2})
	second := f.createOrder(t, "same-key-0001", line{"SKU-A", 2})
	if first.Code != http.StatusCreated || second.Code != http.StatusOK {
		t.Fatalf("codes %d %d", first.Code, second.Code)
	}
	if second.Header.Get("Idempotent-Replayed") != "true" || first.Body["order_no"] != second.Body["order_no"] {
		t.Fatalf("replay mismatch: %s vs %s", first.Raw, second.Raw)
	}
	if r := f.createOrder(t, "same-key-0001", line{"SKU-A", 3}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key different body: %d %s", r.Code, r.Raw)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{8, 2}) {
		t.Errorf("stock should be reserved once: %+v", s)
	}
	// 另一个用户用同一个键：键按租户唯一，也视为误用。
	other := f.tokenFor(f.UserID + 1_000_000)
	r := do(t, http.MethodPost, "/api/v1/orders", other, map[string]any{"items": []line{{"SKU-A", 2}}},
		map[string]string{"Idempotency-Key": "same-key-0001"})
	if r.Code != http.StatusUnprocessableEntity {
		t.Errorf("other user same key: %d %s", r.Code, r.Raw)
	}
}

func TestCreateOrderConcurrentSameKey(t *testing.T) {
	f := newTenant(t, 100)
	const n = 20
	var wg sync.WaitGroup
	results := make([]resp, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = f.createOrder(t, "concurrent-key-1", line{"SKU-A", 1})
		}()
	}
	wg.Wait()
	created := 0
	for _, r := range results {
		switch r.Code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("unexpected %d %s", r.Code, r.Raw)
		}
		if r.Body["order_no"] != results[0].Body["order_no"] {
			t.Fatalf("different orders returned for one key")
		}
	}
	if created != 1 {
		t.Errorf("created=%d, want 1", created)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM orders WHERE tenant_id = ?`); n != 1 {
		t.Errorf("orders=%d", n)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{99, 1}) {
		t.Errorf("stock %+v", s)
	}
}

func TestCreateOrderInsufficientStockRollsBackWholeOrder(t *testing.T) {
	f := newTenant(t, 10, 1)
	r := f.createOrder(t, "insufficient-01", line{"SKU-A", 5}, line{"SKU-B", 2})
	if r.Code != http.StatusConflict || r.Body["code"] != "INSUFFICIENT_STOCK" {
		t.Fatalf("got %d %s", r.Code, r.Raw)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM orders WHERE tenant_id = ?`); n != 0 {
		t.Errorf("orders=%d", n)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{10, 0}) {
		t.Errorf("SKU-A should be rolled back: %+v", s)
	}
	// 失败不占用幂等键：补货后用同一个键重试可以成功。
	must(t, env.db.Exec(`UPDATE inventories SET available = 5 WHERE tenant_id = ? AND available = 1`, f.TenantID).Error)
	if r := f.createOrder(t, "insufficient-01", line{"SKU-A", 5}, line{"SKU-B", 2}); r.Code != http.StatusCreated {
		t.Fatalf("retry after restock: %d %s", r.Code, r.Raw)
	}
}

func TestNoOversellUnderConcurrency(t *testing.T) {
	const stockQty, buyers = 10, 40
	f := newTenant(t, stockQty)
	var wg sync.WaitGroup
	codes := make([]int, buyers)
	for i := range buyers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = f.createOrder(t, "buyer-"+randHex(6), line{"SKU-A", 1}).Code
		}()
	}
	wg.Wait()
	ok, sold := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			ok++
		case http.StatusConflict:
			sold++
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	if ok != stockQty || sold != buyers-stockQty {
		t.Errorf("ok=%d sold_out=%d", ok, sold)
	}
	if s := f.stock(t, "SKU-A"); s != (stock{0, stockQty}) {
		t.Errorf("stock %+v", s)
	}
	f.assertStockInvariants(t, "SKU-A", stockQty)
	f.assertReconciled(t)
}

func TestCancelReleasesStockAndIsIdempotent(t *testing.T) {
	f := newTenant(t, 10)
	no, _ := f.mustCreateOrder(t, line{"SKU-A", 3})
	pno := f.mustCreatePayment(t, no)
	for i := range 2 {
		r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/cancel", f.Token, nil, nil)
		if r.Code != http.StatusOK || r.Body["status"] != "CANCELLED" {
			t.Fatalf("cancel #%d: %d %s", i, r.Code, r.Raw)
		}
	}
	if s := f.stock(t, "SKU-A"); s != (stock{10, 0}) {
		t.Errorf("stock %+v", s)
	}
	if st := f.paymentStatus(t, pno); st != "CLOSED" {
		t.Errorf("pending payment should be closed, got %s", st)
	}
	if r := do(t, http.MethodPost, "/api/v1/orders/"+no+"/payments", f.Token, nil, nil); r.Code != http.StatusConflict {
		t.Errorf("pay cancelled order: %d", r.Code)
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t)
}

func TestTenantIsolation(t *testing.T) {
	a := newTenant(t, 10)
	b := newTenant(t, 10)
	no, _ := a.mustCreateOrder(t, line{"SKU-A", 1})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/orders/" + no},
		{http.MethodPost, "/api/v1/orders/" + no + "/cancel"},
		{http.MethodPost, "/api/v1/orders/" + no + "/payments"},
	} {
		if r := do(t, tc.method, tc.path, b.Token, nil, nil); r.Code != http.StatusNotFound {
			t.Errorf("tenant B %s %s: %d %s", tc.method, tc.path, r.Code, r.Raw)
		}
	}
	// 同租户的其他用户也看不到。
	if r := do(t, http.MethodGet, "/api/v1/orders/"+no, a.tokenFor(a.UserID+1_000_000), nil, nil); r.Code != http.StatusNotFound {
		t.Errorf("other user: %d", r.Code)
	}
	// 伪造的租户请求头被忽略。
	if r := do(t, http.MethodGet, "/api/v1/orders/"+no, b.Token, nil, map[string]string{"X-Tenant-ID": "1"}); r.Code != http.StatusNotFound {
		t.Errorf("header spoof: %d", r.Code)
	}
	if r := do(t, http.MethodGet, "/api/v1/orders/"+no, a.Token, nil, nil); r.Code != http.StatusOK {
		t.Errorf("owner: %d", r.Code)
	}
}
