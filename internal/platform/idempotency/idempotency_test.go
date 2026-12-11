package idempotency

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestKey(t *testing.T) {
	for k, ok := range map[string]bool{
		"":                      false,
		"short":                 false,
		"order-2026-12-11-0001": true,
		"has space in it":       false,
		"6f1c2a9e-uuid-like:01": true,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", nil)
		c.Request.Header.Set(Header, k)
		_, err := Key(c)
		if (err == nil) != ok {
			t.Errorf("key %q: err=%v want ok=%v", k, err, ok)
		}
	}
}

func TestFingerprintStable(t *testing.T) {
	type line struct {
		SKU string `json:"sku"`
		Qty int    `json:"qty"`
	}
	a := Fingerprint([]line{{"A", 1}, {"B", 2}})
	b := Fingerprint([]line{{"A", 1}, {"B", 2}})
	c := Fingerprint([]line{{"A", 1}, {"B", 3}})
	if a != b || a == c || len(a) != 64 {
		t.Fatalf("a=%s b=%s c=%s", a, b, c)
	}
}
