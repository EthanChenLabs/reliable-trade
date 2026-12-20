package user

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

func TestConcurrentRateLimit(t *testing.T) {
	var limit rateLimit
	now := time.Unix(0, 0)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 2 * requestsPerMinute {
		wg.Go(func() {
			if limit.retryAfter("one", now) == 0 {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != requestsPerMinute || limit.retryAfter("one", now.Add(59*time.Second)) != 1 {
		t.Fatal("unexpected request allowance")
	}
	if limit.retryAfter("two", now) != 0 || limit.retryAfter("one", now.Add(time.Minute)) != 0 {
		t.Fatal("other IP or next window blocked")
	}
}

func TestAuthRoutesShareLimit(t *testing.T) {
	engine := httpserver.NewEngine("test", slog.New(slog.DiscardHandler))
	m := New(nil)
	m.RegisterRoutes(engine.Group("/v1"))
	m.RegisterRoutes(engine.Group("/api/v1"))
	for i := 0; i <= requestsPerMinute; i++ {
		path := "/v1/auth/login"
		if i%2 == 1 {
			path = "/api/v1/auth/login"
		}
		if i == requestsPerMinute {
			path = "/api/v1/auth/register"
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("X-Forwarded-For", "198.51.100.1")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if i < requestsPerMinute && w.Code != 401 {
			t.Fatalf("request %d: %d", i, w.Code)
		}
		if i == requestsPerMinute && (w.Code != 429 || w.Header().Get("Retry-After") == "") {
			t.Fatalf("missing limit: %d", w.Code)
		}
	}
}

func TestCredentialValidation(t *testing.T) {
	engine := httpserver.NewEngine("test", slog.New(slog.DiscardHandler))
	New(nil).RegisterRoutes(engine.Group("/v1"))
	for _, body := range []string{
		`{"email":"a@b.com","password":"12345678","tenant_id":1}`,
		`{"tenant_code":"demo","email":"a@b.com","password":"short"}`,
		`{"tenant_code":"demo","email":"not-an-email","password":"12345678"}`,
		`{"tenant_code":"demo","email":"a@b.com","password":"` + strings.Repeat("a", 73) + `"}`,
		`{"tenant_code":"demo","email":"a@b.com","password":"` + strings.Repeat("a", 4096) + `"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/auth/register", strings.NewReader(body))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != 400 {
			t.Errorf("got %d", w.Code)
		}
	}
}

func TestRateLimitFallsBackToLocalWhenRedisDegraded(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	// 空地址构造已降级的 Redis 客户端，验证触发降级指标且回退到本地限流器。
	rdb := cache.Open(context.Background(), config.RedisConfig{}, log)
	defer func() { _ = rdb.Close() }()

	before := testutil.ToFloat64(metrics.RedisFallbacks.WithLabelValues(authRateLimitFeat, "circuit_open"))
	engine := httpserver.NewEngine("test", log)
	New(&app.Deps{Log: log, Redis: rdb}).RegisterRoutes(engine.Group("/api/v1"))

	for i := 0; i <= requestsPerMinute; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader("{}"))
		req.Header.Set("X-Forwarded-For", "198.51.100.99")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if i < requestsPerMinute && w.Code != http.StatusUnauthorized {
			t.Fatalf("request %d: got %d, want 401", i, w.Code)
		}
		if i == requestsPerMinute && (w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "") {
			t.Fatalf("request %d: got %d, want 429 with Retry-After", i, w.Code)
		}
	}
	after := testutil.ToFloat64(metrics.RedisFallbacks.WithLabelValues(authRateLimitFeat, "circuit_open"))
	if after-before < float64(requestsPerMinute+1) {
		t.Fatalf("fallback metric delta=%.0f, want >=%d", after-before, requestsPerMinute+1)
	}
}
