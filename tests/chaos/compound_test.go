package chaos

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/EthanChenLabs/reliable-trade/internal/platform/health"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/migrator"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
	"github.com/EthanChenLabs/reliable-trade/internal/user"
	"github.com/EthanChenLabs/reliable-trade/migrations"
)

type chaosEnv struct {
	mysqlDSN  string
	redisAddr string
	amqpURL   string
}

func requireChaosEnv(t *testing.T) chaosEnv {
	t.Helper()
	e := chaosEnv{
		mysqlDSN:  os.Getenv("RT_TEST_MYSQL_DSN"),
		redisAddr: os.Getenv("RT_TEST_REDIS_ADDR"),
		amqpURL:   os.Getenv("RT_TEST_RABBITMQ_URL"),
	}
	if e.mysqlDSN == "" || e.redisAddr == "" || e.amqpURL == "" {
		t.Skip("RT_TEST_MYSQL_DSN, RT_TEST_REDIS_ADDR and RT_TEST_RABBITMQ_URL are required for chaos tests")
	}
	return e
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func rewriteMySQLHost(t *testing.T, dsn, newHost string) (proxiedDSN, upstreamHost string) {
	t.Helper()
	i := strings.Index(dsn, "@tcp(")
	if i < 0 {
		t.Fatalf("unsupported mysql dsn format: %s", dsn)
	}
	rest := dsn[i+5:]
	j := strings.Index(rest, ")")
	if j < 0 {
		t.Fatalf("unsupported mysql dsn format: %s", dsn)
	}
	upstreamHost = rest[:j]
	proxiedDSN = dsn[:i+5] + newHost + rest[j:]
	return proxiedDSN, upstreamHost
}

func rewriteAMQPHost(t *testing.T, rawURL, newHost string) (proxiedURL, upstreamHost string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	upstreamHost = u.Host
	if u.Port() == "" {
		upstreamHost = net.JoinHostPort(u.Hostname(), "5672")
	}
	u.Host = newHost
	return u.String(), upstreamHost
}

func buildAppServer(deps *app.Deps, checker *health.Checker, version string) http.Handler {
	engine := httpserver.NewEngine("test", deps.Log)
	engine.Use(checker.CloseWhenUnready())
	checker.Register(engine, version)
	api := engine.Group("/api/v1")
	inv := inventory.New(deps)
	ord := order.New(deps, inv.Service())
	pay := payment.New(deps, ord.Service())
	ord.Service().SetPaymentCloser(pay.Service())
	users := user.New(deps)
	users.RegisterRoutes(engine.Group("/v1"))
	for _, m := range []app.Module{users, inv, ord, pay} {
		m.RegisterRoutes(api)
	}
	return engine
}

func ensureMigrated(t *testing.T, dsn string) {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	mg, err := migrator.New(migrations.FS, dsn, log)
	if err != nil {
		t.Fatalf("migrator.New: %v", err)
	}
	if err := migrator.Up(mg); err != nil {
		t.Fatalf("migrator.Up: %v", err)
	}
	_, _ = mg.Close()
}

type tenantFixture struct {
	TenantID uint64
	UserID   uint64
	Token    string
}

func seedTenant(t *testing.T, db *gorm.DB, verifier *auth.Verifier, initialStock int) tenantFixture {
	t.Helper()
	code := "chaos-" + randHex(5)
	if err := db.Exec(`INSERT INTO tenants (code, name) VALUES (?, ?)`, code, t.Name()).Error; err != nil {
		t.Fatal(err)
	}
	var tid, uid uint64
	if err := db.Raw(`SELECT id FROM tenants WHERE code = ?`, code).Scan(&tid).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users (tenant_id, email, password_hash) VALUES (?, 'chaos@example.test', '!')`, tid).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`SELECT id FROM users WHERE tenant_id = ?`, tid).Scan(&uid).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO products (tenant_id, sku, name, price_amount) VALUES (?, 'SKU-CHAOS', 'Chaos Item', 1000)`, tid).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO inventories (tenant_id, product_id, available)
		SELECT tenant_id, id, ? FROM products WHERE tenant_id = ? AND sku = 'SKU-CHAOS'`, initialStock, tid).Error; err != nil {
		t.Fatal(err)
	}
	tok, err := verifier.Sign(auth.Claims{Subject: fmt.Sprint(uid), TenantID: tid, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return tenantFixture{TenantID: tid, UserID: uid, Token: tok}
}

// TestCompoundRedisAndMQOutageUnderLoad 演练持续交易下的三重复合故障与全自动恢复：
//  1. 正常基线：MySQL / Redis / RabbitMQ 全正常；
//  2. 复合故障：同时将 Redis 切为静默黑洞 + RabbitMQ 强制断连，持续发起库存读、下单、支付与回调，
//     验证 Redis 熔断降级直连 MySQL、Outbox 事件安全落库不丢失、交易继续 100% 推进；
//  3. 三重叠加故障：在上述基础上短暂切断 MySQL（800ms）后恢复，验证期间返回 503 DB_UNAVAILABLE（非 500），
//     客户端按同幂等键重试后无丢单、无重复扣减；
//  4. 全面恢复（不重启进程）：恢复 Redis 与 RabbitMQ，验证 /readyz 自动回到 200 ok、Outbox 全量补发消费、
//     order_notifications 与已支付订单严格 1:1 匹配、库存守恒且对账 ERROR 0 / WARN 0。
func TestCompoundRedisAndMQOutageUnderLoad(t *testing.T) {
	ce := requireChaosEnv(t)
	ensureMigrated(t, ce.mysqlDSN)

	_, mysqlUpstream := rewriteMySQLHost(t, ce.mysqlDSN, "127.0.0.1:0")
	mysqlProxy, err := NewProxy(mysqlUpstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mysqlProxy.Close() })
	proxiedDSN, _ := rewriteMySQLHost(t, ce.mysqlDSN, mysqlProxy.Addr())

	redisProxy, err := NewProxy(ce.redisAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisProxy.Close() })

	_, amqpUpstream := rewriteAMQPHost(t, ce.amqpURL, "127.0.0.1:0")
	mqProxy, err := NewProxy(amqpUpstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mqProxy.Close() })
	proxiedAMQP, _ := rewriteAMQPHost(t, ce.amqpURL, mqProxy.Addr())

	log := slog.New(slog.DiscardHandler)
	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.MySQL.DSN = proxiedDSN
	cfg.MySQL.MaxOpenConns = 30
	cfg.MySQL.MaxIdleConns = 15
	cfg.Redis.Addr = redisProxy.Addr()
	cfg.Redis.DialTimeout = 120 * time.Millisecond
	cfg.Redis.ReadTimeout = 120 * time.Millisecond
	cfg.Redis.WriteTimeout = 120 * time.Millisecond
	cfg.Redis.FailureThreshold = 2
	cfg.Redis.Cooldown = 2 * time.Second
	cfg.Redis.StockCacheTTL = 5 * time.Second
	cfg.RabbitMQ.URL = proxiedAMQP
	cfg.RabbitMQ.ReconnectMin = 80 * time.Millisecond
	cfg.RabbitMQ.ReconnectMax = 300 * time.Millisecond
	cfg.Outbox.PollInterval = 100 * time.Millisecond
	cfg.Outbox.BatchSize = 50
	cfg.Outbox.PublishTimeout = 2 * time.Second

	// 直连管理库用于夹具初始化与最终对账
	adminCfg := cfg.MySQL
	adminCfg.DSN = ce.mysqlDSN
	adminDB, err := database.Open(context.Background(), adminCfg, log)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close(adminDB) })

	deps, closeDeps, err := app.Open(context.Background(), cfg, log)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	t.Cleanup(func() { _ = closeDeps() })

	checker := health.New(time.Second)
	deps.RegisterHealthChecks(checker)
	srv := httptest.NewServer(buildAppServer(deps, checker, "v0.5-chaos"))
	t.Cleanup(srv.Close)

	// 准备独立的 Outbox 消费者队列并启动 Relay + order.notifier 消费者
	prefix := fmt.Sprintf("rt.chaos.%s.", randHex(4))
	consumerName := "order.notifier." + randHex(3)
	spec := outbox.ConsumerSpec{
		Name:           consumerName,
		RoutingKeys:    []string{outbox.EventOrderPaid},
		MinVersion:     1,
		MaxVersion:     1,
		MaxRetries:     2,
		RetryBaseDelay: 50 * time.Millisecond,
		Prefetch:       10,
		QueuePrefix:    prefix,
	}
	if err := outbox.EnsureTopology(context.Background(), deps.MQ, spec); err != nil {
		t.Fatalf("EnsureTopology: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ch, err := deps.MQ.Channel(ctx)
		if err != nil {
			return
		}
		defer func() { _ = ch.Close() }()
		m, r, d := outbox.QueueNames(prefix, consumerName)
		_, _ = ch.QueueDelete(m, false, false, false)
		_, _ = ch.QueueDelete(r, false, false, false)
		_, _ = ch.QueueDelete(d, false, false, false)
	})

	// 先排空共享测试库里遗留的 PENDING Outbox，确保观察干净
	relay := outbox.NewRelay(deps.DB, deps.MQ, cfg.Outbox, "v0.5-chaos", log)
	for {
		pub, _, err := relay.RunOnce(context.Background())
		if err != nil || pub == 0 {
			break
		}
	}

	const initialStock = 500
	fix := seedTenant(t, adminDB, deps.Auth, initialStock)

	workerCtx, stopWorkers := context.WithCancel(context.Background())
	var workerWG sync.WaitGroup
	workerWG.Add(2)
	go func() {
		defer workerWG.Done()
		relay.Run(workerCtx, workerCtx)
	}()
	go func() {
		defer workerWG.Done()
		outbox.NewConsumer(deps.DB, deps.MQ, spec, log).RunTx(workerCtx, workerCtx, func(ctx context.Context, tx *gorm.DB, env outbox.Envelope) error {
			p, err := outbox.DecodePayload[outbox.OrderPaidPayload](env)
			if err != nil {
				return err
			}
			return tx.WithContext(ctx).Create(&outbox.OrderNotification{
				TenantID: env.TenantID, EventID: env.EventID, OrderNo: p.OrderNo, PaymentNo: p.PaymentNo,
				Amount: p.Amount, Currency: p.Currency, SchemaVersion: env.SchemaVersion, CreatedAt: time.Now().UTC(),
			}).Error
		})
	}()

	httpClient := &http.Client{Timeout: 3 * time.Second}
	var (
		tradesOK     atomic.Int64
		stockReadsOK atomic.Int64
		saw503       atomic.Int64
		saw500       atomic.Int64
		tradeSeq     atomic.Int64
		loadErrMu    sync.Mutex
		loadErrs     []string
	)
	recordErr := func(msg string) {
		loadErrMu.Lock()
		loadErrs = append(loadErrs, msg)
		loadErrMu.Unlock()
	}

	runOneTrade := func(ctx context.Context) {
		seq := tradeSeq.Add(1)
		key := fmt.Sprintf("chaos-%s-%05d", randHex(3), seq)

		// 1. 读一次库存（验证 Redis 缓存与黑洞降级）
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/inventories/SKU-CHAOS", nil)
		req.Header.Set("Authorization", "Bearer "+fix.Token)
		if resp, err := httpClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				stockReadsOK.Add(1)
			} else if resp.StatusCode == http.StatusServiceUnavailable {
				saw503.Add(1)
			} else if resp.StatusCode >= 500 {
				saw500.Add(1)
			}
		}

		// 2. 下单 → 支付 → 回调，对 503 / 网络错误沿用同一幂等键重试
		doWithRetry := func(method, path, token string, body []byte, hdrs map[string]string) (int, map[string]any, error) {
			for attempt := range 12 {
				r, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(body))
				if body != nil {
					r.Header.Set("Content-Type", "application/json")
				}
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				for k, v := range hdrs {
					r.Header.Set(k, v)
				}
				resp, err := httpClient.Do(r)
				if err != nil {
					time.Sleep(150 * time.Millisecond)
					continue
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusServiceUnavailable {
					saw503.Add(1)
					time.Sleep(time.Duration(100+attempt*50) * time.Millisecond)
					continue
				}
				if resp.StatusCode >= 500 {
					saw500.Add(1)
					return resp.StatusCode, nil, fmt.Errorf("%s %s -> %d %s", method, path, resp.StatusCode, string(raw))
				}
				var m map[string]any
				_ = json.Unmarshal(raw, &m)
				return resp.StatusCode, m, nil
			}
			return 0, nil, fmt.Errorf("%s %s retries exhausted", method, path)
		}

		code, ord, err := doWithRetry(http.MethodPost, "/api/v1/orders", fix.Token,
			[]byte(`{"items":[{"sku":"SKU-CHAOS","quantity":1}]}`),
			map[string]string{"Idempotency-Key": key})
		if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
			recordErr(fmt.Sprintf("order %s: code=%d err=%v", key, code, err))
			return
		}
		orderNo := ord["order_no"].(string)
		total := int64(ord["total_amount"].(float64))

		code, pay, err := doWithRetry(http.MethodPost, "/api/v1/orders/"+orderNo+"/payments", fix.Token, nil, nil)
		if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
			recordErr(fmt.Sprintf("payment %s: code=%d err=%v", orderNo, code, err))
			return
		}
		payNo := pay["payment_no"].(string)
		cbBody, sig := mockchannel.Encode(cfg.Payment.MockSecret, mockchannel.PaymentNotification{
			PaymentNo: payNo, ChannelTxnID: key, Result: mockchannel.ResultSuccess, Amount: total, Currency: "CNY",
		})
		code, cb, err := doWithRetry(http.MethodPost, "/api/v1/payments/callbacks/mock", "", cbBody,
			map[string]string{mockchannel.SignatureHeader: sig})
		if err != nil || code != http.StatusOK || (cb["result"] != "APPLIED" && cb["result"] != "DUPLICATE") {
			recordErr(fmt.Sprintf("callback %s: code=%d cb=%v err=%v", payNo, code, cb, err))
			return
		}
		tradesOK.Add(1)
	}

	loadCtx, stopLoad := context.WithCancel(context.Background())
	var loadWG sync.WaitGroup
	for range 4 {
		loadWG.Add(1)
		go func() {
			defer loadWG.Done()
			for loadCtx.Err() == nil {
				runOneTrade(context.Background())
				time.Sleep(40 * time.Millisecond)
			}
		}()
	}

	checkReadyz := func() (int, map[string]any) {
		resp, err := httpClient.Get(srv.URL + "/readyz")
		if err != nil {
			t.Fatalf("GET /readyz: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	// Phase 1: 正常基线 1.2s
	time.Sleep(1200 * time.Millisecond)
	p1Trades := tradesOK.Load()
	code, rz := checkReadyz()
	if code != http.StatusOK || rz["status"] != "ok" {
		t.Fatalf("phase1 readyz: %d %v", code, rz)
	}

	// Phase 2: 复合故障 —— Redis 黑洞 + RabbitMQ 断连 同时持续 1.8s
	redisProxy.Blackhole()
	mqProxy.Cut()
	time.Sleep(1800 * time.Millisecond)
	p2Trades := tradesOK.Load() - p1Trades
	if p2Trades < 5 {
		t.Fatalf("expected trading to continue during Redis+MQ compound outage, got only %d trades", p2Trades)
	}
	if deps.Redis.Available() {
		t.Fatal("expected Redis circuit open during blackhole")
	}
	var pendingDuringOutage int64
	adminDB.Raw(`SELECT COUNT(*) FROM outbox_events WHERE tenant_id = ? AND status = 'PENDING'`, fix.TenantID).Scan(&pendingDuringOutage)
	if pendingDuringOutage == 0 {
		t.Fatal("expected pending outbox events accumulating while RabbitMQ is down")
	}

	// Phase 3: 三重叠加 —— 再短暂切断 MySQL 800ms 后恢复
	mysqlProxy.Cut()
	time.Sleep(800 * time.Millisecond)
	code3, _ := checkReadyz()
	if code3 != http.StatusServiceUnavailable {
		t.Fatalf("expected /readyz 503 during MySQL cut, got %d", code3)
	}
	mysqlProxy.Restore()
	time.Sleep(1000 * time.Millisecond)

	// Phase 4: 全面恢复（不重启进程）
	redisProxy.Restore()
	mqProxy.Restore()
	time.Sleep(800 * time.Millisecond)
	stopLoad()
	loadWG.Wait()

	// 等待 /readyz 回到 200 ok、全部 Outbox 补发并消费完成
	waitUntil(t, 12*time.Second, "readyz recovers to 200 ok", func() bool {
		c, b := checkReadyz()
		return c == http.StatusOK && b["status"] == "ok"
	})
	// 将因断网退避延后的 PENDING 事件立即重置到期，加速回归测试等待
	_ = adminDB.Exec(`UPDATE outbox_events SET next_attempt_at = ? WHERE tenant_id = ? AND status = 'PENDING'`,
		time.Now().UTC().Add(-time.Second), fix.TenantID).Error

	totalTrades := tradesOK.Load()
	waitUntil(t, 12*time.Second, "all outbox events published and consumed 1:1", func() bool {
		var pending, notified int64
		adminDB.Raw(`SELECT COUNT(*) FROM outbox_events WHERE tenant_id = ? AND status = 'PENDING'`, fix.TenantID).Scan(&pending)
		adminDB.Raw(`SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ?`, fix.TenantID).Scan(&notified)
		return pending == 0 && notified == totalTrades
	})
	stopWorkers()
	workerWG.Wait()

	if saw500.Load() != 0 {
		t.Fatalf("unexpected 500 errors during chaos: %d", saw500.Load())
	}
	if saw503.Load() == 0 {
		t.Fatal("expected at least one 503 DB_UNAVAILABLE during MySQL cut")
	}
	if len(loadErrs) != 0 {
		t.Fatalf("trade errors during chaos (%d): first=%s", len(loadErrs), loadErrs[0])
	}

	var paidOrders int64
	adminDB.Raw(`SELECT COUNT(*) FROM orders WHERE tenant_id = ? AND status = 'PAID'`, fix.TenantID).Scan(&paidOrders)
	if paidOrders != totalTrades {
		t.Fatalf("paid orders in DB=%d != client confirmed=%d", paidOrders, totalTrades)
	}
	var avail, reserved int
	adminDB.Raw(`SELECT i.available, i.reserved FROM inventories i JOIN products p ON p.id=i.product_id WHERE p.tenant_id = ? AND p.sku = 'SKU-CHAOS'`, fix.TenantID).Row().Scan(&avail, &reserved)
	if reserved != 0 || avail != initialStock-int(paidOrders) {
		t.Fatalf("stock mismatch: avail=%d reserved=%d want avail=%d", avail, reserved, initialStock-int(paidOrders))
	}

	now := time.Now().UTC()
	rep, err := reconcile.Run(context.Background(), adminDB, reconcile.Options{
		TenantID: fix.TenantID, From: now.Add(-time.Hour), To: now.Add(time.Hour), DryRun: true,
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(rep.Issues) != 0 {
		t.Fatalf("reconcile found %d issues: %+v", len(rep.Issues), rep.Issues)
	}
	t.Logf("CHAOS_COMPOUND_SUMMARY: total_trades=%d phase1=%d phase2_redis_mq_down=%d stock_reads_ok=%d saw503=%d pending_peak=%d reconcile_issues=0",
		totalTrades, p1Trades, p2Trades, stockReadsOK.Load(), saw503.Load(), pendingDuringOutage)
}

// TestMultiReplicaFailoverUnderLoad 演练双副本高可用摘流与实例强杀切换：
// 持续交易流量轮询两个独立 server 实例（srvA / srvB），中途令 srvA 摘流并关闭，
// 验证 srvB 无缝承接 100% 流量，在途重试零重复、零丢失、对账零差异。
func TestMultiReplicaFailoverUnderLoad(t *testing.T) {
	ce := requireChaosEnv(t)
	ensureMigrated(t, ce.mysqlDSN)

	log := slog.New(slog.DiscardHandler)
	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.MySQL.DSN = ce.mysqlDSN
	cfg.Redis.Addr = ce.redisAddr
	cfg.RabbitMQ.URL = ce.amqpURL

	depsA, closeA, err := app.Open(context.Background(), cfg, log)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	t.Cleanup(func() { _ = closeA() })
	depsB, closeB, err := app.Open(context.Background(), cfg, log)
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	t.Cleanup(func() { _ = closeB() })

	checkA, checkB := health.New(time.Second), health.New(time.Second)
	depsA.RegisterHealthChecks(checkA)
	depsB.RegisterHealthChecks(checkB)
	srvA := httptest.NewServer(buildAppServer(depsA, checkA, "v0.5-replica-a"))
	srvB := httptest.NewServer(buildAppServer(depsB, checkB, "v0.5-replica-b"))
	t.Cleanup(srvA.Close)
	t.Cleanup(srvB.Close)

	const initialStock = 200
	fix := seedTenant(t, depsB.DB, depsB.Auth, initialStock)

	var aDown atomic.Bool
	var seq atomic.Int64
	var okA, okB, failovers atomic.Int64
	pickTargets := func() []string {
		if aDown.Load() {
			return []string{srvB.URL}
		}
		if seq.Add(1)%2 == 0 {
			return []string{srvA.URL, srvB.URL}
		}
		return []string{srvB.URL, srvA.URL}
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	var tradesOK atomic.Int64
	var errMu sync.Mutex
	var errs []string
	loadCtx, stopLoad := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for loadCtx.Err() == nil {
				key := fmt.Sprintf("ha-%s-%05d", randHex(3), seq.Add(1))
				call := func(method, path, tok string, body []byte, hdrs map[string]string) (int, map[string]any, error) {
					for attempt := range 6 {
						targets := pickTargets()
						base := targets[attempt%len(targets)]
						req, _ := http.NewRequest(method, base+path, bytes.NewReader(body))
						if body != nil {
							req.Header.Set("Content-Type", "application/json")
						}
						if tok != "" {
							req.Header.Set("Authorization", "Bearer "+tok)
						}
						for k, v := range hdrs {
							req.Header.Set(k, v)
						}
						resp, err := httpClient.Do(req)
						if err != nil {
							failovers.Add(1)
							time.Sleep(50 * time.Millisecond)
							continue
						}
						raw, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode >= 500 {
							failovers.Add(1)
							time.Sleep(50 * time.Millisecond)
							continue
						}
						if base == srvA.URL {
							okA.Add(1)
						} else {
							okB.Add(1)
						}
						var m map[string]any
						_ = json.Unmarshal(raw, &m)
						return resp.StatusCode, m, nil
					}
					return 0, nil, fmt.Errorf("%s %s failed after failover retries", method, path)
				}
				code, ord, err := call(http.MethodPost, "/api/v1/orders", fix.Token,
					[]byte(`{"items":[{"sku":"SKU-CHAOS","quantity":1}]}`), map[string]string{"Idempotency-Key": key})
				if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("order: %d %v", code, err))
					errMu.Unlock()
					continue
				}
				orderNo := ord["order_no"].(string)
				total := int64(ord["total_amount"].(float64))
				code, pay, err := call(http.MethodPost, "/api/v1/orders/"+orderNo+"/payments", fix.Token, nil, nil)
				if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("pay: %d %v", code, err))
					errMu.Unlock()
					continue
				}
				cbBody, sig := mockchannel.Encode(cfg.Payment.MockSecret, mockchannel.PaymentNotification{
					PaymentNo: pay["payment_no"].(string), ChannelTxnID: key, Result: mockchannel.ResultSuccess, Amount: total, Currency: "CNY",
				})
				code, cb, err := call(http.MethodPost, "/api/v1/payments/callbacks/mock", "", cbBody,
					map[string]string{mockchannel.SignatureHeader: sig})
				if err != nil || code != http.StatusOK || (cb["result"] != "APPLIED" && cb["result"] != "DUPLICATE") {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("cb: %d %v %v", code, cb, err))
					errMu.Unlock()
					continue
				}
				tradesOK.Add(1)
				time.Sleep(30 * time.Millisecond)
			}
		}()
	}

	// 双副本并行运行 1s，随后令 srvA 进入摘流并关闭，由 srvB 单独扛 1.5s
	time.Sleep(1000 * time.Millisecond)
	checkA.SetDraining()
	resp, err := httpClient.Get(srvA.URL + "/readyz")
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining srvA /readyz: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()
	aDown.Store(true)
	srvA.Close()

	time.Sleep(1500 * time.Millisecond)
	stopLoad()
	wg.Wait()

	if len(errs) != 0 {
		t.Fatalf("failover errors (%d): first=%s", len(errs), errs[0])
	}
	if okA.Load() == 0 || okB.Load() == 0 {
		t.Fatalf("expected traffic on both replicas before failover: okA=%d okB=%d", okA.Load(), okB.Load())
	}

	now := time.Now().UTC()
	rep, err := reconcile.Run(context.Background(), depsB.DB, reconcile.Options{
		TenantID: fix.TenantID, From: now.Add(-time.Hour), To: now.Add(time.Hour), DryRun: true,
	})
	if err != nil || len(rep.Issues) != 0 {
		t.Fatalf("reconcile after failover: err=%v issues=%+v", err, rep.Issues)
	}
	t.Logf("CHAOS_FAILOVER_SUMMARY: total_trades=%d okA_reqs=%d okB_reqs=%d failovers=%d reconcile_issues=0",
		tradesOK.Load(), okA.Load(), okB.Load(), failovers.Load())
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}
