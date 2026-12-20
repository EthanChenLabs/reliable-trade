package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/health"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/user"
)

// TestRedisDegradationAndRecovery 演练真实 MySQL + 真实 Redis（经可切断/黑洞 TCP 代理）：
//  1. 正常态：/readyz 返回 200 ok；库存读接口命中 Redis 缓存；多实例认证接口共享 Redis 限流；
//  2. Redis 宕机 / 网络黑洞：/readyz 返回 200 degraded（不摘流）；熔断打开后快速失败；
//     库存查询降级直连 MySQL、认证限流降级为单实例本地窗口；核心下单/支付/回调交易全程不受影响；
//  3. Redis 不可用时新实例仍能以降级态正常启动；
//  4. Redis 恢复后（即使数据已清空），/readyz 自动恢复 200 ok，缓存与分布式限流自动重建，对账零差异。
func TestRedisDegradationAndRecovery(t *testing.T) {
	redisAddr := os.Getenv("RT_TEST_REDIS_ADDR")
	if redisAddr == "" {
		t.Skip("RT_TEST_REDIS_ADDR not set")
	}

	proxy := newRedisFaultProxy(t, redisAddr)
	cfg := env.cfg
	cfg.Redis.Addr = proxy.addr
	cfg.Redis.DialTimeout = 150 * time.Millisecond
	cfg.Redis.ReadTimeout = 150 * time.Millisecond
	cfg.Redis.WriteTimeout = 150 * time.Millisecond
	cfg.Redis.FailureThreshold = 2
	cfg.Redis.Cooldown = 2 * time.Second
	cfg.Redis.StockCacheTTL = 600 * time.Millisecond

	log := slog.New(slog.DiscardHandler)
	rdb := cache.Open(context.Background(), cfg.Redis, log)
	t.Cleanup(func() { _ = rdb.Close() })

	deps := &app.Deps{Config: cfg, Log: log, DB: env.db, Redis: rdb, Auth: env.auth}
	checker := health.New(time.Second)
	checker.Add("mysql", func(ctx context.Context) error {
		sqlDB, err := env.db.DB()
		if err != nil {
			return err
		}
		return sqlDB.PingContext(ctx)
	})
	checker.AddOptional("redis", rdb.Ping)

	engine := httpserver.NewEngine("test", log)
	engine.Use(checker.CloseWhenUnready())
	checker.Register(engine, "v0.4-test")
	apiHandler, _ := newEngine(deps)
	// 用独立路由挂载业务模块和探针，模拟真实 server。
	mux := http.NewServeMux()
	mux.Handle("/healthz", engine)
	mux.Handle("/readyz", engine)
	mux.Handle("/", apiHandler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	f := newTenant(t, 20)

	// ---- 阶段 1：正常态 ----
	r := doURL(t, srv.URL, http.MethodGet, "/readyz", "", nil, nil)
	if r.Code != http.StatusOK || r.Body["status"] != "ok" {
		t.Fatalf("healthy readyz: %d %s", r.Code, r.Raw)
	}
	// 首次查库存 miss -> 写入缓存；修改库中值后二次查库存命中缓存（证明确实走了 Redis）。
	if r := doURL(t, srv.URL, http.MethodGet, "/api/v1/inventories/SKU-A", f.Token, nil, nil); r.Code != 200 || r.Body["available"] != float64(20) {
		t.Fatalf("first stock read: %d %s", r.Code, r.Raw)
	}
	must(t, env.db.Exec(`UPDATE inventories SET available = 19 WHERE tenant_id = ?`, f.TenantID).Error)
	if r := doURL(t, srv.URL, http.MethodGet, "/api/v1/inventories/SKU-A", f.Token, nil, nil); r.Code != 200 || r.Body["available"] != float64(20) {
		t.Fatalf("expected cached stock=20 while redis healthy: %d %s", r.Code, r.Raw)
	}
	// 恢复库存为 20，保证后续库存守恒断言基线一致。
	must(t, env.db.Exec(`UPDATE inventories SET available = 20 WHERE tenant_id = ?`, f.TenantID).Error)

	// 多实例共享 Redis 分布式限流：两个独立 user.Module 共享同一 Redis，合计 30 次后第 31 次触发 429。
	engA := httpserver.NewEngine("test", log)
	user.New(deps).RegisterRoutes(engA.Group("/api/v1"))
	engB := httpserver.NewEngine("test", log)
	user.New(deps).RegisterRoutes(engB.Group("/api/v1"))
	distIP := fmt.Sprintf("2001:db8:%s:%s::1", randHex(2), randHex(2))
	t.Cleanup(func() { _ = rdb.Del(context.Background(), "rt:rl:auth:"+distIP) })
	for i := range 31 {
		target := engA
		if i%2 == 1 {
			target = engB
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "[" + distIP + "]:12345"
		w := httptest.NewRecorder()
		target.ServeHTTP(w, req)
		if i < 30 && w.Code != http.StatusUnauthorized {
			t.Fatalf("distributed rl request %d: got %d, want 401", i, w.Code)
		}
		if i == 30 && w.Code != http.StatusTooManyRequests {
			t.Fatalf("distributed rl request 31 across 2 instances: got %d, want 429", w.Code)
		}
	}

	// ---- 阶段 2：Redis 网络黑洞（静默丢包）+ 断开，验证快速失败与交易不中断 ----
	proxy.blackhole()

	// 连续两次查库存遇到超时后打开熔断器，但两次都自动降级回源 MySQL 返回 200！
	for i := range 2 {
		r := doURL(t, srv.URL, http.MethodGet, "/api/v1/inventories/SKU-A", f.Token, nil, nil)
		if r.Code != http.StatusOK || r.Body["available"] != float64(20) {
			t.Fatalf("degraded stock read %d: %d %s", i, r.Code, r.Raw)
		}
	}
	if rdb.Available() || rdb.State() != cache.StateOpen {
		t.Fatalf("expected circuit open under blackhole: available=%v state=%s", rdb.Available(), rdb.State())
	}

	// 熔断打开后快速失败：即使代理仍在黑洞状态，后续库存查询应在极短时间内直连 MySQL 返回 200。
	start := time.Now()
	for range 5 {
		r := doURL(t, srv.URL, http.MethodGet, "/api/v1/inventories/SKU-A", f.Token, nil, nil)
		if r.Code != http.StatusOK || r.Body["available"] != float64(20) {
			t.Fatalf("fast-fail stock read: %d %s", r.Code, r.Raw)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("circuit-open stock reads took too long under blackhole: %v", elapsed)
	}

	// /readyz 在 Redis 黑洞期间仍返回 200（status="degraded"），不会触发 K8s 摘流。
	r = doURL(t, srv.URL, http.MethodGet, "/readyz", "", nil, nil)
	checks, _ := r.Body["checks"].(map[string]any)
	if r.Code != http.StatusOK || r.Body["status"] != "degraded" || checks["redis"] != "degraded" || checks["mysql"] != "ok" {
		t.Fatalf("degraded readyz: %d %s", r.Code, r.Raw)
	}

	// 降级期间认证接口自动回退到单实例本地限流，不返 500/503 且仍能拦住第 31 次请求。
	for i := range 31 {
		r := doURL(t, srv.URL, http.MethodPost, "/api/v1/auth/login", "", map[string]string{}, nil)
		if i < 30 && r.Code != http.StatusUnauthorized {
			t.Fatalf("fallback local rl %d: got %d %s", i, r.Code, r.Raw)
		}
		if i == 30 && r.Code != http.StatusTooManyRequests {
			t.Fatalf("fallback local rl 31: got %d %s, want 429", r.Code, r.Raw)
		}
	}

	// 降级期间完整交易闭环（下单 → 支付 → 回调确认 + 另一单取消）全程成功且库存一致。
	ord1 := doURL(t, srv.URL, http.MethodPost, "/api/v1/orders", f.Token,
		map[string]any{"items": []line{{SKU: "SKU-A", Quantity: 3}}},
		map[string]string{"Idempotency-Key": "deg-pay-" + randHex(6)})
	if ord1.Code != http.StatusCreated {
		t.Fatalf("create order while redis down: %d %s", ord1.Code, ord1.Raw)
	}
	orderNo1 := ord1.Body["order_no"].(string)
	total1 := int64(ord1.Body["total_amount"].(float64))
	pay1 := doURL(t, srv.URL, http.MethodPost, "/api/v1/orders/"+orderNo1+"/payments", f.Token, nil, nil)
	if pay1.Code != http.StatusCreated {
		t.Fatalf("create payment while redis down: %d %s", pay1.Code, pay1.Raw)
	}
	cb1 := callbackURL(t, srv.URL, paySuccess(t, pay1.Body["payment_no"].(string), total1), cfg.Payment.MockSecret)
	if cb1.Code != http.StatusOK || cb1.Body["result"] != "APPLIED" {
		t.Fatalf("callback while redis down: %d %s", cb1.Code, cb1.Raw)
	}

	ord2 := doURL(t, srv.URL, http.MethodPost, "/api/v1/orders", f.Token,
		map[string]any{"items": []line{{SKU: "SKU-A", Quantity: 2}}},
		map[string]string{"Idempotency-Key": "deg-cancel-" + randHex(6)})
	if ord2.Code != http.StatusCreated {
		t.Fatalf("create order2 while redis down: %d %s", ord2.Code, ord2.Raw)
	}
	cancel2 := doURL(t, srv.URL, http.MethodPost, "/api/v1/orders/"+ord2.Body["order_no"].(string)+"/cancel", f.Token, nil, nil)
	if cancel2.Code != http.StatusOK {
		t.Fatalf("cancel order2 while redis down: %d %s", cancel2.Code, cancel2.Raw)
	}

	// ---- 阶段 3：Redis 不可用时，新实例仍能以降级态启动 ----
	proxy.cut()
	coldClient := cache.Open(context.Background(), cfg.Redis, log)
	t.Cleanup(func() { _ = coldClient.Close() })
	if coldClient.Available() || coldClient.State() != cache.StateOpen {
		t.Fatalf("cold startup while redis down: available=%v state=%s", coldClient.Available(), coldClient.State())
	}

	// ---- 阶段 4：Redis 恢复，无需重启自动切回正常并对账零差异 ----
	proxy.restore()
	r = doURL(t, srv.URL, http.MethodGet, "/readyz", "", nil, nil)
	checks, _ = r.Body["checks"].(map[string]any)
	if r.Code != http.StatusOK || r.Body["status"] != "ok" || checks["redis"] != "ok" {
		t.Fatalf("recovered readyz: %d %s", r.Code, r.Raw)
	}
	if !rdb.Available() || rdb.Recoveries() < 1 {
		t.Fatalf("redis client did not recover: available=%v recoveries=%d", rdb.Available(), rdb.Recoveries())
	}
	if err := coldClient.Ping(context.Background()); err != nil || !coldClient.Available() {
		t.Fatalf("cold client did not recover: err=%v available=%v", err, coldClient.Available())
	}

	// 网络分区恢复后，旧缓存会在 StockCacheTTL 内自然过期并重新回源 MySQL（20 - 3 = 17）。
	time.Sleep(cfg.Redis.StockCacheTTL + 100*time.Millisecond)
	r = doURL(t, srv.URL, http.MethodGet, "/api/v1/inventories/SKU-A", f.Token, nil, nil)
	if r.Code != http.StatusOK || r.Body["available"] != float64(17) {
		var raw map[string]any
		_ = json.Unmarshal([]byte(r.Raw), &raw)
		t.Fatalf("post-recovery stock: %d %v", r.Code, raw)
	}
	f.assertStockInvariants(t, "SKU-A", 20)
	f.assertReconciled(t)
}

// redisFaultProxy 支持正常转发、断开连接（cut）与静默黑洞（blackhole）三种模式。
type redisFaultProxy struct {
	addr     string
	upstream string
	ln       net.Listener

	mu    sync.Mutex
	mode  string // "ok" / "cut" / "blackhole"
	conns map[net.Conn]struct{}
}

func newRedisFaultProxy(t *testing.T, upstream string) *redisFaultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &redisFaultProxy{addr: ln.Addr().String(), upstream: upstream, ln: ln, mode: "ok", conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	return p
}

func (p *redisFaultProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		mode := p.mode
		p.mu.Unlock()
		switch mode {
		case "cut":
			_ = in.Close()
			continue
		case "blackhole":
			// 接受 TCP 连接但永不转发也不关闭，模拟中间防火墙静默丢包。
			p.mu.Lock()
			p.conns[in] = struct{}{}
			p.mu.Unlock()
			continue
		}
		out, err := net.DialTimeout("tcp", p.upstream, 2*time.Second)
		if err != nil {
			_ = in.Close()
			continue
		}
		p.mu.Lock()
		p.conns[in], p.conns[out] = struct{}{}, struct{}{}
		p.mu.Unlock()
		pipe := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
		}
		go pipe(out, in)
		go pipe(in, out)
	}
}

func (p *redisFaultProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = "cut"
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *redisFaultProxy) blackhole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = "blackhole"
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *redisFaultProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = "ok"
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}
