package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

const secret = "0123456789abcdef0123456789abcdef"

func TestSignVerifyRoundTrip(t *testing.T) {
	v, _ := NewHS256(secret)
	tok, err := v.Sign(Claims{Subject: "7", TenantID: 3, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if uid, _ := c.UserID(); uid != 7 || c.TenantID != 3 {
		t.Fatalf("claims=%+v", c)
	}
}

func TestVerifyRejects(t *testing.T) {
	v, _ := NewHS256(secret)
	other, _ := NewHS256(strings.Repeat("x", 32))
	exp := time.Now().Add(time.Hour).Unix()
	good, _ := v.Sign(Claims{Subject: "1", TenantID: 1, ExpiresAt: exp})
	forged, _ := other.Sign(Claims{Subject: "1", TenantID: 2, ExpiresAt: exp})
	expired, _ := v.Sign(Claims{Subject: "1", TenantID: 1, ExpiresAt: time.Now().Add(-time.Hour).Unix()})
	noTenant, _ := v.Sign(Claims{Subject: "1", ExpiresAt: exp})
	noSub, _ := v.Sign(Claims{TenantID: 1, ExpiresAt: exp})
	parts := strings.Split(good, ".")
	algNone := b64.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + parts[1] + "."

	for name, tok := range map[string]string{
		"forged": forged, "expired": expired, "no tenant": noTenant, "no sub": noSub,
		"alg none": algNone, "garbage": "a.b", "tampered": parts[0] + "." + b64.EncodeToString([]byte(`{"sub":"1","tid":2,"exp":9999999999}`)) + "." + parts[2],
	} {
		if _, err := v.Verify(tok); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	v, _ := NewHS256(secret)
	r := gin.New()
	r.GET("/me", v.Middleware(), func(c *gin.Context) {
		tid, _ := tenant.FromContext(c.Request.Context())
		uid, _ := UserID(c.Request.Context())
		c.JSON(http.StatusOK, gin.H{"tid": tid, "uid": uid})
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/me", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}

	tok, _ := v.Sign(Claims{Subject: "9", TenantID: 4, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Tenant-ID", "999") // 必须被忽略
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != `{"tid":4,"uid":9}` {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}
