package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/testutil"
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

func TestWeightedCounterUsesCurrentAndPreviousBuckets(t *testing.T) {
	start := time.Unix(1000, 0)
	state := rateLimitWindow{count: 1, previous: 2, windowStart: start.Unix(), windowSecond: 10}
	if got := weightedCounter(state, start.Add(2*time.Second), 10*time.Second); got != 2.6 {
		t.Fatalf("weighted count at bucket start = %.2f, want 2.60", got)
	}
	if got := weightedCounter(state, start.Add(9*time.Second), 10*time.Second); got != 1.2 {
		t.Fatalf("weighted count near bucket end = %.2f, want 1.20", got)
	}
}

func TestFixedWindowCounterAdvancesExactlyOneWindow(t *testing.T) {
	limiter := &rateLimiter{}
	state := rateLimitWindow{count: 7, previous: 3, windowStart: 100, windowSecond: 10}
	state = limiter.advanceCounter(state, time.Unix(110, 0), 10*time.Second)
	if state.count != 0 || state.previous != 7 || state.windowStart != 110 {
		t.Fatalf("one-window advancement = %+v, want current=0 previous=7 start=110", state)
	}
	state.count = 2
	state = limiter.advanceCounter(state, time.Unix(130, 0), 10*time.Second)
	if state.count != 0 || state.previous != 0 || state.windowStart != 130 {
		t.Fatalf("multi-window advancement = %+v, want both counts reset at 130", state)
	}
}

func TestRateLimiterPersistsAndRestoresHMACCounterSnapshots(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "rate-limits.db"))
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 5, Window: 10},
		Write:       config.RateLimitRuleConfig{Requests: 5, Window: 10},
		Health:      config.RateLimitRuleConfig{Requests: 5, Window: 10},
		GlobalBurst: 20,
	}
	now := time.Now().UTC().Truncate(10 * time.Second).Add(2 * time.Second)
	windowStart := now.Unix() - now.Unix()%10
	first := newRateLimiter(cfg, db)
	first.now = func() time.Time { return now }
	legacyTimestamp := windowStart - 5
	legacyKey := "hmac:" + first.identityClassKey("192.0.2.44", "read") + ":" + strconv.FormatInt(legacyTimestamp, 10) + "-1"
	if _, err := db.Exec(`INSERT INTO rate_limits(key,count,prev_count,window_start,updated_at) VALUES(?,1,0,?,?)`, legacyKey, legacyTimestamp, legacyTimestamp); err != nil {
		t.Fatalf("insert legacy event row: %v", err)
	}
	if allowed, _, err := first.allow(context.Background(), "192.0.2.44", "read", cfg.Read); err != nil || !allowed {
		t.Fatalf("first request = (%v, %v), want allowed", allowed, err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("flush first limiter: %v", err)
	}
	key := "hmac:" + first.identityClassKey("192.0.2.44", "read")
	var count, previous, start int64
	if err := db.QueryRow(`SELECT count, prev_count, window_start FROM rate_limits WHERE key=?`, key).Scan(&count, &previous, &start); err != nil {
		t.Fatalf("read persisted counter: %v", err)
	}
	if count != 1 || previous != 1 || start != windowStart || strings.Contains(key, "192.0.2.44") {
		t.Fatalf("persisted snapshot=(%d,%d,%d), key=%q", count, previous, start, key)
	}
	var retainedLegacy int
	if err := db.QueryRow(`SELECT COUNT(*) FROM rate_limits WHERE key=?`, "legacy:"+legacyKey).Scan(&retainedLegacy); err != nil || retainedLegacy != 1 {
		t.Fatalf("legacy event retention = (%d, %v), want one retained row", retainedLegacy, err)
	}
	second := newRateLimiter(cfg, db)
	second.now = func() time.Time { return now }
	if err := second.seedMemoryFromDatabase("192.0.2.44", "read", now); err != nil {
		t.Fatalf("seed restored counter: %v", err)
	}
	state := second.windows[rateLimitKey{client: second.identityClassKey("192.0.2.44", "read"), class: "read"}]
	if state.count != 1 || state.previous != 1 || state.windowStart != windowStart {
		t.Fatalf("restored counter = %+v, want current=1 previous=1 start=%d", state, windowStart)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("close second limiter: %v", err)
	}
}

