package cache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

func TestOpenEmptyAddrDisabled(t *testing.T) {
	c := Open(context.Background(), config.RedisConfig{}, slog.New(slog.DiscardHandler))
	defer func() { _ = c.Close() }()
	if c.Available() || c.State() != StateDisabled {
		t.Fatalf("available=%v state=%s, want disabled", c.Available(), c.State())
	}
	if _, err := c.Get(context.Background(), "k"); !errors.Is(err, ErrDegraded) {
		t.Fatalf("Get: got %v, want ErrDegraded", err)
	}
	if err := c.Ping(context.Background()); !errors.Is(err, ErrDegraded) {
		t.Fatalf("Ping: got %v, want ErrDegraded", err)
	}
}

func TestOpenDegradedAtStartupThenRecovers(t *testing.T) {
	// 找一个立即可用后关闭的空闲端口，模拟启动时 Redis 不可达。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfg := config.RedisConfig{
		Addr:             addr,
		DialTimeout:      100 * time.Millisecond,
		ReadTimeout:      100 * time.Millisecond,
		WriteTimeout:     100 * time.Millisecond,
		FailureThreshold: 2,
		Cooldown:         5 * time.Second,
	}
	c := Open(context.Background(), cfg, slog.New(slog.DiscardHandler))
	defer func() { _ = c.Close() }()

	if c.Available() || c.State() != StateOpen || c.Degradations() != 1 {
		t.Fatalf("after failed startup: available=%v state=%s degradations=%d", c.Available(), c.State(), c.Degradations())
	}
	// 冷却期内快速失败，不阻塞
	start := time.Now()
	_, err = c.Get(context.Background(), "k")
	if !errors.Is(err, ErrDegraded) || time.Since(start) > 20*time.Millisecond {
		t.Fatalf("expected fast ErrDegraded, got err=%v in %v", err, time.Since(start))
	}

	// 在原端口启动 stub Redis，模拟 Redis 拉起恢复
	srv := startStubRedisOn(t, addr)
	defer srv.close()

	// Ping 探测成功后应立即关闭熔断器并记录一次恢复
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after recovery: %v", err)
	}
	if !c.Available() || c.State() != StateClosed || c.Recoveries() != 1 {
		t.Fatalf("after recovery: available=%v state=%s recoveries=%d", c.Available(), c.State(), c.Recoveries())
	}
	if err := c.Set(context.Background(), "hello", "world", time.Minute); err != nil {
		t.Fatalf("Set after recovery: %v", err)
	}
	got, err := c.Get(context.Background(), "hello")
	if err != nil || got != "world" {
		t.Fatalf("Get after recovery: got=%q err=%v", got, err)
	}
}

