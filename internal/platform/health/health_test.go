package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func serve(t *testing.T, c *Checker, path string) (int, Result) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	c.Register(r, "v0.2.1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	var res Result
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("bad body %q: %v", w.Body.String(), err)
	}
	return w.Code, res
}

func TestReadyAllOK(t *testing.T) {
	c := New(time.Second)
	c.Add("mysql", func(context.Context) error { return nil })
	code, res := serve(t, c, "/readyz")
	if code != http.StatusOK || res.Checks["mysql"] != "ok" {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestReadyFailure(t *testing.T) {
	c := New(time.Second)
	c.Add("mysql", func(context.Context) error { return nil })
	c.Add("redis", func(context.Context) error { return errors.New("down") })
	code, res := serve(t, c, "/readyz")
	if code != http.StatusServiceUnavailable || res.Checks["redis"] != "fail" || res.Checks["mysql"] != "ok" {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestReadyTimeout(t *testing.T) {
	c := New(20 * time.Millisecond)
	c.Add("slow", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	if code, _ := serve(t, c, "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d", code)
	}
}

func TestDrainingAndLiveness(t *testing.T) {
	c := New(time.Second)
	c.SetDraining()
	if code, res := serve(t, c, "/readyz"); code != http.StatusServiceUnavailable || res.Status != "draining" || res.Version != "" {
		t.Fatalf("code=%d res=%+v", code, res)
	}
	if code, res := serve(t, c, "/healthz"); code != http.StatusOK || res.Status != "ok" || res.Version != "v0.2.1" {
		t.Fatalf("liveness while draining: code=%d res=%+v", code, res)
	}
}

// 依赖失败或停机摘流时，业务响应带 Connection: close，让 keep-alive 客户端换到其他副本；恢复后不再关闭。
func TestCloseWhenUnready(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var down bool
	c := New(time.Second)
	c.Add("mysql", func(context.Context) error {
		if down {
			return errors.New("down")
		}
		return nil
	})
	r := gin.New()
	r.Use(c.CloseWhenUnready())
	c.Register(r, "test")
	r.GET("/api", func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) })
	conn := func() string {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api", nil))
		return w.Header().Get("Connection")
	}
	probe := func() {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/readyz", nil))
	}

	if got := conn(); got != "" {
		t.Fatalf("before first probe: Connection=%q, want empty", got)
	}
	down = true
	probe()
	if got := conn(); got != "close" {
		t.Fatalf("dependency down: Connection=%q, want close", got)
	}
	down = false
	probe()
	if got := conn(); got != "" {
		t.Fatalf("recovered: Connection=%q, want empty", got)
	}
	c.SetDraining()
	if got := conn(); got != "close" {
		t.Fatalf("draining: Connection=%q, want close", got)
	}
}

func TestReadyOptionalDegraded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var redisDown, mysqlDown bool
	c := New(time.Second)
	c.Add("mysql", func(context.Context) error {
		if mysqlDown {
			return errors.New("mysql down")
		}
		return nil
	})
	c.AddOptional("redis", func(context.Context) error {
		if redisDown {
			return errors.New("redis down")
		}
		return nil
	})

	// 全部正常：200 ok
	code, res := serve(t, c, "/readyz")
	if code != http.StatusOK || res.Status != "ok" || res.Checks["redis"] != "ok" || !c.Ready() {
		t.Fatalf("all ok: code=%d res=%+v ready=%v", code, res, c.Ready())
	}

	// 仅可选依赖 Redis 失败：仍返回 200（status="degraded"），保持就绪不摘流
	redisDown = true
	code, res = serve(t, c, "/readyz")
	if code != http.StatusOK || res.Status != "degraded" || res.Checks["redis"] != "degraded" || res.Checks["mysql"] != "ok" || !c.Ready() {
		t.Fatalf("redis degraded: code=%d res=%+v ready=%v", code, res, c.Ready())
	}

	// 降级态下业务响应不带 Connection: close
	r := gin.New()
	r.Use(c.CloseWhenUnready())
	r.GET("/api", func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api", nil))
	if got := w.Header().Get("Connection"); got != "" {
		t.Fatalf("optional degraded should not close keep-alive: Connection=%q", got)
	}

	// 必须依赖 MySQL 也失败：返回 503 unavailable 并标记未就绪
	mysqlDown = true
	code, res = serve(t, c, "/readyz")
	if code != http.StatusServiceUnavailable || res.Status != "unavailable" || res.Checks["mysql"] != "fail" || res.Checks["redis"] != "degraded" || c.Ready() {
		t.Fatalf("mysql fail + redis degraded: code=%d res=%+v ready=%v", code, res, c.Ready())
	}
}
