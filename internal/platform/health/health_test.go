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