func TestCircuitBreakerTransitionsAndFastFail(t *testing.T) {
	srv := startStubRedis(t)
	defer srv.close()

	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	cfg := config.RedisConfig{
		Addr:             srv.addr,
		DialTimeout:      150 * time.Millisecond,
		ReadTimeout:      80 * time.Millisecond,
		WriteTimeout:     80 * time.Millisecond,
		FailureThreshold: 3,
		Cooldown:         10 * time.Second,
	}
	c := Open(context.Background(), cfg, slog.New(slog.DiscardHandler))
	c.now = getNow
	defer func() { _ = c.Close() }()

	if !c.Available() {
		t.Fatal("expected initially available")
	}

	// 1. 缓存未命中（ErrMiss）不应触发熔断
	for range 5 {
		if _, err := c.Get(context.Background(), "missing"); !errors.Is(err, ErrMiss) {
			t.Fatalf("want ErrMiss, got %v", err)
		}
	}
	if !c.Available() || c.Degradations() != 0 {
		t.Fatalf("ErrMiss tripped breaker: available=%v degradations=%d", c.Available(), c.Degradations())
	}

	// 2. 注入服务端错误，连续达到 FailureThreshold 次后打开熔断器
	srv.setMode(stubModeError)
	for i := range 2 {
		_, err := c.Get(context.Background(), "k")
		if err == nil || errors.Is(err, ErrDegraded) {
			t.Fatalf("attempt %d: want transport/server error, got %v", i, err)
		}
		if !c.Available() {
			t.Fatalf("opened too early on attempt %d", i)
		}
	}
	if _, err := c.Get(context.Background(), "k"); err == nil || errors.Is(err, ErrDegraded) {
		t.Fatalf("attempt 3: want server error triggering open, got %v", err)
	}
	if c.Available() || c.State() != StateOpen || c.Degradations() != 1 {
		t.Fatalf("expected open: available=%v state=%s degradations=%d", c.Available(), c.State(), c.Degradations())
	}

	// 3. 切换为黑洞模式（完全不回包）：冷却期内应毫秒级快速失败，完全不发网络请求
	srv.setMode(stubModeHang)
	beforeCalls := srv.calls.Load()
	start := time.Now()
	for range 5 {
		_, err := c.Get(context.Background(), "k")
		if !errors.Is(err, ErrDegraded) {
			t.Fatalf("during cooldown: want ErrDegraded, got %v", err)
		}
		if FallbackReason(err) != "circuit_open" {
			t.Fatalf("FallbackReason=%q", FallbackReason(err))
		}
	}
	if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
		t.Fatalf("fast-fail took too long: %v", elapsed)
	}
	if srv.calls.Load() != beforeCalls {
		t.Fatalf("circuit open should not touch network: before=%d after=%d", beforeCalls, srv.calls.Load())
	}

	// 4. 冷却期满，半开探测在黑洞模式下超时并保持 open，不重复累加 degradations
	advance(11 * time.Second)
	if _, err := c.Get(context.Background(), "k"); err == nil || errors.Is(err, ErrDegraded) {
		t.Fatalf("half-open probe under hang: want timeout error, got %v", err)
	}
	if c.State() != StateOpen || c.Degradations() != 1 {
		t.Fatalf("after failed half-open: state=%s degradations=%d", c.State(), c.Degradations())
	}

	// 5. 服务端恢复正常，下一次冷却期满后半开探测成功，熔断器关闭
	srv.setMode(stubModeOK)
	advance(11 * time.Second)
	if err := c.Set(context.Background(), "k", "v1", time.Minute); err != nil {
		t.Fatalf("half-open Set after recovery: %v", err)
	}
	if !c.Available() || c.State() != StateClosed || c.Recoveries() != 1 {
		t.Fatalf("after half-open recovery: available=%v state=%s recoveries=%d", c.Available(), c.State(), c.Recoveries())
	}
}

func TestRealRedisFaultProxyDegradeAndRecover(t *testing.T) {
	addr := os.Getenv("RT_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("RT_TEST_REDIS_ADDR not set")
	}
	proxy := newFaultProxy(t, addr)
	cfg := config.RedisConfig{
		Addr:             proxy.addr,
		DialTimeout:      150 * time.Millisecond,
		ReadTimeout:      150 * time.Millisecond,
		WriteTimeout:     150 * time.Millisecond,
		FailureThreshold: 2,
		Cooldown:         200 * time.Millisecond,
	}
	c := Open(context.Background(), cfg, slog.New(slog.DiscardHandler))
	defer func() { _ = c.Close() }()

	if !c.Available() {
		t.Fatal("expected available against real redis")
	}
	key := fmt.Sprintf("rt:test:cache:%d", time.Now().UnixNano())
	if err := c.Set(context.Background(), key, "ok", 5*time.Second); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got, err := c.Get(context.Background(), key); err != nil || got != "ok" {
		t.Fatalf("Get: got=%q err=%v", got, err)
	}

	rlKey := fmt.Sprintf("rt:test:rl:%d", time.Now().UnixNano())
	for i := range 3 {
		sec, err := c.FixedWindowAllow(context.Background(), rlKey, 2, 10*time.Second)
		if err != nil {
			t.Fatalf("FixedWindowAllow %d: %v", i, err)
		}
		if i < 2 && sec != 0 {
			t.Fatalf("attempt %d should pass, got retryAfter=%d", i, sec)
		}
		if i == 2 && sec <= 0 {
			t.Fatalf("attempt 3 should be limited, got retryAfter=%d", sec)
		}
	}

	// 切断代理，连续失败后熔断打开
	proxy.cut()
	for range 2 {
		_, _ = c.Get(context.Background(), key)
	}
	if c.Available() || c.State() != StateOpen {
		t.Fatalf("expected open after cut: available=%v state=%s", c.Available(), c.State())
	}
	if _, err := c.FixedWindowAllow(context.Background(), rlKey, 2, 10*time.Second); !errors.Is(err, ErrDegraded) {
		t.Fatalf("rate limit during open: want ErrDegraded, got %v", err)
	}

	// 恢复代理，Ping 后自动恢复
	proxy.restore()
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after restore: %v", err)
	}
	if !c.Available() || c.Recoveries() < 1 {
		t.Fatalf("expected recovered: available=%v recoveries=%d", c.Available(), c.Recoveries())
	}
}

