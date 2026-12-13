package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
)

func TestRouterSelectsBackendFromVerifiedJWT(t *testing.T) {
	verifier, err := auth.NewHS256(strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	other, err := auth.NewHS256(strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	sign := func(v *auth.Verifier, tenantID uint64, ttl time.Duration) string {
		t.Helper()
		token, err := v.Sign(auth.Claims{Subject: "1", TenantID: tenantID, ExpiresAt: time.Now().Add(ttl).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + token
	}
	allowed := sign(verifier, 42, time.Hour)
	stable := sign(verifier, 43, time.Hour)
	wantBody := `{"amount":123}`
	backend := func(track string) *url.URL {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != wantBody || r.Method != http.MethodPost || r.URL.RequestURI() != "/api/v1/orders?test=1" {
				t.Errorf("proxy changed request method, URL or body")
			}
			if len(r.Header.Values("X-Tenant-ID")) != 0 {
				t.Error("proxy forwarded a client-supplied tenant header")
			}
			fmt.Fprint(w, track)
		}))
		t.Cleanup(server.Close)
		target, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	policy, err := parsePolicy("allowlist", "42,18446744073709551615")
	if err != nil {
		t.Fatal(err)
	}
	router := newRouter(verifier, policy, backend("stable"), backend("canary"))
	for _, tc := range []struct {
		name    string
		auth    []string
		headers []string
		want    string
	}{
		{"allowlisted", []string{allowed}, nil, "canary"},
		{"allowlisted with forged stable tenant", []string{allowed}, []string{"43"}, "canary"},
		{"stable with forged canary tenant", []string{stable}, []string{"42", "43"}, "stable"},
		{"unsigned request with forged tenant", nil, []string{"42"}, "stable"},
		{"wrong signature", []string{sign(other, 42, time.Hour)}, []string{"42"}, "stable"},
		{"expired token", []string{sign(verifier, 42, -time.Hour)}, nil, "stable"},
		{"ambiguous authorization", []string{allowed, stable}, nil, "stable"},
		{"maximum tenant ID", []string{sign(verifier, ^uint64(0), time.Hour)}, nil, "canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/v1/orders?test=1", strings.NewReader(wantBody))
			for _, token := range tc.auth {
				request.Header.Add("Authorization", token)
			}
			for _, id := range tc.headers {
				request.Header.Add("x-tenant-id", id)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Body.String() != tc.want {
				t.Fatalf("got %d %q, want 200 %q", response.Code, response.Body.String(), tc.want)
			}
		})
	}
}

func TestHashPolicyKeepsAndExpandsTenantCohort(t *testing.T) {
	for _, input := range [][2]string{{"allowlist", ""}, {"allowlist", "0,42"}, {"allowlist", "18446744073709551616"}, {"hash", "101"}, {"hash", "-1"}, {"unknown", "50"}} {
		if _, err := parsePolicy(input[0], input[1]); err == nil {
			t.Errorf("accepted invalid policy %q", input)
		}
	}
	policy := func(value string) routingPolicy {
		t.Helper()
		p, err := parsePolicy("hash", value)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	zero, quarter, duplicate, half, all := policy("0"), policy("25"), policy("25"), policy("50"), policy("100")
	selected := 0
	for tenantID := uint64(1); tenantID <= 1000; tenantID++ {
		if zero.useCanary(tenantID) || !all.useCanary(tenantID) {
			t.Fatalf("0%% or 100%% incorrectly routed tenant %d", tenantID)
		}
		inQuarter := quarter.useCanary(tenantID)
		if inQuarter != duplicate.useCanary(tenantID) || (inQuarter && !half.useCanary(tenantID)) {
			t.Fatalf("tenant %d moved between equivalent policies or during expansion", tenantID)
		}
		if inQuarter {
			selected++
		}
	}
	if selected < 200 || selected > 300 {
		t.Fatalf("25%% selected %d of 1000 tenants", selected)
	}
}
