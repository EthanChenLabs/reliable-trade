package integration

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
)

// 默认配置下，每个连接都带上会话级超时。
func TestSessionTimeoutsApplied(t *testing.T) {
	var wait, lock int
	must(t, env.db.Raw("SELECT @@session.wait_timeout, @@session.innodb_lock_wait_timeout").Row().Scan(&wait, &lock))
	if want := int(env.cfg.MySQL.SessionWaitTimeout / time.Second); wait != want {
		t.Errorf("wait_timeout = %d, want %d", wait, want)
	}
	if want := int(env.cfg.MySQL.LockWaitTimeout / time.Second); lock != want {
		t.Errorf("innodb_lock_wait_timeout = %d, want %d", lock, want)
	}
}

// 模拟应用与 MySQL 之间网络中断：事务持有行锁后，代理不再转发任何数据，也不关闭连接，
// MySQL 收不到断开信号。会话级 wait_timeout 到期后服务端应主动断开并回滚，其他连接能拿到锁。
func TestAbandonedTransactionReleasesLocks(t *testing.T) {
	must(t, env.db.Exec("CREATE TABLE IF NOT EXISTS it_hot_row (id INT PRIMARY KEY, v INT NOT NULL)").Error)
	must(t, env.db.Exec("INSERT IGNORE INTO it_hot_row VALUES (1, 0)").Error)

	dc, err := gomysql.ParseDSN(env.cfg.MySQL.DSN)
	must(t, err)
	p := newBlackholeProxy(t, dc.Addr)
	dc.Addr = p.addr()

	cfg := env.cfg.MySQL
	cfg.DSN = dc.FormatDSN()
	cfg.SessionWaitTimeout = 2 * time.Second
	cfg.ConnMaxIdleTime = time.Second
	victim, err := database.Open(context.Background(), cfg, slog.New(slog.DiscardHandler))
	must(t, err)
	t.Cleanup(func() { _ = database.Close(victim) })

	tx := victim.Begin()
	must(t, tx.Error)
	must(t, tx.Exec("UPDATE it_hot_row SET v = v + 1 WHERE id = 1").Error)
	p.blackhole()
	start := time.Now()

	// 健康连接等锁：innodb_lock_wait_timeout 为 5s，遗留事务应在约 2s 后被服务端回滚。
	var v int
	err = env.db.Raw("SELECT v FROM it_hot_row WHERE id = 1 FOR UPDATE").Row().Scan(&v)
	if err != nil {
		t.Fatalf("row still locked after %s: %v", time.Since(start).Round(time.Millisecond), err)
	}
	if waited := time.Since(start); waited > 4*time.Second {
		t.Errorf("lock released after %s, want about %s", waited, cfg.SessionWaitTimeout)
	}
}

// blackholeProxy 转发 TCP；blackhole() 后停止转发但保持连接打开，模拟网络静默中断；
// cut() 关闭现有连接并拒绝新连接，模拟数据库宕机或网络断开，restore() 恢复转发。
type blackholeProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	dead  bool
	down  bool
	conns []net.Conn
}

func newBlackholeProxy(t *testing.T, target string) *blackholeProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	p := &blackholeProxy{ln: ln}
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			down := p.down
			p.mu.Unlock()
			if down {
				_ = c.Close()
				continue
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, s)
			p.mu.Unlock()
			go p.pipe(s, c)
			go p.pipe(c, s)
		}
	}()
	return p
}

func (p *blackholeProxy) addr() string { return p.ln.Addr().String() }

func (p *blackholeProxy) blackhole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dead = true
}

func (p *blackholeProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = true
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

func (p *blackholeProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down, p.dead = false, false
}

func (p *blackholeProxy) pipe(dst io.Writer, src io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		p.mu.Lock()
		dead := p.dead
		p.mu.Unlock()
		if dead {
			// 静默丢弃，且不关闭任何一端（不发送 FIN/RST）。
			if err != nil {
				return
			}
			continue
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