// ---- 轻量内存 RESP Stub（用于无外部依赖的确定性单元测试） ----

type stubMode int32

const (
	stubModeOK stubMode = iota
	stubModeError
	stubModeHang
)

type stubRedis struct {
	ln    net.Listener
	addr  string
	mode  atomic.Int32
	calls atomic.Int64

	mu     sync.Mutex
	store  map[string]string
	conns  map[net.Conn]struct{}
	closed bool
}

func startStubRedis(t *testing.T) *stubRedis {
	t.Helper()
	return startStubRedisOn(t, "127.0.0.1:0")
}

func startStubRedisOn(t *testing.T, listenAddr string) *stubRedis {
	t.Helper()
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	s := &stubRedis{
		ln:    ln,
		addr:  ln.Addr().String(),
		store: make(map[string]string),
		conns: make(map[net.Conn]struct{}),
	}
	go s.serve()
	return s
}

func (s *stubRedis) setMode(m stubMode) { s.mode.Store(int32(m)) }

func (s *stubRedis) close() {
	s.mu.Lock()
	s.closed = true
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.ln.Close()
}

func (s *stubRedis) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go s.handle(conn)
	}
}

func (s *stubRedis) handle(conn net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()
	rd := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(rd)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		// 连接握手命令始终放行，故障模式作用于业务与 PING 命令。
		if cmd == "HELLO" {
			_, _ = conn.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
			continue
		}
		if cmd == "CLIENT" {
			_, _ = conn.Write([]byte("+OK\r\n"))
			continue
		}
		s.calls.Add(1)
		switch stubMode(s.mode.Load()) {
		case stubModeHang:
			// 保持连接静默直到客户端读超时断开。
			time.Sleep(500 * time.Millisecond)
			return
		case stubModeError:
			_, _ = conn.Write([]byte("-ERR injected failure\r\n"))
			continue
		}
		switch cmd {
		case "PING":
			_, _ = conn.Write([]byte("+PONG\r\n"))
		case "GET":
			if len(args) < 2 {
				_, _ = conn.Write([]byte("-ERR wrong args\r\n"))
				continue
			}
			s.mu.Lock()
			v, ok := s.store[args[1]]
			s.mu.Unlock()
			if !ok {
				_, _ = conn.Write([]byte("$-1\r\n"))
			} else {
				_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
			}
		case "SET":
			if len(args) < 3 {
				_, _ = conn.Write([]byte("-ERR wrong args\r\n"))
				continue
			}
			s.mu.Lock()
			s.store[args[1]] = args[2]
			s.mu.Unlock()
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "DEL":
			var n int
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.store[k]; ok {
					delete(s.store, k)
					n++
				}
			}
			s.mu.Unlock()
			_, _ = fmt.Fprintf(conn, ":%d\r\n", n)
		default:
			_, _ = conn.Write([]byte("-ERR unsupported command\r\n"))
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for range n {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("unexpected resp header %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

// faultProxy 是可切断的 TCP 代理，用于真实 Redis 断线重连测试。
type faultProxy struct {
	addr     string
	upstream string
	ln       net.Listener

	mu      sync.Mutex
	blocked bool
	conns   map[net.Conn]struct{}
}

func newFaultProxy(t *testing.T, upstream string) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &faultProxy{addr: ln.Addr().String(), upstream: upstream, ln: ln, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	return p
}

func (p *faultProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		blocked := p.blocked
		p.mu.Unlock()
		if blocked {
			_ = in.Close()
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

func (p *faultProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = true
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *faultProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = false
}