func TestRateLimiterFailsClosedWhenDatabaseSeedFails(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "rate-limit-seed-failure.db"))
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	limiter := newRateLimiter(config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 5, Window: 60},
		GlobalBurst: 20,
	}, db)
	if err := limiter.Close(); err != nil {
		t.Fatalf("close limiter before database failure: %v", err)
	}
	if err := database.Close(db); err != nil {
		t.Fatalf("close database: %v", err)
	}
	allowed, _, err := limiter.allow(context.Background(), "192.0.2.48", "read", limiter.config.Read)
	if err == nil || allowed {
		t.Fatalf("allow() with unavailable database = (%v, %v), want a closed failure", allowed, err)
	}
}

func TestQueueRedisSnapshotKeepsNewestWindowState(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{
		Read: config.RateLimitRuleConfig{Requests: 10, Window: 10},
	})
	client := "192.0.2.45"
	newer := []interface{}{int64(8), int64(3), int64(200), int64(10)}
	older := []interface{}{int64(2), int64(1), int64(190), int64(10)}
	limiter.queueRedisSnapshot(client, "read", newer)
	limiter.queueRedisSnapshot(client, "read", older)

	key := "hmac:" + limiter.identityClassKey(client, "read")
	got := limiter.pending[key]
	if got.count != 8 || got.previous != 3 || got.windowStart != 200 {
		t.Fatalf("pending snapshot after stale response = %+v, want count=8 previous=3 start=200", got)
	}
}

func TestQueueRedisSnapshotDoesNotReplacePersistedState(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{
		Read: config.RateLimitRuleConfig{Requests: 10, Window: 10},
	})
	client := "192.0.2.49"
	key := "hmac:" + limiter.identityClassKey(client, "read")
	limiter.persisted[key] = rateLimitSnapshot{
		key: key, class: "read", count: 8, previous: 3, windowStart: 200, windowSecond: 10,
	}
	limiter.queueRedisSnapshot(client, "read", []interface{}{int64(2), int64(1), int64(190), int64(10)})
	if len(limiter.pending) != 0 {
		t.Fatalf("stale Redis snapshot was queued after persisted state: %+v", limiter.pending[key])
	}

	limiter.config.Read.Window = 20
	limiter.queueRedisSnapshot(client, "read", []interface{}{int64(1), int64(0), int64(200), int64(20)})
	if got := limiter.pending[key]; got.windowSecond != 20 {
		t.Fatalf("snapshot for current configured window = %+v, want 20-second window", got)
	}
}

func TestPruningExpiredCountersAlsoPrunesSeedMarkers(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{})
	key := rateLimitKey{client: "hmac-digest", class: "read"}
	limiter.windows[key] = rateLimitWindow{count: 1, windowStart: 1}
	limiter.seeded[key] = true
	limiter.mu.Lock()
	limiter.pruneCountersLocked(time.Unix(48*60*60+2, 0))
	limiter.mu.Unlock()
	if _, exists := limiter.windows[key]; exists {
		t.Fatal("expired rate-limit counter was retained")
	}
	if _, exists := limiter.seeded[key]; exists {
		t.Fatal("seed marker remained after its counter was pruned")
	}
}

func TestRateLimiterWindowChangeResetsPersistedCounterOnRestart(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "rate-limit-window-change.db"))
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	oldConfig := config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 10, Window: 10},
		GlobalBurst: 20,
	}
	now := time.Unix(200, 0).UTC()
	first := newRateLimiter(oldConfig, db)
	first.now = func() time.Time { return now }
	if allowed, _, err := first.allow(context.Background(), "192.0.2.46", "read", oldConfig.Read); err != nil || !allowed {
		t.Fatalf("old-window request = (%v, %v), want allowed", allowed, err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("flush old-window limiter: %v", err)
	}

	newConfig := oldConfig
	newConfig.Read.Window = 20
	second := newRateLimiter(newConfig, db)
	second.now = func() time.Time { return now }
	if err := second.seedMemoryFromDatabase("192.0.2.46", "read", now); err != nil {
		t.Fatalf("seed changed-window counter: %v", err)
	}
	state := second.windows[rateLimitKey{client: second.identityClassKey("192.0.2.46", "read"), class: "read"}]
	if state.count != 0 || state.previous != 0 || state.windowSecond != 20 {
		t.Fatalf("counter after window change = %+v, want reset counters and 20-second window", state)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("flush new-window limiter: %v", err)
	}
	var count, previous, seconds int64
	key := "hmac:" + second.identityClassKey("192.0.2.46", "read")
	if err := db.QueryRow(`SELECT count, prev_count FROM rate_limits WHERE key=?`, key).Scan(&count, &previous); err != nil {
		t.Fatalf("read new-window snapshot: %v", err)
	}
	var storedSeconds string
	if err := db.QueryRow(`SELECT value FROM server_state WHERE key=?`, "rate_limit_window:"+key).Scan(&storedSeconds); err != nil {
		t.Fatalf("read persisted counter window: %v", err)
	}
	seconds, err = strconv.ParseInt(storedSeconds, 10, 64)
	if err != nil || count != 0 || previous != 0 || seconds != 20 {
		t.Fatalf("persisted new-window snapshot = (%d,%d,%d), want (0,0,20); parse error=%v", count, previous, seconds, err)
	}
}

