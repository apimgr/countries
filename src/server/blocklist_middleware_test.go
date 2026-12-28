package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/securitydata"
	"github.com/apimgr/countries/src/testutil"
)

func TestBlocklistMiddlewareEnforcesConfiguredAndTemporaryIPBlocks(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "blocks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := &Server{db: db, config: config.DefaultConfig()}
	server.config.Server.Security.BlockedIPs = []config.AllowlistEntry{{CIDR: "192.0.2.0/24"}}
	expiresAt := time.Now().Add(time.Hour)
	if err := database.AddIPBlock(context.Background(), db, database.IPBlock{IP: "198.51.100.7", Type: database.BlockTypeTemporary, Reason: "request_flood", BlockedAt: time.Now(), ExpiresAt: &expiresAt, OffenseCount: 1, AutoBlocked: true}); err != nil {
		t.Fatal(err)
	}
	handler := server.blocklistMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, ip := range []string{"192.0.2.4", "198.51.100.7"} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.RemoteAddr = ip + ":1234"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Errorf("blocked IP %s status = %d, want 403", ip, response.Code)
		}
	}
}

func TestReloadedAllowlistReleasesMatchingTemporaryBlock(t *testing.T) {
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "reload-blocks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	expiresAt := time.Now().Add(time.Hour)
	if err := database.AddIPBlock(context.Background(), db, database.IPBlock{IP: "192.0.2.10", Type: database.BlockTypeTemporary, Reason: "request_flood", BlockedAt: time.Now(), ExpiresAt: &expiresAt, AutoBlocked: true}); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db, config: config.DefaultConfig(), rateLimiter: newRateLimiter(config.DefaultConfig().Limit)}
	next := config.DefaultConfig()
	next.Server.Security.Allowlist = []config.AllowlistEntry{{CIDR: "192.0.2.0/24"}}
	server.ApplyReloadedConfig(next)
	blocked, err := database.IsIPBlocked(context.Background(), db, "192.0.2.10", time.Now())
	if err != nil || blocked {
		t.Fatalf("reloaded allowlist block remains = %v, error = %v", blocked, err)
	}
}

func TestBlocklistTargetsReadsRequestValuesAndRestoresBody(t *testing.T) {
	request := httptest.NewRequest("POST", "/contact?next_url=https%3A%2F%2Fquery.example%2F", strings.NewReader("email=person%40mail.example&reported_url=https%3A%2F%2Freported.example%2F"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://origin.example")
	targets, tooLarge, err := blocklistTargets(request)
	if err != nil || tooLarge {
		t.Fatalf("blocklistTargets() error = %v, tooLarge = %v", err, tooLarge)
	}
	for _, want := range []string{"https://origin.example", "https://query.example/", "person@mail.example", "https://reported.example/"} {
		if !blocklistContains(targets, want) {
			t.Errorf("targets %q do not contain %q", targets, want)
		}
	}
	body, err := io.ReadAll(request.Body)
	if err != nil || string(body) != "email=person%40mail.example&reported_url=https%3A%2F%2Freported.example%2F" {
		t.Fatalf("request body after inspection = %q, %v", body, err)
	}
}

func TestBlocklistTargetsUsesRefererWhenOriginAbsentAndScansJSON(t *testing.T) {
	request := httptest.NewRequest("POST", "/api", strings.NewReader(`{"contact":{"email":"person@mail.example"},"url":"https://target.example/path"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Referer", "https://referer.example/page")
	targets, tooLarge, err := blocklistTargets(request)
	if err != nil || tooLarge {
		t.Fatalf("blocklistTargets() error = %v, tooLarge = %v", err, tooLarge)
	}
	for _, want := range []string{"https://referer.example/page", "person@mail.example", "https://target.example/path"} {
		if !blocklistContains(targets, want) {
			t.Errorf("targets %q do not contain %q", targets, want)
		}
	}
}

func TestBlocklistTargetsRejectsOversizeBody(t *testing.T) {
	request := httptest.NewRequest("POST", "/api", strings.NewReader(strings.Repeat("x", blocklistRequestBodyLimit+1)))
	request.Header.Set("Content-Type", "application/json")
	_, tooLarge, err := blocklistTargets(request)
	if err != nil || !tooLarge {
		t.Fatalf("blocklistTargets() tooLarge = %v, error = %v", tooLarge, err)
	}
}

func TestBlocklistMiddlewareUsesCanonicalOversizeError(t *testing.T) {
	manager, err := securitydata.New(securitydata.Options{SecurityDir: filepath.Join(testutil.TempDir(t), "security")})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{config: config.DefaultConfig(), securityData: manager}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/countries", strings.NewReader(strings.Repeat("x", blocklistRequestBodyLimit+1)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.blocklistMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("oversized request reached the next handler")
	})).ServeHTTP(response, request)
	var envelope struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode oversized request response: %v", err)
	}
	if response.Code != http.StatusRequestEntityTooLarge || envelope.Error != "CONTENT_TOO_LARGE" {
		t.Fatalf("oversized request = status %d, error %q; want 413 CONTENT_TOO_LARGE", response.Code, envelope.Error)
	}
}

func blocklistContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
