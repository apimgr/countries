package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/testutil"
)

func TestRequestFloodThresholdCountsRejectedRequestClassTraffic(t *testing.T) {
	server := &Server{floodRequests: make(map[string][]requestFloodHit)}
	start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for index := 0; index < 10; index++ {
		if flooded, _ := server.recordFloodRequest("192.0.2.1", "read", 1, 60, 100, start.Add(time.Duration(index)*time.Second)); flooded {
			t.Fatalf("request %d triggered flood before threshold", index+1)
		}
	}
	if flooded, triggered := server.recordFloodRequest("192.0.2.1", "read", 1, 60, 100, start.Add(10*time.Second)); !flooded || !triggered {
		t.Fatal("eleventh request did not exceed 10x class limit")
	}
	if flooded, triggered := server.recordFloodRequest("192.0.2.1", "read", 1, 60, 100, start.Add(11*time.Second)); !flooded || triggered {
		t.Fatal("continued flood was not detected exactly once")
	}
}

func TestRequestFloodThresholdUsesGlobalBurstAcrossClasses(t *testing.T) {
	server := &Server{floodRequests: make(map[string][]requestFloodHit)}
	start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for index := 0; index < 20; index++ {
		if flooded, _ := server.recordFloodRequest("192.0.2.2", "health", 1000, 60, 2, start.Add(time.Duration(index)*time.Second)); flooded {
			t.Fatalf("request %d triggered global flood before threshold", index+1)
		}
	}
	if flooded, triggered := server.recordFloodRequest("192.0.2.2", "write", 1000, 60, 2, start.Add(20*time.Second)); !flooded || !triggered {
		t.Fatal("twenty-first cross-class request did not exceed 10x global burst")
	}
}

func TestTokenPrefixCorrelationUsesOnlyStoredPrefixHash(t *testing.T) {
	first := "own_0123456789abcdefghijklmnopqrstuv"
	second := "own_0123456789zyxwvutsrqponmlkjihg"
	correlation := tokenPrefixCorrelation(first)
	if len(correlation) != 8 || correlation != tokenPrefixCorrelation(second) {
		t.Fatalf("token prefix correlations = %q and %q, want same eight-character prefix hash", correlation, tokenPrefixCorrelation(second))
	}
	if correlation == first || correlation == first[:12] {
		t.Fatal("token prefix correlation exposed credential material")
	}
}

func TestAPIAbuseThrottleIsTokenScopedAndCountsRejectedRequests(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "api-abuse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_0123456789abcdefghijklmnopqrstuv"
	cfg.Limit.Read = config.RateLimitRuleConfig{Requests: 1, Window: 60}
	cfg.Limit.GlobalBurst = 100
	server := &Server{db: db, config: cfg, floodRequests: make(map[string][]requestFloodHit)}
	server.rateLimiter = newRateLimiter(cfg.Limit)
	handler := server.requestFloodMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for index := 0; index < 12; index++ {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
		request.RemoteAddr = "192.0.2.30:1234"
		request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if index < 10 && response.Code != http.StatusNoContent {
			t.Fatalf("request %d status = %d, want 204", index+1, response.Code)
		}
		if index >= 10 && response.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d status = %d, want 429", index+1, response.Code)
		}
		if index >= 10 && response.Header().Get("Retry-After") != "900" {
			t.Fatalf("request %d Retry-After = %q, want 900", index+1, response.Header().Get("Retry-After"))
		}
	}
	if len(server.floodRequests) != 1 {
		t.Fatalf("token abuse buckets = %d, want one token-scoped bucket", len(server.floodRequests))
	}
	for key := range server.floodRequests {
		if len(key) != len("token:")+64 || key[:len("token:")] != "token:" {
			t.Fatalf("token abuse key is not a SHA-256 digest: %q", key)
		}
		if key == cfg.Server.Token {
			t.Fatal("raw token was used as the abuse bucket key")
		}
	}
	blocked, err := database.IsIPBlocked(context.Background(), db, "192.0.2.30", time.Now())
	if err != nil || blocked {
		t.Fatalf("API abuse blocked shared IP = %v, error = %v", blocked, err)
	}
}

func TestAPIAbuseThrottlePersistsForFifteenMinutesAndAlertsHourly(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "api-abuse-window.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tokenHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	started := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	blocked, alert, err := database.StartAPIAbuseThrottle(context.Background(), db, tokenHash, started)
	if err != nil || !blocked || !alert {
		t.Fatalf("first throttle = blocked %v, alert %v, error %v", blocked, alert, err)
	}
	blocked, retryAfter, err := database.CheckAPIAbuseThrottle(context.Background(), db, tokenHash, started.Add(14*time.Minute+59*time.Second))
	if err != nil || !blocked || retryAfter != 1 {
		t.Fatalf("throttle before expiry = %v, Retry-After %d, error %v", blocked, retryAfter, err)
	}
	blocked, retryAfter, err = database.CheckAPIAbuseThrottle(context.Background(), db, tokenHash, started.Add(15*time.Minute))
	if err != nil || blocked {
		t.Fatalf("throttle at expiry = %v, Retry-After %d, error %v", blocked, retryAfter, err)
	}
	blocked, alert, err = database.StartAPIAbuseThrottle(context.Background(), db, tokenHash, started.Add(15*time.Minute))
	if err != nil || !blocked || alert {
		t.Fatalf("second throttle = blocked %v, alert %v, error %v", blocked, alert, err)
	}
	blocked, alert, err = database.StartAPIAbuseThrottle(context.Background(), db, tokenHash, started.Add(time.Hour))
	if err != nil || !blocked || !alert {
		t.Fatalf("hourly alert throttle = blocked %v, alert %v, error %v", blocked, alert, err)
	}
}

func TestRequestFloodDoesNotCountAllowlistedTokenRequests(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_0123456789abcdefghijklmnopqrstuv"
	cfg.Limit.Read = config.RateLimitRuleConfig{Requests: 1, Window: 60}
	server := &Server{config: cfg, floodRequests: make(map[string][]requestFloodHit)}
	server.rateLimiter = newRateLimiter(cfg.Limit)
	handler := server.requestFloodMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for index := 0; index < 12; index++ {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
		request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
		request = request.WithContext(context.WithValue(request.Context(), allowlistedContextKey{}, true))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("allowlisted request %d status = %d, want 204", index+1, response.Code)
		}
	}
	if len(server.floodRequests) != 0 {
		t.Fatalf("allowlisted requests created %d flood buckets, want none", len(server.floodRequests))
	}
}

func TestRequestFloodMiddlewarePersistsAndEnforcesOneHourBlock(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "flood.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.DefaultConfig()
	cfg.Limit.Read = config.RateLimitRuleConfig{Requests: 1, Window: 60}
	cfg.Limit.GlobalBurst = 100
	server := &Server{db: db, config: cfg, floodRequests: make(map[string][]requestFloodHit)}
	server.rateLimiter = newRateLimiter(cfg.Limit)
	handler := server.blocklistMiddleware(server.requestFloodMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })))
	for index := 0; index < 11; index++ {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
		request.RemoteAddr = "192.0.2.20:1234"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if index < 10 && response.Code != http.StatusNoContent {
			t.Fatalf("request %d status = %d, want 204", index+1, response.Code)
		}
		if index == 10 && response.Code != http.StatusForbidden {
			t.Fatalf("threshold request status = %d, want 403", response.Code)
		}
	}
	active, err := database.IsIPBlocked(context.Background(), db, "192.0.2.20", time.Now())
	if err != nil || !active {
		t.Fatalf("persisted block active = %v, error = %v", active, err)
	}
}
