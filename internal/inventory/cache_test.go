package inventory

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

// TestStockCacheHitAndTenantIsolation 验证命中缓存时不访问 DB，且按 tenant_id 隔离缓存键。
func TestStockCacheHitAndTenantIsolation(t *testing.T) {
	srv := startMiniRedis(t)
	defer srv.close()

	cfg := config.Default()
	cfg.Redis.Addr = srv.addr
	cfg.Redis.StockCacheTTL = 5 * time.Second
	log := slog.New(slog.DiscardHandler)
	rdb := cache.Open(context.Background(), cfg.Redis, log)
	defer func() { _ = rdb.Close() }()

	verifier, err := auth.NewHS256(cfg.Auth.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	// DB 留空：只要命中缓存就不应触发任何 SQL 查询。
	deps := &app.Deps{Config: cfg, Log: log, Redis: rdb, Auth: verifier}
	engine := httpserver.NewEngine("test", log)
	New(deps).RegisterRoutes(engine.Group("/api/v1"))

	v1, _ := json.Marshal(StockView{SKU: "SKU-A", Name: "T1", Price: 1000, Currency: "CNY", Status: "ON_SALE", Available: 11, Reserved: 2})
	v2, _ := json.Marshal(StockView{SKU: "SKU-A", Name: "T2", Price: 2000, Currency: "CNY", Status: "ON_SALE", Available: 99, Reserved: 0})
	if err := rdb.Set(context.Background(), "rt:inv:stock:t1:SKU-A", string(v1), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Set(context.Background(), "rt:inv:stock:t2:SKU-A", string(v2), time.Minute); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		tid   uint64
		avail int
		name  string
	}{
		{1, 11, "T1"},
		{2, 99, "T2"},
	} {
		tok, err := verifier.Sign(auth.Claims{Subject: "1", TenantID: tc.tid, ExpiresAt: time.Now().Add(time.Hour).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/inventories/SKU-A", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("tenant %d: code=%d body=%s", tc.tid, w.Code, w.Body.String())
		}
		var got StockView
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Available != tc.avail || got.Name != tc.name {
			t.Fatalf("tenant %d: got %+v, want avail=%d name=%s", tc.tid, got, tc.avail, tc.name)
		}
	}
}

type miniRedis struct {
	ln    net.Listener
	addr  string
	mu    sync.Mutex
	store map[string]string
}

func startMiniRedis(t *testing.T) *miniRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &miniRedis{ln: ln, addr: ln.Addr().String(), store: map[string]string{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(c)
		}
	}()
	return s
}

func (s *miniRedis) close() { _ = s.ln.Close() }

func (s *miniRedis) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	rd := bufio.NewReader(c)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "*") {
			continue
		}
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return
		}
		args := make([]string, 0, n)
		for range n {
			hdr, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			sz, err := strconv.Atoi(strings.TrimRight(hdr, "\r\n")[1:])
			if err != nil {
				return
			}
			buf := make([]byte, sz+2)
			if _, err := io.ReadFull(rd, buf); err != nil {
				return
			}
			args = append(args, string(buf[:sz]))
		}
		if len(args) == 0 {
			continue
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			_, _ = c.Write([]byte("-ERR unknown\r\n"))
		case "CLIENT", "SET":
			if strings.ToUpper(args[0]) == "SET" && len(args) >= 3 {
				s.mu.Lock()
				s.store[args[1]] = args[2]
				s.mu.Unlock()
			}
			_, _ = c.Write([]byte("+OK\r\n"))
		case "PING":
			_, _ = c.Write([]byte("+PONG\r\n"))
		case "GET":
			s.mu.Lock()
			v, ok := s.store[args[1]]
			s.mu.Unlock()
			if !ok {
				_, _ = c.Write([]byte("$-1\r\n"))
			} else {
				_, _ = fmt.Fprintf(c, "$%d\r\n%s\r\n", len(v), v)
			}
		default:
			_, _ = c.Write([]byte("-ERR unsupported\r\n"))
		}
	}
}
