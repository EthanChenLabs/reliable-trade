package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
)

// dbProxyServer 启动一个经可切断 TCP 代理访问 MySQL 的应用实例，返回代理与实例地址。
func dbProxyServer(t *testing.T) (*blackholeProxy, string) {
	t.Helper()
	dc, err := gomysql.ParseDSN(env.cfg.MySQL.DSN)
	must(t, err)
	p := newBlackholeProxy(t, dc.Addr)
	dc.Addr = p.addr()

	cfg := env.cfg
	cfg.MySQL.DSN = dc.FormatDSN()
	cfg.MySQL.MaxOpenConns, cfg.MySQL.MaxIdleConns = 4, 4
	log := slog.New(slog.DiscardHandler)
	db, err := database.Open(context.Background(), cfg.MySQL, log)
	must(t, err)
	t.Cleanup(func() { _ = database.Close(db) })

	engine, _ := newEngine(&app.Deps{Config: cfg, Log: log, DB: db, Auth: env.auth})
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return p, srv.URL
}

func (f *fixture) createOrderAt(t *testing.T, base, key string, lines ...line) resp {
	t.Helper()
	return doURL(t, base, http.MethodPost, "/api/v1/orders", f.Token, map[string]any{"items": lines},
		map[string]string{"Idempotency-Key": key})
}

func assertDBUnavailable(t *testing.T, r resp) {
	t.Helper()
	if r.Code != http.StatusServiceUnavailable || r.Body["code"] != "DB_UNAVAILABLE" || r.Header.Get("Retry-After") == "" {
		t.Fatalf("want 503 DB_UNAVAILABLE with Retry-After, got %d %q %s", r.Code, r.Header.Get("Retry-After"), r.Raw)
	}
}

// assertSingleOrder 检查该幂等键只产生一笔订单，且库存只预占一次。
func assertSingleOrder(t *testing.T, f *fixture, key string, stock, qty int) {
	t.Helper()
	var n int64
	must(t, env.db.Raw(`SELECT COUNT(*) FROM orders WHERE tenant_id = ? AND idempotency_key = ?`, f.TenantID, key).Scan(&n).Error)
	if n != 1 {
		t.Errorf("orders with key = %d, want 1", n)
	}
	var avail, reserved int
	must(t, env.db.Raw(`SELECT available, reserved FROM inventories WHERE tenant_id = ?`, f.TenantID).Row().Scan(&avail, &reserved))
	if avail != stock-qty || reserved != qty {
		t.Errorf("inventory available=%d reserved=%d, want %d/%d", avail, reserved, stock-qty, qty)
	}
}

// 数据库不可达时下单返回 503 DB_UNAVAILABLE（而非 500），恢复后用同一个幂等键重试成功且只下一单。
func TestOrderCreateDBDown(t *testing.T) {
	f := newTenant(t, 10)
	p, base := dbProxyServer(t)
	key := "k-" + randHex(8)

	p.cut()
	assertDBUnavailable(t, f.createOrderAt(t, base, key, line{f.SKUs[0], 2}))

	p.restore()
	if r := f.createOrderAt(t, base, key, line{f.SKUs[0], 2}); r.Code != http.StatusCreated {
		t.Fatalf("retry after restore: %d %s", r.Code, r.Raw)
	}
	if r := f.createOrderAt(t, base, key, line{f.SKUs[0], 2}); r.Code != http.StatusOK || r.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s", r.Code, r.Raw)
	}
	assertSingleOrder(t, f, key, 10, 2)
}

// 事务进行中连接断开：订单行已插入、等待库存行锁时切断代理。请求返回 503 DB_UNAVAILABLE，
// 服务端回滚该事务（不留下订单、不占用幂等键），恢复后同一个幂等键重试成功且只下一单。
func TestOrderCreateConnLostMidTransaction(t *testing.T) {
	f := newTenant(t, 10)
	p, base := dbProxyServer(t)
	key := "k-" + randHex(8)

	// 健康连接持有库存行锁，让被测请求停在事务中途。
	blocker := env.db.Begin()
	must(t, blocker.Error)
	defer blocker.Rollback()
	var avail int
	must(t, blocker.Raw(`SELECT available FROM inventories WHERE tenant_id = ? FOR UPDATE`, f.TenantID).Row().Scan(&avail))

	done := make(chan resp, 1)
	go func() { done <- f.createOrderAt(t, base, key, line{f.SKUs[0], 2}) }()

	// 用 READ UNCOMMITTED 观察到未提交的订单行，说明被测请求已在事务中。
	waitUncommittedOrder(t, f.TenantID, key)
	p.cut()

	select {
	case r := <-done:
		assertDBUnavailable(t, r)
	case <-time.After(10 * time.Second):
		t.Fatal("request did not fail after connection loss")
	}
	must(t, blocker.Rollback().Error)

	p.restore()
	if r := f.createOrderAt(t, base, key, line{f.SKUs[0], 2}); r.Code != http.StatusCreated {
		t.Fatalf("retry after restore: %d %s", r.Code, r.Raw)
	}
	assertSingleOrder(t, f, key, 10, 2)
}

func waitUncommittedOrder(t *testing.T, tenantID uint64, key string) {
	t.Helper()
	err := env.db.Connection(func(conn *gorm.DB) error {
		if err := conn.Exec("SET SESSION TRANSACTION ISOLATION LEVEL READ UNCOMMITTED").Error; err != nil {
			return err
		}
		defer conn.Exec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var n int64
			if err := conn.Raw(`SELECT COUNT(*) FROM orders WHERE tenant_id = ? AND idempotency_key = ?`, tenantID, key).Scan(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("order transaction never started")
		return nil
	})
	must(t, err)
}
