package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/config"
)

func TestTorCircuitIdentityUsesOnlyTheLow32Bits(t *testing.T) {
	first := torCircuitIdentity("[2001:db8:1111:2222:3333:4444:5555:002a]:9050")
	second := torCircuitIdentity("[fcff:ffff:aaaa:bbbb:3333:4444:5555:002a]:9050")
	if first != "tor:5555002a" || second != first {
		t.Fatalf("circuit identities = %q and %q, want tor:5555002a regardless of the upper 96 bits", first, second)
	}
	if got := torCircuitIdentity("127.0.0.1:9050"); got != "" {
		t.Fatalf("IPv4 circuit identity = %q, want empty", got)
	}
}

func TestRequestClientIPDoesNotTreatULAAsTorOutsideTorListener(t *testing.T) {
	if got := requestClientIP("[fc00::1]:4321"); got != "fc00::1" {
		t.Fatalf("requestClientIP() = %q, want the literal ULA client address", got)
	}
}

func TestWeightedWindowCountsCurrentAndPreviousBuckets(t *testing.T) {
	start := time.Unix(1000, 0)
	events := []time.Time{start.Add(-9 * time.Second), start.Add(-time.Second), start.Add(2 * time.Second)}
	if got := weightedWindowCount(events, start.Add(2*time.Second), 10*time.Second); got != 2.6 {
		t.Fatalf("weighted count at bucket start = %.2f, want 2.60", got)
	}
	if got := weightedWindowCount(events, start.Add(9*time.Second), 10*time.Second); got != 1.2 {
		t.Fatalf("weighted count near bucket end = %.2f, want 1.20", got)
	}
}

func TestRateLimitIdentityUsesInstallationSecretAndEndpointClass(t *testing.T) {
	first := &rateLimiter{secret: []byte("installation secret")}
	second := &rateLimiter{secret: []byte("another installation secret")}
	key := first.identityClassKey("192.0.2.1", "read")
	if key == first.identityClassKey("192.0.2.1", "write") || key == second.identityClassKey("192.0.2.1", "read") || strings.Contains(key, "192.0.2.1") {
		t.Fatalf("rate-limit identity key is not class- and installation-specific: %q", key)
	}
}

func TestRateLimiterAppliesSlidingClassAndGlobalLimits(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	limiter := newRateLimiter(config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 2, Window: 10},
		Write:       config.RateLimitRuleConfig{Requests: 1, Window: 10},
		Health:      config.RateLimitRuleConfig{Requests: 2, Window: 10},
		GlobalBurst: 3,
	})
	limiter.now = func() time.Time { return now }

	for _, class := range []string{"read", "read", "write"} {
		if allowed, _, err := limiter.allow(context.Background(), "192.0.2.1", class, config.RateLimitRuleConfig{Requests: 2, Window: 10}); err != nil || !allowed {
			t.Fatalf("request class %q was rejected before its limit", class)
		}
	}
	if allowed, retry, err := limiter.allow(context.Background(), "192.0.2.1", "read", config.RateLimitRuleConfig{Requests: 2, Window: 10}); err != nil || allowed || retry != "10" {
		t.Fatalf("class limit result = (%v, %q), want (false, 10)", allowed, retry)
	}
	if allowed, retry, err := limiter.allow(context.Background(), "192.0.2.2", "read", config.RateLimitRuleConfig{Requests: 2, Window: 10}); err != nil || !allowed || retry != "" {
		t.Fatalf("separate client result = (%v, %q), want (true, empty)", allowed, retry)
	}

	now = now.Add(2 * time.Minute)
	if allowed, retry, err := limiter.allow(context.Background(), "192.0.2.1", "read", config.RateLimitRuleConfig{Requests: 2, Window: 10}); err != nil || !allowed || retry != "" {
		t.Fatalf("expired sliding window result = (%v, %q), want (true, empty)", allowed, retry)
	}
}

func TestRateLimitMiddlewareReturnsCanonical429(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 1, Window: 60},
		Write:       config.RateLimitRuleConfig{Requests: 1, Window: 60},
		Health:      config.RateLimitRuleConfig{Requests: 1, Window: 60},
		GlobalBurst: 10,
	})
	limiter.now = func() time.Time { return time.Unix(100, 0) }
	next := limiter.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	request.RemoteAddr = "192.0.2.8:1234"
	next.ServeHTTP(httptest.NewRecorder(), request)
	recorder := httptest.NewRecorder()
	next.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	if recorder.Header().Get("Retry-After") != "20" {
		t.Fatalf("Retry-After = %q, want 20 seconds to the next fixed-window boundary", recorder.Header().Get("Retry-After"))
	}
	if !strings.Contains(recorder.Body.String(), `"error": "RATE_LIMITED"`) || strings.Contains(recorder.Body.String(), "retry_after") || !strings.HasSuffix(recorder.Body.String(), "\n") {
		t.Fatalf("response body does not match canonical rate-limit error: %s", recorder.Body.String())
	}
}

func TestRateLimiterUsesValidBearerTokenInsteadOfClientIP(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg.Server.RateLimit.Read = config.RateLimitRuleConfig{Requests: 1, Window: 60}
	cfg.Server.RateLimit.GlobalBurst = 10
	s := newTestServerWithConfig(t, cfg)

	request := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	request.RemoteAddr = "192.0.2.8:1234"
	request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
	first := httptest.NewRecorder()
	s.router.ServeHTTP(first, request)
	if first.Code != http.StatusOK {
		t.Fatalf("first authenticated request status = %d, want 200", first.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	request.RemoteAddr = "198.51.100.9:1234"
	request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
	secondTokenRequest := httptest.NewRecorder()
	s.router.ServeHTTP(secondTokenRequest, request)
	if secondTokenRequest.Code != http.StatusTooManyRequests {
		t.Fatalf("second request for the same bearer token status = %d, want 429", secondTokenRequest.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	request.RemoteAddr = "192.0.2.8:4321"
	third := httptest.NewRecorder()
	s.router.ServeHTTP(third, request)
	if third.Code != http.StatusOK {
		t.Fatalf("anonymous request sharing the IP status = %d, want 200", third.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	request.RemoteAddr = "203.0.113.7:1234"
	request.Header.Set("Authorization", "Bearer invalid-token")
	fourth := httptest.NewRecorder()
	s.router.ServeHTTP(fourth, request)
	if fourth.Code != http.StatusOK {
		t.Fatalf("invalid optional bearer request status = %d, want public read 200", fourth.Code)
	}
}

func TestFailedMCPAuthenticationLocksOutClientIP(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg.Server.RateLimit.AuthFailures = config.RateLimitRuleConfig{Requests: 2, Window: 900}
	s := newTestServerWithConfig(t, cfg)
	request := func(token string) *httptest.ResponseRecorder {
		payload := mcpPayload("tools/list", map[string]interface{}{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/server/mcp", strings.NewReader(string(payload)))
		req.RemoteAddr = "192.0.2.10:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Method", "tools/list")
		req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		s.router.ServeHTTP(response, req)
		return response
	}
	if first := request("invalid-token"); first.Code != http.StatusUnauthorized {
		t.Fatalf("first invalid bearer status = %d, want 401", first.Code)
	}
	if second := request("invalid-token"); second.Code != http.StatusTooManyRequests {
		t.Fatalf("threshold invalid bearer status = %d, want 429", second.Code)
	}
	if valid := request(cfg.Server.Token); valid.Code != http.StatusTooManyRequests {
		t.Fatalf("valid bearer during IP lockout status = %d, want 429", valid.Code)
	}
}
