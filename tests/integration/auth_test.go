package integration

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func credentialsFor(f *fixture, email, password string) map[string]any {
	return map[string]any{"tenant_code": f.TenantCode, "email": email, "password": password}
}

func authPost(t *testing.T, path string, body map[string]any) resp {
	t.Helper()
	return do(t, http.MethodPost, path, "", body, nil)
}

// loginCustomer 使用真实接口创建用户，替换 fixture 中 devtool 风格的测试令牌。
func loginCustomer(t *testing.T, f *fixture, email, password string) {
	t.Helper()
	body := credentialsFor(f, "  "+strings.ToUpper(email)+" ", password)
	body["tenant_id"] = f.TenantID + 1
	body["user_id"] = f.UserID
	body["role"] = "ADMIN"
	r := authPost(t, "/v1/auth/register", body)
	if r.Code != 201 || len(r.Body) != 1 {
		t.Fatalf("register: %d %s", r.Code, r.Raw)
	}
	uid := uint64(r.Body["user_id"].(float64))
	var row struct{ PasswordHash, Role string }
	must(t, env.db.Raw("SELECT password_hash,role FROM users WHERE tenant_id=? AND id=? AND email=?", f.TenantID, uid, email).Scan(&row).Error)
	if row.Role != "CUSTOMER" || uid == f.UserID || bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)) != nil {
		t.Fatal("unexpected role, identity or password hash")
	}
	login := authPost(t, "/api/v1/auth/login", credentialsFor(f, email, password))
	if login.Code != 200 || login.Body["token_type"] != "Bearer" || login.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("login status=%d", login.Code)
	}
	tok := login.Body["access_token"].(string)
	claims, err := env.auth.Verify(tok)
	must(t, err)
	if claims.TenantID != f.TenantID || claims.Subject != fmt.Sprint(uid) ||
		claims.ExpiresAt-claims.IssuedAt != int64(env.cfg.Auth.TokenTTL/time.Second) ||
		claims.ExpiresAt != int64(login.Body["expires_at"].(float64)) {
		t.Fatal("wrong tenant, user or token lifetime")
	}
	f.UserID, f.Token = uid, tok
}

func TestLoginTenantIsolation(t *testing.T) {
	a, b := newTenant(t, 10), newTenant(t, 20)
	email := "same@example.com"
	loginCustomer(t, a, email, "tenant-a-password")
	loginCustomer(t, b, email, "tenant-b-password")
	no, _ := a.mustCreateOrder(t, line{"SKU-A", 2})
	a.mustCreatePayment(t, no)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/orders/" + no},
		{http.MethodPost, "/api/v1/orders/" + no + "/payments"},
		{http.MethodPost, "/api/v1/orders/" + no + "/cancel"},
	} {
		r := do(t, tc.method, tc.path, b.Token, nil, map[string]string{"X-Tenant-ID": fmt.Sprint(a.TenantID)})
		if r.Code != 404 {
			t.Fatalf("%s returned %d", tc.path, r.Code)
		}
	}
	if r := do(t, http.MethodGet, "/api/v1/orders/"+no, a.Token, nil, nil); r.Code != 200 {
		t.Fatal(r.Raw)
	}
	if r := do(t, http.MethodGet, "/api/v1/inventories/SKU-A", b.Token, nil, nil); r.Code != 200 || r.Body["available"] != float64(20) {
		t.Fatal(r.Raw)
	}
	a.assertReconciled(t)
	b.assertReconciled(t)
}

func TestLoginErrors(t *testing.T) {
	f := newTenant(t, 1)
	password := "valid-test-password"
	body := credentialsFor(f, "customer@example.com", password)
	if r := authPost(t, "/api/v1/auth/register", body); r.Code != 201 {
		t.Fatal(r.Raw)
	}
	if r := authPost(t, "/api/v1/auth/register", body); r.Code != 409 {
		t.Fatalf("duplicate register status=%d", r.Code)
	}
	var expected string
	assertDenied := func(input map[string]any) {
		t.Helper()
		r := authPost(t, "/v1/auth/login", input)
		if r.Code != 401 || r.Body["code"] != "INVALID_CREDENTIALS" || (expected != "" && r.Raw != expected) {
			t.Fatalf("inconsistent rejection: %d", r.Code)
		}
		expected = r.Raw
	}
	assertDenied(credentialsFor(f, "customer@example.com", "wrong-password"))
	assertDenied(credentialsFor(f, "unknown@example.com", password))
	assertDenied(credentialsFor(f, "u@example.com", password))
	assertDenied(map[string]any{"tenant_code": "missing-" + randHex(6), "email": "customer@example.com", "password": password})
	must(t, env.db.Exec("UPDATE users SET status='DISABLED' WHERE tenant_id=? AND email=?", f.TenantID, body["email"]).Error)
	assertDenied(body)
	must(t, env.db.Exec("UPDATE users SET status='ACTIVE' WHERE tenant_id=?", f.TenantID).Error)
	must(t, env.db.Exec("UPDATE tenants SET status='SUSPENDED' WHERE id=?", f.TenantID).Error)
	assertDenied(body)
	if r := authPost(t, "/v1/auth/register", credentialsFor(f, "new@example.com", password)); r.Code != 409 {
		t.Fatalf("suspended tenant registration: %d", r.Code)
	}
}
