// Package integration 是需要真实 MySQL 的集成测试。
//
// 设置 RT_TEST_MYSQL_DSN 后运行，否则全部跳过：
//
//	RT_TEST_MYSQL_DSN='rt:rt@tcp(127.0.0.1:3306)/reliable_trade?parseTime=true&loc=UTC' go test ./tests/integration/...
//
// 测试会先执行全部迁移。每个测试创建自己的租户，数据按 tenant_id 天然隔离，可在同一个库里重复运行。
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/migrator"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
	"github.com/EthanChenLabs/reliable-trade/internal/user"
	"github.com/EthanChenLabs/reliable-trade/migrations"
)

var (
	env *testEnv
)

type testEnv struct {
	db     *gorm.DB
	srv    *httptest.Server
	cfg    config.Config
	auth   *auth.Verifier
	orders *order.Service
}

func TestMain(m *testing.M) {
	dsn := os.Getenv("RT_TEST_MYSQL_DSN")
	if dsn == "" {
		fmt.Println("RT_TEST_MYSQL_DSN not set, skipping integration tests")
		os.Exit(0)
	}
	code, err := setup(dsn, m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration setup:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func setup(dsn string, m *testing.M) (int, error) {
	log := slog.New(slog.DiscardHandler)
	if os.Getenv("RT_TEST_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	mg, err := migrator.New(migrations.FS, dsn, log)
	if err != nil {
		return 0, err
	}
	if err := migrator.Up(mg); err != nil {
		return 0, err
	}
	_, _ = mg.Close()

	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.MySQL.DSN = dsn
	cfg.MySQL.MaxOpenConns = 50
	cfg.MySQL.MaxIdleConns = 50
	db, err := database.Open(context.Background(), cfg.MySQL, log)
	if err != nil {
		return 0, err
	}
	defer database.Close(db)
	verifier, _ := auth.NewHS256(cfg.Auth.JWTSecret)
	deps := &app.Deps{Config: cfg, Log: log, DB: db, Auth: verifier}

	engine, orders := newEngine(deps)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	env = &testEnv{db: db, srv: srv, cfg: cfg, auth: verifier, orders: orders}
	return m.Run(), nil
}

// newEngine 按 deps 装配与 cmd/server 相同的路由。
func newEngine(deps *app.Deps) (http.Handler, *order.Service) {
	engine := httpserver.NewEngine("test", deps.Log)
	api := engine.Group("/api/v1")
	inv := inventory.New(deps)
	ord := order.New(deps, inv.Service())
	pay := payment.New(deps, ord.Service())
	ord.Service().SetPaymentCloser(pay.Service())
	users := user.New(deps)
	users.RegisterRoutes(engine.Group("/v1"))
	for _, mod := range []app.Module{users, inv, ord, pay} {
		mod.RegisterRoutes(api)
	}
	return engine, ord.Service()
}

// ---- 数据准备 ----

type fixture struct {
	TenantID   uint64
	TenantCode string
	UserID     uint64
	Token      string
	SKUs       []string
	t          *testing.T
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newTenant 创建一个独立租户、一个用户，以及给定库存的商品（SKU-A、SKU-B …，单价 1000、2000 …）。
func newTenant(t *testing.T, stocks ...int) *fixture {
	t.Helper()
	db := env.db
	code := "it-" + randHex(6)
	must(t, db.Exec(`INSERT INTO tenants (code, name) VALUES (?, ?)`, code, t.Name()).Error)
	f := &fixture{t: t, TenantCode: code}
	must(t, db.Raw(`SELECT id FROM tenants WHERE code = ?`, code).Scan(&f.TenantID).Error)
	must(t, db.Exec(`INSERT INTO users (tenant_id, email, password_hash) VALUES (?, 'u@example.com', '!')`, f.TenantID).Error)
	must(t, db.Raw(`SELECT id FROM users WHERE tenant_id = ?`, f.TenantID).Scan(&f.UserID).Error)
	for i, s := range stocks {
		sku := fmt.Sprintf("SKU-%c", 'A'+i)
		must(t, db.Exec(`INSERT INTO products (tenant_id, sku, name, price_amount) VALUES (?, ?, ?, ?)`,
			f.TenantID, sku, sku, (i+1)*1000).Error)
		must(t, db.Exec(`INSERT INTO inventories (tenant_id, product_id, available)
			SELECT tenant_id, id, ? FROM products WHERE tenant_id = ? AND sku = ?`, s, f.TenantID, sku).Error)
		f.SKUs = append(f.SKUs, sku)
	}
	f.Token = f.tokenFor(f.UserID)
	return f
}

func (f *fixture) tokenFor(uid uint64) string {
	tok, err := env.auth.Sign(auth.Claims{Subject: fmt.Sprint(uid), TenantID: f.TenantID, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	must(f.t, err)
	return tok
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ---- HTTP 辅助 ----

type resp struct {
	Code   int
	Header http.Header
	Body   map[string]any
	Raw    string
}

func do(t *testing.T, method, path, token string, body any, headers map[string]string) resp {
	t.Helper()
	return doURL(t, env.srv.URL, method, path, token, body, headers)
}

func doURL(t *testing.T, base, method, path, token string, body any, headers map[string]string) resp {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	out := resp{Code: r.StatusCode, Header: r.Header, Raw: string(raw)}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

type line struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

func (f *fixture) createOrder(t *testing.T, key string, lines ...line) resp {
	t.Helper()
	return do(t, http.MethodPost, "/api/v1/orders", f.Token, map[string]any{"items": lines},
		map[string]string{"Idempotency-Key": key})
}

func (f *fixture) mustCreateOrder(t *testing.T, lines ...line) (orderNo string, total int64) {
	t.Helper()
	r := f.createOrder(t, "k-"+randHex(8), lines...)
	if r.Code != http.StatusCreated {
		t.Fatalf("create order: %d %s", r.Code, r.Raw)
	}
	return r.Body["order_no"].(string), int64(r.Body["total_amount"].(float64))
}

func (f *fixture) mustCreatePayment(t *testing.T, orderNo string) string {
	t.Helper()
	r := do(t, http.MethodPost, "/api/v1/orders/"+orderNo+"/payments", f.Token, nil, nil)
	if r.Code != http.StatusCreated {
		t.Fatalf("create payment: %d %s", r.Code, r.Raw)
	}
	return r.Body["payment_no"].(string)
}

func callback(t *testing.T, n mockchannel.PaymentNotification, secret string) resp {
	t.Helper()
	return callbackURL(t, env.srv.URL, n, secret)
}

func callbackURL(t *testing.T, base string, n mockchannel.PaymentNotification, secret string) resp {
	t.Helper()
	body, sig := mockchannel.Encode(secret, n)
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/payments/callbacks/mock", bytes.NewReader(body))
	req.Header.Set(mockchannel.SignatureHeader, sig)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	out := resp{Code: r.StatusCode, Raw: string(raw)}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

func paySuccess(t *testing.T, paymentNo string, amount int64) mockchannel.PaymentNotification {
	return mockchannel.PaymentNotification{PaymentNo: paymentNo, ChannelTxnID: "TXN" + randHex(8),
		Result: mockchannel.ResultSuccess, Amount: amount, Currency: "CNY"}
}

// ---- 数据库断言 ----

func (f *fixture) orderStatus(t *testing.T, orderNo string) string {
	var s string
	must(t, env.db.Raw(`SELECT status FROM orders WHERE tenant_id = ? AND order_no = ?`, f.TenantID, orderNo).Scan(&s).Error)
	return s
}

func (f *fixture) paymentStatus(t *testing.T, paymentNo string) string {
	var s string
	must(t, env.db.Raw(`SELECT status FROM payments WHERE tenant_id = ? AND payment_no = ?`, f.TenantID, paymentNo).Scan(&s).Error)
	return s
}

func (f *fixture) count(t *testing.T, query string, args ...any) int64 {
	var n int64
	must(t, env.db.Raw(query, append([]any{f.TenantID}, args...)...).Scan(&n).Error)
	return n
}

type stock struct{ Available, Reserved int }

func (f *fixture) stock(t *testing.T, sku string) stock {
	var s stock
	must(t, env.db.Raw(`SELECT i.available, i.reserved FROM inventories i JOIN products p ON p.id = i.product_id
		WHERE p.tenant_id = ? AND p.sku = ?`, f.TenantID, sku).Scan(&s).Error)
	return s
}

// assertStockInvariants 校验状态机文档 §4 的库存不变量：
// reserved = Σ RESERVED 预占；初始库存 = available + reserved + Σ CONFIRMED。
func (f *fixture) assertStockInvariants(t *testing.T, sku string, initial int) {
	t.Helper()
	s := f.stock(t, sku)
	var agg struct{ Reserved, Confirmed int }
	must(t, env.db.Raw(`SELECT
		COALESCE(SUM(CASE WHEN r.status = 'RESERVED' THEN r.quantity END), 0) AS reserved,
		COALESCE(SUM(CASE WHEN r.status = 'CONFIRMED' THEN r.quantity END), 0) AS confirmed
		FROM inventory_reservations r JOIN products p ON p.id = r.product_id
		WHERE r.tenant_id = ? AND p.sku = ?`, f.TenantID, sku).Scan(&agg).Error)
	if s.Available < 0 || s.Reserved < 0 {
		t.Errorf("%s: negative stock %+v", sku, s)
	}
	if s.Reserved != agg.Reserved {
		t.Errorf("%s: inventories.reserved=%d but Σ RESERVED=%d", sku, s.Reserved, agg.Reserved)
	}
	if s.Available+s.Reserved+agg.Confirmed != initial {
		t.Errorf("%s: available(%d)+reserved(%d)+confirmed(%d) != initial(%d)", sku, s.Available, s.Reserved, agg.Confirmed, initial)
	}
}

// ---- 对账 ----

// reconcileTenant 对本租户做一次只读对账（dry-run），窗口覆盖测试期间创建的全部订单。
func (f *fixture) reconcileTenant(t *testing.T) reconcile.Report {
	t.Helper()
	now := time.Now().UTC()
	rep, err := reconcile.Run(context.Background(), env.db, reconcile.Options{
		TenantID: f.TenantID, From: now.Add(-time.Hour), To: now.Add(time.Hour), DryRun: true, BatchSize: 7})
	must(t, err)
	return rep
}

// assertReconciled 断言对账只发现 allowed 中列出的问题类型（通常为空，或迟到支付 LATE_PAYMENT）。
func (f *fixture) assertReconciled(t *testing.T, allowed ...string) reconcile.Report {
	t.Helper()
	rep := f.reconcileTenant(t)
	for _, is := range rep.Issues {
		if !slices.Contains(allowed, is.Type) {
			t.Errorf("reconcile: unexpected %s %s %s %v", is.Severity, is.Type, is.RefNo, is.Detail)
		}
	}
	return rep
}
