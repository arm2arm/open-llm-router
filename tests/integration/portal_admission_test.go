package integration_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/arm2arm/open-llm-router/internal/config"
	"github.com/arm2arm/open-llm-router/internal/portal"
	"github.com/arm2arm/open-llm-router/internal/proxy"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

func TestPortalAdmissionAcrossInstances(t *testing.T) {
	var first *portal.Handler
	f := startPortal(t, usageOptions{
		portalConfig: func(c *config.Config) { c.AdminAPI.TrustedProxyCIDRs = []string{"192.0.2.0/24"} },
		portal:       func(h *portal.Handler, _ *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) { first = h },
	})
	second, err := portal.New(t.Context(), f.cfg, f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	reg := prometheus.NewRegistry()
	second.RegisterMetrics(reg)
	start := func(h *portal.Handler, peer, forwarded string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", f.cfg.Portal.BaseURL+"/portal/sign-in/keycloak", nil)
		r.RemoteAddr = peer + ":43210"
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ready := httptest.NewRecorder()
		second.ServeHTTP(ready, httptest.NewRequest("GET", f.cfg.Portal.BaseURL+"/portal/api/auth", nil))
		if strings.Contains(ready.Body.String(), `"available":true`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second instance never became available")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A shared NAT can start independent logins before reaching the limit.
	a, b := f.browser(t), f.browser(t)
	_, cookie := a.challenge(t)
	query, _ := b.challenge(t)
	execSQL(t, f.pool, `INSERT INTO portal_login_attempts(id_hash,state_hash,nonce,verifier,expires,source_bucket)
 SELECT sha256(i::text::bytea),state_hash,nonce,verifier,expires,source_bucket FROM
 (SELECT * FROM portal_login_attempts LIMIT 1) seed CROSS JOIN generate_series(1,254) i`)
	for _, tc := range []struct {
		peer, xff string
		code      int
	}{
		{"127.0.0.1", "198.51.100.1", 429},
		{"192.0.2.1", "127.0.0.1", 429},
		{"192.0.2.1", "", 400},
		{"192.0.2.1", "invalid", 400},
		{"192.0.2.1", "198.51.100.1", 303},
	} {
		got := start(second, tc.peer, tc.xff, nil)
		if got.Code != tc.code || (got.Code == 429 && got.Header().Get("Retry-After") == "") {
			t.Fatalf("expected %d, got %d", tc.code, got.Code)
		}
	}
	// Replacement at capacity must atomically free the old reservation. A
	// different browser can still complete its original login.
	if got := start(second, "127.0.0.1", "", cookie); got.Code != 303 {
		t.Fatal(got.Code)
	}
	code := f.provider.authorize(t, query, "shared-nat", []string{"staff"}, nil)
	callback := url.Values{"state": {query.Get("state")}, "code": {code}}
	if resp, _ := b.call(t, "GET", "/portal/callback?"+callback.Encode(), "", ""); resp.StatusCode != 303 {
		t.Fatalf("callback at capacity: %d", resp.StatusCode)
	}
	f.browser(t).challenge(t)
	metrics, err := reg.Gather()
	if err != nil || len(metrics) != 1 || metrics[0].GetName() != "olr_portal_login_admissions_total" || len(metrics[0].Metric) != 3 {
		t.Fatal("missing admission outcomes", err)
	}

	execSQL(t, f.pool, "DELETE FROM portal_login_attempts")
	previous := portal.MaxPendingLogins
	portal.MaxPendingLogins = 3
	defer func() { portal.MaxPendingLogins = previous }()
	gate := make(chan struct{})
	results := make(chan int, 12)
	for i := range 12 {
		go func() {
			<-gate
			results <- start([]*portal.Handler{first, second}[i%2], fmt.Sprintf("198.51.100.%d", i+1), "", nil).Code
		}()
	}
	close(gate)
	accepted := 0
	for range 12 {
		switch code := <-results; code {
		case 303:
			accepted++
		case 503:
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if accepted != 3 {
		t.Fatalf("expected exactly 3 admissions across replicas, got %d", accepted)
	}
}