func TestRateLimiterWindowChangeResetsMemoryCounterOnReload(t *testing.T) {
	oldConfig := config.RateLimitConfig{
		Read:        config.RateLimitRuleConfig{Requests: 10, Window: 10},
		GlobalBurst: 20,
	}
	limiter := newRateLimiter(oldConfig)
	now := time.Unix(200, 0).UTC()
	limiter.now = func() time.Time { return now }
	client := "192.0.2.47"
	if allowed, _, err := limiter.allow(context.Background(), client, "read", oldConfig.Read); err != nil || !allowed {
		t.Fatalf("old-window request = (%v, %v), want allowed", allowed, err)
	}

	newConfig := oldConfig
	newConfig.Read.Window = 20
	limiter.config = newConfig
	if allowed, _, err := limiter.allow(context.Background(), client, "read", newConfig.Read); err != nil || !allowed {
		t.Fatalf("new-window request = (%v, %v), want allowed", allowed, err)
	}
	state := limiter.windows[rateLimitKey{client: limiter.identityClassKey(client, "read"), class: "read"}]
	if state.count != 1 || state.previous != 0 || state.windowSecond != 20 || state.windowStart != 200 {
		t.Fatalf("counter after configuration reload = %+v, want current=1 previous=0 start=200 window=20s", state)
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
	cfg.Limit.Read = config.RateLimitRuleConfig{Requests: 1, Window: 60}
	cfg.Limit.GlobalBurst = 10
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

func TestRateLimiterAuthFailurePrefixAndGlobalBudgets(t *testing.T) {
	for _, test := range []struct {
		name        string
		prefixLimit int
		globalLimit int
		prefix      string
		blockedOn   int
	}{
		{name: "existing token prefix", prefixLimit: 2, globalLimit: 100, prefix: "known-prefix", blockedOn: 3},
		{name: "server wide", prefixLimit: 100, globalLimit: 2, blockedOn: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			limiter := newRateLimiter(config.RateLimitConfig{
				Read:         config.RateLimitRuleConfig{Requests: 100, Window: 60},
				AuthFailures: config.RateLimitRuleConfig{Requests: 100, Window: 60, PrefixRequests: test.prefixLimit, GlobalRequests: test.globalLimit},
				GlobalBurst:  100,
			})
			limiter.now = func() time.Time { return time.Unix(100, 0) }
			valid := false
			limiter.authRequired = func(*http.Request) bool { return true }
			limiter.authValid = func(*http.Request) bool { return valid }
			limiter.authPrefix = func(*http.Request) (string, error) { return test.prefix, nil }
			next := limiter.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			for attempt := 1; attempt <= test.blockedOn; attempt++ {
				request := httptest.NewRequest(http.MethodGet, "/api/v1/server/auth/check", nil)
				request.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", attempt)
				recorder := httptest.NewRecorder()
				next.ServeHTTP(recorder, request)
				want := http.StatusNoContent
				if attempt == test.blockedOn {
					want = http.StatusTooManyRequests
				}
				if recorder.Code != want {
					t.Fatalf("failed attempt %d status = %d, want %d", attempt, recorder.Code, want)
				}
			}
			valid = true
			validRequest := httptest.NewRequest(http.MethodGet, "/api/v1/server/auth/check", nil)
			validRequest.RemoteAddr = "192.0.2.99:1234"
			validRecorder := httptest.NewRecorder()
			next.ServeHTTP(validRecorder, validRequest)
			if validRecorder.Code != http.StatusNoContent {
				t.Fatalf("valid credential status = %d, want %d", validRecorder.Code, http.StatusNoContent)
			}
		})
	}
}

func TestFailedMCPAuthenticationLocksOutClientIP(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg.Limit.AuthFailures = config.RateLimitRuleConfig{Requests: 2, Window: 900}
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
