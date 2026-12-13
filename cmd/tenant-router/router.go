package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
)

type routingPolicy struct {
	allowlist map[uint64]struct{}
	percent   uint64
}

func parsePolicy(mode, value string) (routingPolicy, error) {
	switch mode {
	case "allowlist":
		tenants := make(map[uint64]struct{})
		for _, item := range strings.Split(value, ",") {
			id, err := strconv.ParseUint(item, 10, 64)
			if err != nil || id == 0 {
				return routingPolicy{}, fmt.Errorf("allowlist requires comma-separated positive tenant IDs")
			}
			tenants[id] = struct{}{}
		}
		return routingPolicy{allowlist: tenants}, nil
	case "hash":
		percent, err := strconv.ParseUint(value, 10, 64)
		if err != nil || percent > 100 {
			return routingPolicy{}, fmt.Errorf("hash requires an integer between 0 and 100")
		}
		return routingPolicy{percent: percent}, nil
	default:
		return routingPolicy{}, fmt.Errorf("routing mode must be allowlist or hash")
	}
}

func (p routingPolicy) useCanary(tenantID uint64) bool {
	if p.allowlist != nil {
		_, allowed := p.allowlist[tenantID]
		return allowed
	}
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], tenantID)
	sum := sha256.Sum256(id[:])
	return binary.BigEndian.Uint64(sum[:8])%100 < p.percent
}

func newRouter(verifier *auth.Verifier, policy routingPolicy, stable, canary *url.URL) http.Handler {
	stableProxy, canaryProxy := proxyTo(stable), proxyTo(canary)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Authorization is a singleton header. With no unambiguous, valid JWT,
		// keep public requests and the server's authentication failures on stable.
		if authorization := r.Header.Values("Authorization"); len(authorization) == 1 {
			if raw, ok := strings.CutPrefix(authorization[0], "Bearer "); ok {
				if claims, err := verifier.Verify(strings.TrimSpace(raw)); err == nil && policy.useCanary(claims.TenantID) {
					canaryProxy.ServeHTTP(w, r)
					return
				}
			}
		}
		stableProxy.ServeHTTP(w, r)
	})
}

func proxyTo(target *url.URL) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = r.In.Host
		r.Out.Header.Del("X-Tenant-ID")
		r.SetXForwarded()
	}}
}
