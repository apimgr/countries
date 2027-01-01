package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/auditlog"
	commontheme "github.com/apimgr/countries/src/common/theme"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/countries"
	"github.com/apimgr/countries/src/database"
	graphqlapi "github.com/apimgr/countries/src/graphql"
	appmode "github.com/apimgr/countries/src/mode"
	"github.com/apimgr/countries/src/swagger"
	"github.com/apimgr/countries/src/testutil"
)

// fixtureJSON is a minimal, deterministic country dataset so handler tests
// do not depend on the real embedded countries.json.
const fixtureJSON = `[
	{"name": {"common": "Testland", "official": "Republic of Testland"}, "cca2": "TL", "cca3": "TST", "ccn3": "001", "capital": ["Testville"], "region": "Europe", "latlng": [10, 20]},
	{"name": {"common": "Otherland", "official": "Republic of Otherland"}, "cca2": "OL", "cca3": "OTH", "capital": ["Othertown"], "region": "Asia", "latlng": [30, 40]}
]`

func TestMaintenanceEmailTemplatesAreEmbedded(t *testing.T) {
	for _, test := range []struct {
		name      string
		variables []string
	}{
		{name: "maintenance_entered", variables: []string{"{reason}", "{since}"}},
		{name: "self_healing_exhausted", variables: []string{"{reason}", "{attempts}", "{since}"}},
		{name: "maintenance_recovered", variables: []string{"{cause}", "{recovered_at}", "{status}"}},
	} {
		contents, err := fs.ReadFile(EmailTemplateFS(), test.name+".tmpl")
		if err != nil {
			t.Fatalf("read embedded %s template: %v", test.name, err)
		}
		for _, variable := range test.variables {
			if !strings.Contains(string(contents), variable) {
				t.Errorf("embedded %s template is missing %s", test.name, variable)
			}
		}
	}
}

// newTestServer builds a fully wired Server backed by fixture data and the
// default config, exactly as production does, but without touching the
// network — requests are dispatched in-process via httptest.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	return newTestServerWithConfig(t, config.DefaultConfig())
}

func newTestServerWithConfig(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	svc, err := countries.NewService([]byte(fixtureJSON))
	if err != nil {
		t.Fatalf("countries.NewService() unexpected error: %v", err)
	}
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	if err := database.EnsureGeneratedSecrets(context.Background(), db); err != nil {
		t.Fatalf("database.EnsureGeneratedSecrets() error = %v", err)
	}
	server := New(svc, cfg, "0.0.0.0", "8080", "test-version", "2024-01-01", "abc123", db)
	server.SetAuditLogDir(testutil.TempDir(t))
	t.Cleanup(func() {
		if server.rateLimiter != nil {
			_ = server.rateLimiter.Close()
		}
		_ = db.Close()
	})
	return server
}

func doRequest(s *Server, method, path string, body []byte) *httptest.ResponseRecorder {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if strings.HasPrefix(path, "/api/") {
		req.Header.Set("Accept", "application/json")
	} else {
		req.Header.Set("Accept", "text/html")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func testCSRFToken(t *testing.T, s *Server, owner string) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	if owner != "" {
		request.AddCookie(&http.Cookie{Name: ownerTokenCookieName, Value: owner})
	}
	token := s.csrfToken(httptest.NewRecorder(), request, false)
	if token == "" {
		t.Fatal("could not create test CSRF token")
	}
	return token
}

func TestCSRFTokenIsCanonicalAndNotOwnerBound(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	token := s.csrfToken(httptest.NewRecorder(), request, false)
	if len(token) != 108 || !s.validCSRFValue(request, token) {
		t.Fatalf("issued CSRF token length=%d valid=%v, want canonical 108-character value", len(token), s.validCSRFValue(request, token))
	}
	ownerRequest := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	ownerRequest.AddCookie(&http.Cookie{Name: ownerTokenCookieName, Value: "own_0123456789abcdefghijklmnopqrstuv"})
	if !s.validCSRFValue(ownerRequest, token) {
		t.Fatal("CSRF token was incorrectly bound to the owner-token cookie")
	}
	malformed := token + "="
	if s.validCSRFValue(request, malformed) {
		t.Fatal("noncanonical CSRF token encoding was accepted")
	}
}

func TestCSRFMiddlewareChecksFetchMetadataOriginAndToken(t *testing.T) {
	s := newTestServer(t)
	endpoint := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	middleware := s.csrfMiddleware(endpoint)
	base := httptest.NewRequest(http.MethodPost, "http://localhost:8080/server/preferences", nil)
	sameOrigin := s.reportOrigin(base)
	token := testCSRFToken(t, s, "")
	request := func(origin, site, authorization string, withToken bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, sameOrigin+"/server/preferences", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		if withToken {
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
			req.Header.Set("X-CSRF-Token", token)
		}
		recorder := httptest.NewRecorder()
		middleware.ServeHTTP(recorder, req)
		return recorder
	}
	for _, test := range []struct {
		name          string
		origin        string
		site          string
		authorization string
		withToken     bool
		want          int
	}{
		{name: "same origin with token", origin: sameOrigin, site: "same-origin", withToken: true, want: http.StatusNoContent},
		{name: "cross site rejected before token", origin: sameOrigin, site: "cross-site", withToken: true, want: http.StatusForbidden},
		{name: "foreign origin rejected when fetch metadata is absent", origin: "https://attacker.example", withToken: true, want: http.StatusForbidden},
		{name: "null origin proceeds to token check", origin: "null", withToken: true, want: http.StatusNoContent},
		{name: "missing token rejected", origin: sameOrigin, site: "same-origin", want: http.StatusForbidden},
		{name: "authorization bypass", origin: "https://attacker.example", authorization: "Basic opaque", want: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := request(test.origin, test.site, test.authorization, test.withToken)
			if got.Code != test.want {
				t.Fatalf("status = %d, want %d; body=%s", got.Code, test.want, got.Body.String())
			}
		})
	}
}

func TestCSRFFailureUsesCanonicalNegotiatedContract(t *testing.T) {
	s := newTestServer(t)
	for _, test := range []struct {
		name        string
		accept      string
		contentType string
		body        string
	}{
		{name: "json", accept: "application/json", contentType: "application/json", body: `"error": "CSRF_FAILED"`},
		{name: "plain text", accept: "text/plain", contentType: "text/plain", body: "CSRF token validation failed\n"},
		{name: "html", accept: "text/html", contentType: "text/html", body: "CSRF token validation failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/server/preferences", nil)
			request.Header.Set("Accept", test.accept)
			response := httptest.NewRecorder()
			s.errorResponse(response, request, "CSRF token validation failed", http.StatusForbidden)
			if response.Code != http.StatusForbidden || !strings.Contains(response.Header().Get("Content-Type"), test.contentType) || !strings.Contains(response.Body.String(), test.body) {
				t.Fatalf("CSRF error status=%d content-type=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
			}
		})
	}
}

type serverSQLiteCodeError struct{ code int }

func (err serverSQLiteCodeError) Error() string { return "database I/O failure" }
func (err serverSQLiteCodeError) Code() int     { return err.code }

func TestDatabaseAnomalyReplacesAffectedWriteResponseWithMaintenance(t *testing.T) {
	s := newTestServer(t)
	handler := s.maintenanceWriteMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := database.Write(r.Context(), s.db, func(*sql.Tx) error {
			return serverSQLiteCodeError{code: 10}
		})
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "write failed")
		}
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/test", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("anomalous write status = %d, want 503; body=%q", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Maintenance-Reason") != "database_anomaly" || response.Header().Get("Retry-After") == "" {
		t.Fatalf("maintenance headers = %#v", response.Header())
	}
	if !strings.Contains(response.Body.String(), `"error": "MAINTENANCE"`) {
		t.Fatalf("maintenance response body = %q", response.Body.String())
	}
}

func TestInvalidConsentCookieCannotEnableOptionalCategories(t *testing.T) {
	s := newTestServer(t)
	s.config.Server.Tracking.Type = "plausible"
	for _, value := range []string{
		url.PathEscape(`{"essential":false,"preferences":true,"analytics":true,"timestamp":1}`),
		url.PathEscape(`{"essential":true,"preferences":true,"analytics":true}`),
		"not-json",
	} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: value})
		if s.hasConsentCookie(request) || s.trackingAllowed(request) || s.preferencesConsentAccepted(request) {
			t.Fatalf("invalid consent cookie %q enabled an optional category", value)
		}
	}
}

func TestConsentUpdatesRecordPolicyVersionAndRealClientAddress(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodPost, "/server/consent", nil)
	request.RemoteAddr = "192.0.2.44:3456"
	s.recordConsentUpdated(request, "cookie_consent", map[string]any{"essential": true, "analytics": false})
	audit, err := os.ReadFile(filepath.Join(s.auditLogDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"event":"compliance.consent_updated"`, `"policy_version":"1"`, `192.0.2.44`} {
		if !strings.Contains(string(audit), required) {
			t.Errorf("consent audit does not contain %q: %s", required, audit)
		}
	}
}

func TestVersionedAPIRootMatchesAutodiscoverAndRedirectsTrailingSlash(t *testing.T) {
	server := newTestServer(t)
	root := doRequest(server, http.MethodGet, "/api/v1", nil)
	if root.Code != http.StatusOK {
		t.Fatalf("API root status = %d, want %d: %s", root.Code, http.StatusOK, root.Body.String())
	}
	autodiscover := doRequest(server, http.MethodGet, "/api/autodiscover", nil)
	if root.Body.String() != autodiscover.Body.String() {
		t.Fatalf("API root response differs from autodiscover:\nroot: %s\nautodiscover: %s", root.Body.String(), autodiscover.Body.String())
	}

	redirect := doRequest(server, http.MethodGet, "/api/v1/?source=test", nil)
	if redirect.Code != http.StatusMovedPermanently {
		t.Fatalf("API root trailing-slash status = %d, want %d", redirect.Code, http.StatusMovedPermanently)
	}
	if got := redirect.Header().Get("Location"); got != "/api/v1?source=test" {
		t.Fatalf("API root trailing-slash Location = %q", got)
	}
}

func TestGraphQLUnversionedAliasGETMatchesCanonicalRoute(t *testing.T) {
	server := newTestServer(t)
	query := url.QueryEscape("{ countries { name { common } } }")
	canonical := doRequest(server, http.MethodGet, "/api/v1/server/graphql?query="+query, nil)
	alias := doRequest(server, http.MethodGet, "/api/graphql?query="+query, nil)
	if canonical.Code != alias.Code || canonical.Header().Get("Content-Type") != alias.Header().Get("Content-Type") || canonical.Body.String() != alias.Body.String() {
		t.Fatalf("GraphQL alias differs from canonical route: canonical=(%d, %q, %q) alias=(%d, %q, %q)", canonical.Code, canonical.Header().Get("Content-Type"), canonical.Body.String(), alias.Code, alias.Header().Get("Content-Type"), alias.Body.String())
	}
}

func TestHandleHealthz(t *testing.T) {
	svc, err := countries.NewService([]byte(fixtureJSON))
	if err != nil {
		t.Fatalf("countries.NewService() unexpected error: %v", err)
	}
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "health.db"))
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.DefaultConfig()
	cfg.Server.GeoIP.Enabled = false
	s := New(svc, cfg, "0.0.0.0", "8080", "test-version", "2024-01-01", "abc123", db)
	s.SetMetricsDataDir(testutil.TempDir(t))
	s.SetSchedulerRunning(true)
	for _, path := range []string{"/server/healthz", "/api/v1/server/healthz", "/api/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, rec.Code)
		}
		var got HealthResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: invalid JSON body: %v", path, err)
		}
		if got.Status != "healthy" || got.Project.Name == "" {
			t.Errorf("%s: health response = %+v, want healthy single-instance response", path, got)
		}
		if strings.Contains(rec.Body.String(), `"cluster"`) {
			t.Errorf("%s: health response exposes unsupported cluster state", path)
		}
	}
}

func TestDebugEndpointsRequireDebugFlag(t *testing.T) {
	previous := appmode.DebugEnabled()
	t.Cleanup(func() { appmode.SetDebugEnabled(previous) })
	appmode.SetDebugEnabled(false)
	withoutDebug := newTestServer(t)
	for _, path := range []string{"/debug/vars", "/debug/config", "/api/v1/debug/config", "/api/debug/config"} {
		if got := doRequest(withoutDebug, http.MethodGet, path, nil).Code; got != http.StatusNotFound {
			t.Fatalf("debug endpoint %s without debug flag status = %d, want 404", path, got)
		}
	}
	appmode.SetDebugEnabled(true)
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_debug_test_token"
	cfg.Server.Database.URL = "libsql://db.example.test?authToken=database-url-secret"
	cfg.Server.Cache.URL = "rediss://cache-user:cache-url-secret@cache.example.test:6379/0"
	withDebug, db := newTokenTestServer(t)
	withDebug.config.Server.Token = cfg.Server.Token
	withDebug.config.Server.Database.URL = cfg.Server.Database.URL
	withDebug.config.Server.Cache.URL = cfg.Server.Cache.URL
	paths := []string{
		"/debug/vars", "/debug/config", "/debug/routes", "/debug/cache", "/debug/db",
		"/debug/scheduler", "/debug/components", "/debug/memory", "/debug/goroutines", "/debug/pprof",
	}
	for _, path := range paths {
		if got := doRequest(withDebug, http.MethodGet, path, nil).Code; got != http.StatusUnauthorized {
			t.Errorf("debug endpoint %s without operator token status = %d, want 401", path, got)
		}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
		response := httptest.NewRecorder()
		withDebug.router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Errorf("debug endpoint %s with operator token status = %d, want 200: %s", path, response.Code, response.Body.String())
		}
		if path == "/debug/components" && (!strings.Contains(response.Body.String(), `id="dark-ltr"`) || !strings.Contains(response.Body.String(), `id="light-rtl"`) || !strings.Contains(response.Body.String(), "aria-busy=\"true\"")) {
			t.Error("component gallery omitted theme/direction previews or component states")
		}
		if path == "/debug/config" && strings.Contains(response.Body.String(), cfg.Server.Token) {
			t.Error("debug configuration exposed the operator token")
		}
		if path == "/debug/config" && (strings.Contains(response.Body.String(), "database-url-secret") || strings.Contains(response.Body.String(), "cache-url-secret")) {
			t.Error("debug configuration exposed database or cache URL credentials")
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/debug/error500", nil)
	request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
	response := httptest.NewRecorder()
	withDebug.router.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Errorf("debug error renderer status = %d, want 500", response.Code)
	}
	_, ownerToken, err := database.CreateOwnerToken(context.Background(), db, withDebug.config.Server.Security.EncryptionKey)
	if err != nil {
		t.Fatalf("create owner token: %v", err)
	}
	for _, tc := range []struct {
		name       string
		authorize  string
		queryToken string
		wantStatus int
	}{
		{name: "missing authorization", wantStatus: http.StatusUnauthorized},
		{name: "wrong token", authorize: "adm_wrong_test_token", wantStatus: http.StatusUnauthorized},
		{name: "owner token", authorize: ownerToken, wantStatus: http.StatusForbidden},
		{name: "token in query", queryToken: cfg.Server.Token, wantStatus: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/debug/error500", nil)
			if tc.authorize != "" {
				request.Header.Set("Authorization", "Bearer "+tc.authorize)
			}
			if tc.queryToken != "" {
				query := request.URL.Query()
				query.Set("token", tc.queryToken)
				request.URL.RawQuery = query.Encode()
			}
			response := httptest.NewRecorder()
			withDebug.router.ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Errorf("debug error route status = %d, want %d", response.Code, tc.wantStatus)
			}
		})
	}
	for _, path := range []string{"/api/v1/debug/config", "/api/debug/config"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
		response := httptest.NewRecorder()
		withDebug.router.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("non-canonical debug route %s status = %d, want 404", path, response.Code)
		}
	}
}

func TestDebugDiagnosticSettingsAreGatedByDebugFlag(t *testing.T) {
	previous := appmode.DebugEnabled()
	t.Cleanup(func() { appmode.SetDebugEnabled(previous) })
	appmode.SetDebugEnabled(true)
	cfg := config.DefaultConfig()
	cfg.Server.Token = "adm_debug_settings_test"
	cfg.Server.Debug.Pprof = false
	cfg.Server.Debug.RuntimeEndpoints = false
	s := newTestServerWithConfig(t, cfg)
	for _, path := range []string{"/debug/pprof", "/debug/vars", "/debug/memory", "/debug/goroutines"} {
		if got := doRequest(s, http.MethodGet, path, nil).Code; got != http.StatusNotFound {
			t.Errorf("disabled diagnostic endpoint %s status = %d, want 404", path, got)
		}
	}
}

func TestDebugLogRedactsSensitiveRequestFields(t *testing.T) {
	for _, test := range []struct {
		name        string
		contentType string
		body        string
		want        string
		secret      string
	}{
		{
			name:        "JSON",
			contentType: "application/json",
			body:        `{"name":"Test","access_token":"hidden","nested":{"apiKey":"also-hidden"}}`,
			want:        `"name":"Test"`,
			secret:      "hidden",
		},
		{
			name:        "form",
			contentType: "application/x-www-form-urlencoded",
			body:        "name=Test&password=hidden",
			want:        "name=Test",
			secret:      "hidden",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := sanitizeDebugBody([]byte(test.body), test.contentType)
			if !strings.Contains(got, test.want) {
				t.Errorf("sanitized body %q does not contain %q", got, test.want)
			}
			decoded, _ := url.QueryUnescape(got)
			if strings.Contains(decoded, test.secret) || !strings.Contains(decoded, "[redacted]") {
				t.Errorf("sanitized body leaked sensitive value: %q", got)
			}
		})
	}
	got := sanitizeDebugURL("https://example.test/report?security_id=visible&access_token=hidden")
	decoded, _ := url.QueryUnescape(got)
	if strings.Contains(decoded, "hidden") || !strings.Contains(decoded, "[redacted]") {
		t.Errorf("sanitized URL = %q, sensitive value was not redacted", got)
	}
}

func TestServerRootRedirectsToAbout(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/server", nil)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /server status = %d, want 301", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/server/about" {
		t.Errorf("GET /server Location = %q, want /server/about", got)
	}
}

func TestBuildStampCookieAndVersionPurge(t *testing.T) {
	s := newTestServer(t)
	firstRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	firstRequest.Header.Set("Accept", "text/html")
	firstResponse := httptest.NewRecorder()
	s.router.ServeHTTP(firstResponse, firstRequest)
	if firstResponse.Code != http.StatusOK || firstResponse.Header().Get("Clear-Site-Data") != "" {
		t.Fatalf("first HTML response status=%d Clear-Site-Data=%q", firstResponse.Code, firstResponse.Header().Get("Clear-Site-Data"))
	}
	if firstResponse.Header().Get("Cache-Control") != "no-store" || firstResponse.Header().Get("ETag") != `"test-version-abc123"` {
		t.Fatalf("HTML cache headers = %v", firstResponse.Header())
	}
	var buildCookie *http.Cookie
	for _, cookie := range firstResponse.Result().Cookies() {
		if cookie.Name == buildCookieName {
			buildCookie = cookie
		}
	}
	if buildCookie == nil || buildCookie.Value != "test-version-abc123" || buildCookie.Path != "/" || buildCookie.MaxAge != 31536000 || !buildCookie.Secure || buildCookie.HttpOnly || buildCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("build stamp cookie = %+v", buildCookie)
	}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.AddCookie(&http.Cookie{Name: buildCookieName, Value: "old-build"})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if got := response.Header().Get("Clear-Site-Data"); got != `"cache", "storage"` {
		t.Fatalf("stale top-level navigation Clear-Site-Data = %q", got)
	}

	for _, headers := range []map[string]string{
		{"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Mode": "navigate"},
		{"Sec-Fetch-Dest": "empty", "Sec-Fetch-Mode": "cors"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		request.AddCookie(&http.Cookie{Name: buildCookieName, Value: "old-build"})
		response := httptest.NewRecorder()
		s.router.ServeHTTP(response, request)
		if got := response.Header().Get("Clear-Site-Data"); got != "" {
			t.Errorf("non-document request %v Clear-Site-Data = %q", headers, got)
		}
	}
}

func TestStaticAssetCacheRequiresMatchingBuildStamp(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/static/css/public.css", nil)
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-cache" || response.Header().Get("ETag") == "" {
		t.Fatalf("unstamped static response status=%d headers=%v", response.Code, response.Header())
	}

	stampedURL := "/static/css/public.css?v=" + s.assetStamp()
	request = httptest.NewRequest(http.MethodGet, stampedURL, nil)
	response = httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("stamped static response status=%d cache-control=%q", response.Code, response.Header().Get("Cache-Control"))
	}

	request = httptest.NewRequest(http.MethodGet, stampedURL, nil)
	request.Header.Set("If-None-Match", response.Header().Get("ETag"))
	conditional := httptest.NewRecorder()
	s.router.ServeHTTP(conditional, request)
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("matching static ETag status=%d, want 304", conditional.Code)
	}
}

func TestNotificationStylesheetReflectsConfiguredDurations(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Notifications.WebUI.Duration = 3
	cfg.Server.Notifications.WebUI.WarningDuration = 5
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/static/css/notifications.css?duration=3&warning_duration=5&v="+s.assetStamp(), nil)
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("notification stylesheet status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	for _, rule := range []string{"--toast-duration:3s", "--toast-duration-warning:5s"} {
		if !strings.Contains(response.Body.String(), rule) {
			t.Errorf("notification stylesheet is missing %q: %s", rule, response.Body.String())
		}
	}
}

func TestSecFetchValidationRejectsCrossSiteFrontendWritesOnly(t *testing.T) {
	s := newTestServer(t)

	frontend := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(""))
	frontend.Header.Set("Sec-Fetch-Site", "cross-site")
	frontendResponse := httptest.NewRecorder()
	s.router.ServeHTTP(frontendResponse, frontend)
	if frontendResponse.Code != http.StatusForbidden {
		t.Fatalf("cross-site frontend write status = %d, want %d", frontendResponse.Code, http.StatusForbidden)
	}

	page := doRequest(s, http.MethodGet, "/", nil)
	var token string
	for _, cookie := range page.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			token = cookie.Value
		}
	}
	if token == "" {
		t.Fatal("page did not set CSRF token for legacy browser")
	}
	legacy := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader("theme=light&csrf_token="+url.QueryEscape(token)))
	legacy.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	legacy.Header.Set("Accept", "text/html")
	legacy.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	legacy.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	legacyResponse := httptest.NewRecorder()
	s.router.ServeHTTP(legacyResponse, legacy)
	if legacyResponse.Code == http.StatusForbidden {
		t.Fatalf("missing Sec-Fetch headers were rejected: status=%d", legacyResponse.Code)
	}

	apiRequest := httptest.NewRequest(http.MethodPost, "/api/v1/coordinates", strings.NewReader(""))
	apiRequest.Header.Set("Sec-Fetch-Site", "cross-site")
	apiResponse := httptest.NewRecorder()
	s.router.ServeHTTP(apiResponse, apiRequest)
	if apiResponse.Code == http.StatusForbidden {
		t.Fatalf("API request was rejected by frontend Sec-Fetch validation: status=%d", apiResponse.Code)
	}
}

func TestGPCPrivacyNoticeIsAvailableOnPreferencesPage(t *testing.T) {
	s := newTestServer(t)
	s.config.Web.Headers.HonorSecGPC = true
	request := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Sec-GPC", "1")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "privacy_signal") && !strings.Contains(response.Body.String(), "Global Privacy Control") {
		t.Fatalf("preferences page did not render the privacy signal notice: status=%d", response.Code)
	}
}

func TestPreferencesRequireDoubleSubmitCSRF(t *testing.T) {
	s := newTestServer(t)
	page := doRequest(s, http.MethodGet, "/", nil)
	var token string
	for _, cookie := range page.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			token = cookie.Value
			if cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != 30*24*60*60 {
				t.Errorf("csrf cookie attributes = %+v", cookie)
			}
		}
	}
	if token == "" {
		t.Fatal("page did not set csrf_token cookie")
	}
	bad := doRequest(s, http.MethodPost, "/server/preferences", []byte("theme=light"))
	if bad.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF token status = %d, want 403", bad.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader("theme=light&csrf_token="+token))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	req.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	accepted := httptest.NewRecorder()
	s.router.ServeHTTP(accepted, req)
	if accepted.Code != http.StatusSeeOther {
		t.Fatalf("POST with CSRF token status = %d, want 303", accepted.Code)
	}
	for _, cookie := range accepted.Result().Cookies() {
		if cookie.Name == "theme" && cookie.Value == "light" && cookie.HttpOnly {
			return
		}
	}
	t.Fatal("successful preference write did not set an HttpOnly theme cookie")
}

func TestPreferencesSaveIgnoresSyncCode(t *testing.T) {
	s := newTestServer(t)
	token := testCSRFToken(t, s, "")
	form := url.Values{"csrf_token": {token}, "code": {base64.RawURLEncoding.EncodeToString([]byte("theme=light&lang=fr"))}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("POST preferences with sync code status=%d, want 303", response.Code)
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Errorf("POST /server/preferences applied sync code by setting %q=%q", cookie.Name, cookie.Value)
		}
	}
}

func TestPreferencesAPIMirrorDoesNotRequireCSRF(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light","lang":"fr"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	var response struct {
		OK   bool `json:"ok"`
		Data struct {
			Theme string `json:"theme"`
			Lang  string `json:"lang"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode API preferences response: %v", err)
	}
	if rec.Code != http.StatusOK || !response.OK || response.Data.Theme != "light" || response.Data.Lang != "fr" {
		t.Fatalf("POST API preferences status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestPreferencesAPIMirrorRequiresPreferenceConsent(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light","lang":"fr"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	var response struct {
		Data struct {
			Applied         []string `json:"applied"`
			Ignored         []string `json:"ignored"`
			ConsentRequired bool     `json:"consent_required"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode API preferences response (status %d, body %q): %v", rec.Code, rec.Body.String(), err)
	}
	if rec.Code != http.StatusOK || len(response.Data.Applied) != 0 || len(response.Data.Ignored) != 2 || !response.Data.ConsentRequired {
		t.Fatalf("preference consent response status=%d body=%q", rec.Code, rec.Body.String())
	}
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Errorf("preference cookie written without consent: %s", cookie.Name)
		}
	}
}

func TestPreferenceSyncExportsAndImports(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/sync", nil)
	request.Header.Set("Accept", "application/json")
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(&http.Cookie{Name: "lang", Value: "fr"})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	export := httptest.NewRecorder()
	s.router.ServeHTTP(export, request)
	var exported struct {
		Data struct {
			URL  string `json:"url"`
			Code string `json:"code"`
		} `json:"data"`
	}
	if export.Code != http.StatusOK || json.Unmarshal(export.Body.Bytes(), &exported) != nil {
		t.Fatalf("sync export status=%d body=%q", export.Code, export.Body.String())
	}
	if !strings.Contains(exported.Data.URL, "lang=fr") || string(mustBase64URLDecode(t, exported.Data.Code)) != "lang=fr&theme=light" {
		t.Fatalf("unexpected sync export: %+v", exported.Data)
	}
	padded := base64.URLEncoding.EncodeToString([]byte("lang=fr&theme=light"))
	importRequest := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/sync/import?code="+padded+"&theme=dark&lang=de-DE", nil)
	importRequest.Header.Set("Accept", "application/json")
	importRequest.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	imported := httptest.NewRecorder()
	s.router.ServeHTTP(imported, importRequest)
	var result struct {
		Data struct {
			Theme   string   `json:"theme"`
			Lang    string   `json:"lang"`
			Applied []string `json:"applied"`
		} `json:"data"`
	}
	if imported.Code != http.StatusOK || json.Unmarshal(imported.Body.Bytes(), &result) != nil {
		t.Fatalf("sync import status=%d body=%q", imported.Code, imported.Body.String())
	}
	if result.Data.Theme != "dark" || result.Data.Lang != "de" || len(result.Data.Applied) != 2 {
		t.Fatalf("direct values did not override code values: %+v", result.Data)
	}
	preferences := make(map[string]bool)
	for _, cookie := range imported.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			preferences[cookie.Name] = cookie.HttpOnly
		}
	}
	if !preferences["theme"] || !preferences["lang"] {
		t.Fatalf("sync import preference cookie visibility = %+v, want both HttpOnly", preferences)
	}
}

func TestPreferencesConsentAndReset(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Privacy.Data.Sold = true
	s := newTestServerWithConfig(t, cfg)
	token := testCSRFToken(t, s, "")
	values := url.Values{"csrf_token": {token}, "consent_form": {"1"}, "consent_preferences": {"on"}, "ccpa_opt_out": {"on"}}
	req := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save consent status=%d body=%q", rec.Code, rec.Body.String())
	}
	var consentOK, ccpaOK bool
	for _, cookie := range rec.Result().Cookies() {
		switch cookie.Name {
		case "cookie_consent":
			var got map[string]interface{}
			decoded, err := url.QueryUnescape(cookie.Value)
			if err == nil && json.Unmarshal([]byte(decoded), &got) == nil && got["essential"] == true && got["preferences"] == true && got["analytics"] == false {
				consentOK = true
			}
		case "ccpa_opt_out":
			ccpaOK = cookie.Value == "true"
		}
	}
	if !consentOK || !ccpaOK {
		t.Fatalf("consent cookies missing or invalid: %+v", rec.Result().Cookies())
	}
	resetToken := testCSRFToken(t, s, "preserve-owner")
	reset := url.Values{"csrf_token": {resetToken}, "action": {"reset"}}
	resetRequest := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(reset.Encode()))
	resetRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resetRequest.AddCookie(&http.Cookie{Name: csrfCookieName, Value: resetToken})
	resetRequest.AddCookie(&http.Cookie{Name: "countries_pref_sort", Value: "name"})
	resetRequest.AddCookie(&http.Cookie{Name: "dismissed_announcements", Value: "maintenance"})
	resetRequest.AddCookie(&http.Cookie{Name: "session_token", Value: "preserve-session"})
	resetRequest.AddCookie(&http.Cookie{Name: ownerTokenCookieName, Value: "preserve-owner"})
	resetResponse := httptest.NewRecorder()
	s.router.ServeHTTP(resetResponse, resetRequest)
	if resetResponse.Code != http.StatusSeeOther || resetResponse.Header().Get("Clear-Site-Data") != `"storage"` {
		t.Fatalf("reset status=%d Clear-Site-Data=%q", resetResponse.Code, resetResponse.Header().Get("Clear-Site-Data"))
	}
	deleted := make(map[string]bool)
	for _, cookie := range resetResponse.Result().Cookies() {
		if cookie.MaxAge < 0 && cookie.Path == "/" {
			deleted[cookie.Name] = true
		}
		if cookie.Name == csrfCookieName || cookie.Name == ownerTokenCookieName || cookie.Name == "session_token" {
			t.Errorf("reset unexpectedly changed credential cookie %q", cookie.Name)
		}
	}
	for _, name := range []string{"theme", "lang", "cookie_consent", "ccpa_opt_out", "countries_build", "countries_pref_sort", "dismissed_announcements"} {
		if !deleted[name] {
			t.Errorf("reset did not expire %q with Max-Age=0", name)
		}
	}
}

func TestDisabledCookieCategoriesAreHiddenIgnoredAndEffectivelyOff(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Privacy.Cookies.Preferences.Enabled = false
	cfg.Server.Privacy.Cookies.Analytics.Enabled = false
	s := newTestServerWithConfig(t, cfg)
	consentValue := url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)
	pageRequest := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	pageRequest.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consentValue})
	pageRequest.AddCookie(&http.Cookie{Name: "lang", Value: "de"})
	pageRequest.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	pageRequest.Header.Set("Accept-Language", "fr")
	pageResponse := httptest.NewRecorder()
	s.router.ServeHTTP(pageResponse, pageRequest)
	if pageResponse.Code != http.StatusOK {
		t.Fatalf("preferences page status=%d body=%q", pageResponse.Code, pageResponse.Body.String())
	}
	for _, hiddenControl := range []string{`name="consent_preferences"`, `name="consent_analytics"`} {
		if strings.Contains(pageResponse.Body.String(), hiddenControl) {
			t.Errorf("disabled category control %q is visible", hiddenControl)
		}
	}
	if s.preferencesConsentAccepted(pageRequest) || s.preferencesConsentRequired(pageRequest) {
		t.Fatal("disabled preference category was accepted or required based on stored consent")
	}
	if language := s.languageForRequest(httptest.NewRecorder(), pageRequest); language != "fr" {
		t.Fatalf("disabled preference category used stored language %q, want Accept-Language fr", language)
	}
	if theme := s.themeForRequest(pageRequest); theme != cfg.WebUI.Theme {
		t.Fatalf("disabled preference category used stored theme %q, want configured theme %q", theme, cfg.WebUI.Theme)
	}

	token := testCSRFToken(t, s, "")
	form := url.Values{
		"csrf_token": {token}, "consent_form": {"1"}, "theme": {"light"}, "lang": {"en"},
		"consent_preferences": {"on"}, "consent_analytics": {"on"},
	}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consentValue})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("save disabled categories status=%d body=%q", response.Code, response.Body.String())
	}
	var consentFound bool
	for _, cookie := range response.Result().Cookies() {
		switch cookie.Name {
		case "theme", "lang":
			t.Errorf("disabled preference category persisted %s cookie", cookie.Name)
		case "cookie_consent":
			var saved storedCookieConsent
			decoded, err := url.PathUnescape(cookie.Value)
			if err != nil || json.Unmarshal([]byte(decoded), &saved) != nil {
				t.Fatalf("decode saved consent cookie %q", cookie.Value)
			}
			consentFound = true
			if !saved.Preferences || saved.Analytics {
				t.Errorf("disabled categories overwrote stored choices: %+v", saved)
			}
		}
	}
	if !consentFound {
		t.Fatal("preferences save did not preserve the cookie consent choice")
	}
}

func TestConsentBannerAndSubmission(t *testing.T) {
	s := newTestServer(t)
	pageRequest := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	pageRequest.Header.Set("Accept", "text/html")
	page := httptest.NewRecorder()
	s.router.ServeHTTP(page, pageRequest)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/server/consent"`) || !strings.Contains(page.Body.String(), `name="choice" value="decline"`) {
		t.Fatalf("first visit did not render the consent banner: status=%d", page.Code)
	}
	var token string
	for _, cookie := range page.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			token = cookie.Value
		}
	}
	if token == "" {
		t.Fatal("page did not issue a CSRF token")
	}
	form := url.Values{"csrf_token": {token}, "choice": {"decline"}, "redirect": {"/server/about"}}
	request := httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/server/about" {
		t.Fatalf("consent POST status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	var consent string
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "cookie_consent" {
			consent = cookie.Value
		}
	}
	if consent == "" {
		t.Fatal("consent POST did not set cookie")
	}
	pageRequest = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	pageRequest.Header.Set("Accept", "text/html")
	pageRequest.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	page = httptest.NewRecorder()
	s.router.ServeHTTP(page, pageRequest)
	if strings.Contains(page.Body.String(), `action="/server/consent"`) {
		t.Fatal("consent banner remained after a valid choice")
	}
}

func TestConsentWithdrawalClearSiteData(t *testing.T) {
	s := newTestServer(t)
	token := testCSRFToken(t, s, "")
	consent := url.QueryEscape(`{"essential":true,"preferences":true,"analytics":true,"timestamp":1}`)
	form := url.Values{"csrf_token": {token}, "choice": {"decline"}, "redirect": {"/server/preferences"}}
	request := httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Clear-Site-Data") != `"cache", "storage"` {
		t.Fatalf("withdrawal status=%d Clear-Site-Data=%q", response.Code, response.Header().Get("Clear-Site-Data"))
	}

	cfg := config.DefaultConfig()
	cfg.Web.Headers.ClearSiteData.OnConsentWithdrawal = false
	disabled := newTestServerWithConfig(t, cfg)
	request = httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	response = httptest.NewRecorder()
	disabled.router.ServeHTTP(response, request)
	if got := response.Header().Get("Clear-Site-Data"); got != "" {
		t.Fatalf("disabled consent withdrawal emitted Clear-Site-Data %q", got)
	}
}

func TestAutomaticLanguageSelectionClearsOverride(t *testing.T) {
	s := newTestServer(t)
	token := testCSRFToken(t, s, "")
	form := url.Values{"csrf_token": {token}, "lang": {"auto"}, "redirect": {"/server/preferences"}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/" {
		t.Fatalf("automatic language save status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "lang" && cookie.MaxAge < 0 {
			return
		}
	}
	t.Fatal("automatic language choice did not expire the language cookie")
}

func TestPreferenceRedirectValidation(t *testing.T) {
	s := newTestServer(t)
	for _, target := range []string{"//evil.example", "/\\evil", "https://evil.example/path", "/server/preferences/sync/import"} {
		if isLocalReturnPath(target) {
			t.Errorf("isLocalReturnPath(%q) = true, want false", target)
		}
	}
	for _, target := range []string{"/\r\nLocation: https://evil.example", "/server/preferences?x=1\r\n"} {
		if isLocalReturnPath(target) {
			t.Errorf("isLocalReturnPath accepted CR/LF target %q", target)
		}
	}
	if !isLocalReturnPath("/search?q=united") || !isLocalReturnPath("/server/preferences") || !isLocalReturnPath("/server/preferences/sync") {
		t.Error("isLocalReturnPath rejected a local relative target")
	}
	req := httptest.NewRequest(http.MethodPost, "http://countries.test/server/preferences", nil)
	req.Header.Set("Referer", "http://countries.test/search?q=united")
	if got := s.preferencesRedirect(req, "/"); got != "/search?q=united" {
		t.Errorf("same-origin Referer target = %q, want /search?q=united", got)
	}
	req.Header.Set("Referer", "http://evil.test/search")
	if got := s.preferencesRedirect(req, "/"); got != "/" {
		t.Errorf("cross-origin Referer target = %q, want /", got)
	}
}

func mustBase64URLDecode(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestPrivacyBuiltInContentIsLocalized(t *testing.T) {
	s := newTestServer(t)
	privacy := s.config.Server.Privacy.BuiltInContent("es")
	if !strings.Contains(privacy.DataCollection, "Recopilamos únicamente") || !strings.Contains(privacy.DataUsage, "Sus datos se utilizan") || !strings.Contains(privacy.DataSecurity, "Cómo protegemos") {
		t.Fatalf("Spanish privacy content was not selected: %+v", privacy)
	}
}

func TestPrivacyAPIMirrorsLocalizedLegalContent(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/privacy", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", "fr")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	var envelope struct {
		Data struct {
			Content map[string]string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode privacy API response: %v; body=%q", err, response.Body.String())
	}
	if response.Code != http.StatusOK || !strings.Contains(envelope.Data.Content["data_collection"], "Nous recueillons") || !strings.Contains(envelope.Data.Content["data_usage"], "Vos données sont utilisées") || !strings.Contains(envelope.Data.Content["data_security"], "Comment nous protégeons") {
		t.Fatalf("French privacy API content mismatch: status=%d content=%+v", response.Code, envelope.Data.Content)
	}
}

func TestAboutAndHelpPagesDescribeProjectFeatures(t *testing.T) {
	s := newTestServer(t)
	about := s.infoForPath("/server/about")
	help := s.infoForPath("/server/help")
	var aboutText, helpText strings.Builder
	for _, section := range about.Sections {
		aboutText.WriteString(section.Title + " " + section.Text + " " + strings.Join(section.Bullets, " ") + " ")
	}
	for _, section := range help.Sections {
		helpText.WriteString(section.Title + " " + section.Text + " " + strings.Join(section.Bullets, " ") + " ")
	}
	for _, term := range []string{"ODbL", "CC BY 4.0", "World Bank", "GraphQL", "countries-cli"} {
		if !strings.Contains(aboutText.String(), term) {
			t.Errorf("about page does not include %q", term)
		}
	}
	for _, term := range []string{"/countries/search?q=united", "/coordinates?lat=40.7&lon=-74.0", "countries-cli", "Retry-After"} {
		if !strings.Contains(helpText.String(), term) {
			t.Errorf("help page does not include %q", term)
		}
	}
	helpAPI := doRequest(s, http.MethodGet, "/api/v1/server/help", nil)
	var helpEnvelope struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(helpAPI.Body.Bytes(), &helpEnvelope); err != nil {
		t.Fatalf("decode built-in help API response: %v", err)
	}
	if helpAPI.Code != http.StatusOK || !strings.Contains(helpEnvelope.Data.Content, "Find countries") {
		t.Fatalf("built-in help API content is missing project guidance: status=%d content=%q", helpAPI.Code, helpEnvelope.Data.Content)
	}
}

func TestHelpPageUsesConfiguredMarkdownAndAPIContract(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Pages.Help.Content = "# Operator guidance\n\nRead the [MCP guide](/server/help/mcp)."
	s := newTestServerWithConfig(t, cfg)

	page := doRequest(s, http.MethodGet, "/server/help", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `id="help-configured-content"`) || !strings.Contains(page.Body.String(), "Operator guidance") || strings.Contains(page.Body.String(), `id="help-search"`) {
		t.Fatalf("configured help page did not replace built-in sections: status=%d body=%q", page.Code, page.Body.String())
	}

	apiResponse := doRequest(s, http.MethodGet, "/api/v1/server/help", nil)
	if apiResponse.Code != http.StatusOK {
		t.Fatalf("help API status = %d, want 200", apiResponse.Code)
	}
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(apiResponse.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode help API response: %v; body=%q", err, apiResponse.Body.String())
	}
	if len(envelope.Data) != 4 {
		t.Fatalf("help API data has %d fields, want title, content, format and pages", len(envelope.Data))
	}
	var content, format string
	if err := json.Unmarshal(envelope.Data["content"], &content); err != nil {
		t.Fatalf("decode help API content: %v", err)
	}
	if err := json.Unmarshal(envelope.Data["format"], &format); err != nil {
		t.Fatalf("decode help API format: %v", err)
	}
	if content != cfg.Server.Pages.Help.Content || format != "markdown" {
		t.Fatalf("help API content/format = %q/%q, want configured Markdown/%q", content, format, "markdown")
	}
	var pages []map[string]json.RawMessage
	if err := json.Unmarshal(envelope.Data["pages"], &pages); err != nil {
		t.Fatalf("decode registered help pages: %v", err)
	}
	for index, registeredPage := range pages {
		if len(registeredPage) != 2 || registeredPage["title"] == nil || registeredPage["path"] == nil {
			t.Errorf("help page %d has fields %v, want exactly title and path", index, registeredPage)
		}
	}
}

func TestHelpContentMapUsesRequestLanguageAndFallbackOrder(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Pages.Help.Content = map[string]any{
		"fr":      "## Bonjour",
		"default": "## Default language content",
		"en":      "## English",
	}
	s := newTestServerWithConfig(t, cfg)
	for _, tc := range []struct {
		language string
		want     string
	}{
		{language: "fr", want: "## Bonjour"},
		{language: "es", want: "## Default language content"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/server/help?lang="+tc.language, nil)
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		s.router.ServeHTTP(response, request)
		var envelope struct {
			Data struct {
				Content string `json:"content"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode %s help response: %v", tc.language, err)
		}
		if response.Code != http.StatusOK || envelope.Data.Content != tc.want {
			t.Errorf("%s help content = %q, status=%d; want %q", tc.language, envelope.Data.Content, response.Code, tc.want)
		}
	}

	cfg.Server.Pages.Help.Content = map[string]any{"zh": "## Chinese override", "de": "## German override"}
	s = newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/help?lang=en", nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	var envelope struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode built-in fallback help response: %v", err)
	}
	if response.Code != http.StatusOK || !strings.Contains(envelope.Data.Content, "Find countries") || strings.Contains(envelope.Data.Content, "override") {
		t.Fatalf("help content without language/default fallback = %q, status=%d; want built-in English help", envelope.Data.Content, response.Code)
	}
}

func TestDPOPageAndAPIFallbackContact(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Contact.General.Email = "privacy@example.test"
	s := newTestServerWithConfig(t, cfg)
	page := doRequest(s, http.MethodGet, "/server/dpo", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "privacy@example.test") || !strings.Contains(page.Body.String(), "/server/privacy") {
		t.Fatalf("DPO page status=%d body=%q", page.Code, page.Body.String())
	}
	apiResponse := doRequest(s, http.MethodGet, "/api/v1/server/dpo", nil)
	var body struct {
		OK   bool `json:"ok"`
		Data struct {
			Name       string `json:"name"`
			Email      string `json:"email"`
			PrivacyURL string `json:"privacy_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(apiResponse.Body.Bytes(), &body); err != nil {
		t.Fatalf("DPO API returned invalid JSON: %v", err)
	}
	if apiResponse.Code != http.StatusOK || !body.OK || body.Data.Email != "privacy@example.test" || !strings.HasSuffix(body.Data.PrivacyURL, "/server/privacy") {
		t.Errorf("DPO API response status=%d body=%+v", apiResponse.Code, body)
	}
}

func TestContactChooserAndTypeSpecificFields(t *testing.T) {
	s := newTestServer(t)
	chooser := doRequest(s, http.MethodGet, "/server/contact", nil)
	mainStart, mainEnd := strings.Index(chooser.Body.String(), "<main"), strings.Index(chooser.Body.String(), "</main>")
	if chooser.Code != http.StatusOK || mainStart < 0 || mainEnd < mainStart || strings.Contains(chooser.Body.String()[mainStart:mainEnd], `<input`) || strings.Contains(chooser.Body.String()[mainStart:mainEnd], `<form`) || !strings.Contains(chooser.Body.String(), `name="robots" content="noindex, nofollow"`) {
		t.Fatalf("contact chooser status=%d body=%q", chooser.Code, chooser.Body.String())
	}
	for _, typ := range []string{"abuse", "dmca", "privacy"} {
		page := doRequest(s, http.MethodGet, "/server/contact?type="+typ, nil)
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `name="type" value="`+typ+`"`) {
			t.Errorf("contact type %s status=%d body=%q", typ, page.Code, page.Body.String())
		}
		for other, field := range map[string]string{"abuse": `name="reason"`, "dmca": `name="signature"`, "privacy": `name="request_kind"`} {
			if other != typ && strings.Contains(page.Body.String(), field) {
				t.Errorf("%s form unexpectedly contains %s", typ, field)
			}
		}
	}
}

func TestContactShapeAcceptsRequiredTypeField(t *testing.T) {
	form := url.Values{
		"type":         {"abuse"},
		"name":         {"Reporter"},
		"email":        {"reporter@example.test"},
		"reported_url": {"https://countries.example.test/country/US"},
		"reason":       {"terms_violation"},
		"subject":      {"Report"},
		"message":      {"Details"},
		"step":         {"submit"},
		"form_token":   {"issued.nonce.signature"},
	}
	req := httptest.NewRequest(http.MethodPost, "/server/contact", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	if !validContactShape(req, "abuse", false) {
		t.Fatal("valid abuse submission with required type field was rejected")
	}
}

func TestSecurityReportStatusTokenCanBeUsedOncePerDay(t *testing.T) {
	s := newTestServer(t)
	db, err := database.Open(filepath.Join(testutil.TempDir(t), "security-report.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close security report database: %v", err)
		}
	})
	s.db = db
	token := "one-time-researcher-token"
	hash := sha256.Sum256([]byte(token))
	_, err = db.Exec(`INSERT INTO security_reports(tracking_id,id_window,severity,component,body_enc,body_alg,token_hash) VALUES(?,?,?,?,?,?,?)`, "sec_0123456789abcdef", time.Now().Unix()/172800, "high", "api", []byte("encrypted"), "aes-256-gcm", hex.EncodeToString(hash[:]))
	if err != nil {
		t.Fatal(err)
	}
	path := "/server/security/report/sec_0123456789abcdef?token=" + url.QueryEscape(token)
	head := doRequest(s, http.MethodHead, path, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("HEAD status visit status=%d headers=%v body=%q", head.Code, head.Header(), head.Body.String())
	}
	var lastUsed sql.NullString
	if err := db.QueryRow(`SELECT token_last_used FROM security_reports WHERE tracking_id=?`, "sec_0123456789abcdef").Scan(&lastUsed); err != nil || lastUsed.Valid {
		t.Fatalf("token_last_used after HEAD = %v, %v; want NULL", lastUsed, err)
	}
	first := doRequest(s, http.MethodGet, path, nil)
	if first.Code != http.StatusOK || first.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("first status visit status=%d headers=%v body=%q", first.Code, first.Header(), first.Body.String())
	}
	second := doRequest(s, http.MethodGet, path, nil)
	if second.Code != http.StatusNotFound {
		t.Fatalf("same-day token reuse status=%d, want 404", second.Code)
	}
	if _, err := db.Exec(`UPDATE security_reports SET token_last_used=? WHERE tracking_id=?`, time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"), "sec_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	third := doRequest(s, http.MethodGet, path, nil)
	if third.Code != http.StatusOK {
		t.Fatalf("next-day token use status=%d, want 200 body=%q", third.Code, third.Body.String())
	}
}

func TestSecurityIDWindowReturnsValidatedWindowWithoutStoringIdentifier(t *testing.T) {
	key := []byte("test contact signing key")
	now := time.Unix(3456789000, 0).UTC()
	current := now.Unix() / 172800
	for _, window := range []int64{current, current - 1} {
		got, ok := securityIDWindow(key, securityIDFor(key, window), now)
		if !ok || got != window {
			t.Errorf("securityIDWindow(current=%d) = (%d, %v), want (%d, true)", window, got, ok, window)
		}
	}
	if _, ok := securityIDWindow(key, securityIDFor(key, current-2), now); ok {
		t.Fatal("securityIDWindow accepted an expired identifier")
	}
}

func TestSecurityHeadersAndReportEndpoint(t *testing.T) {
	s := newTestServer(t)
	record := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	s.router.ServeHTTP(record, req)
	for name, want := range map[string]string{
		"X-Content-Type-Options":            "nosniff",
		"X-Frame-Options":                   "SAMEORIGIN",
		"Referrer-Policy":                   "strict-origin-when-cross-origin",
		"X-Permitted-Cross-Domain-Policies": "none",
		"Origin-Agent-Cluster":              "?1",
	} {
		if got := record.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	permissionsPolicy := record.Header().Get("Permissions-Policy")
	for _, unsupported := range []string{"attribution-reporting", "browsing-topics", "ambient-light-sensor", "battery", "web-share", "interest-cohort"} {
		if strings.Contains(permissionsPolicy, unsupported) {
			t.Errorf("Permissions-Policy contains unsupported feature %q: %q", unsupported, permissionsPolicy)
		}
	}
	if !strings.Contains(record.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Errorf("CSP does not disallow inline scripts: %q", record.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(record.Header().Get("Content-Security-Policy"), "font-src 'self' data: https:") {
		t.Errorf("CSP does not allow the vendored GraphiQL data fonts: %q", record.Header().Get("Content-Security-Policy"))
	}
	if got := record.Header().Get("Reporting-Endpoints"); !strings.Contains(got, "default=") || !strings.Contains(got, "nel=") {
		t.Errorf("Reporting-Endpoints = %q, want default and NEL endpoints", got)
	}
	if got := record.Header().Get("Report-To"); !strings.Contains(got, `"group":"default"`) || !strings.Contains(got, `"group":"nel"`) {
		t.Errorf("Report-To = %q, want default and NEL groups", got)
	}
	if got := record.Header().Get("NEL"); !strings.Contains(got, `"report_to":"nel"`) {
		t.Errorf("NEL = %q, want report_to nel", got)
	}
	if record.Header().Get("X-Request-ID") == "" {
		t.Error("response is missing X-Request-ID")
	}

	report := httptest.NewRecorder()
	reportRequest := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/csp", strings.NewReader(`{"csp-report":{}}`))
	reportRequest.Header.Set("Content-Type", "application/csp-report")
	s.router.ServeHTTP(report, reportRequest)
	if report.Code != http.StatusNoContent {
		t.Errorf("CSP report status = %d, want 204", report.Code)
	}
}

func TestRateLimitMiddlewareOnPublicAPI(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Limit.Read.Requests = 1
	cfg.Limit.Read.Window = 60
	cfg.Limit.GlobalBurst = 10
	s := newTestServerWithConfig(t, cfg)
	first := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	first.RemoteAddr = "203.0.113.8:1234"
	firstResult := httptest.NewRecorder()
	s.router.ServeHTTP(firstResult, first)
	if firstResult.Code != http.StatusOK {
		t.Fatalf("first API request status = %d, want 200", firstResult.Code)
	}
	second := httptest.NewRequest(http.MethodGet, "/api/v1/countries", nil)
	second.RemoteAddr = first.RemoteAddr
	secondResult := httptest.NewRecorder()
	s.router.ServeHTTP(secondResult, second)
	if secondResult.Code != http.StatusTooManyRequests || secondResult.Header().Get("Retry-After") == "" {
		t.Fatalf("limited request returned status %d and Retry-After %q", secondResult.Code, secondResult.Header().Get("Retry-After"))
	}
}

func TestBrowserReportCountValidatesSupportedShapes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route string
		body  string
		count int
		valid bool
	}{
		{"legacy csp", "csp", `{"csp-report":{"blocked-uri":"https://private.example/path"}}`, 1, true},
		{"empty csp", "csp", `{"csp-report":{}}`, 0, false},
		{"default reports", "default", `[{"type":"deprecation","body":{}}]`, 1, true},
		{"malformed json", "default", `{`, 0, false},
		{"wrong shape", "default", `{"type":"deprecation"}`, 0, false},
		{"empty array", "nel", `[]`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, valid := browserReportCount(tc.route, []byte(tc.body))
			if count != tc.count || valid != tc.valid {
				t.Fatalf("browserReportCount() = (%d, %t), want (%d, %t)", count, valid, tc.count, tc.valid)
			}
		})
	}
}

func TestHandleGetCountries(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/api/v1/countries", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got struct {
		OK   bool `json:"ok"`
		Data []struct {
			CCA2 string `json:"cca2"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON body: %v", err)
	}
	if !got.OK || len(got.Data) != 2 {
		t.Errorf("got %+v, want ok=true and two country results", got)
	}
	page := doRequest(s, http.MethodGet, "/api/v1/countries?page=2&limit=1", nil)
	var pageBody struct {
		OK   bool `json:"ok"`
		Data []struct {
			CCA2 string `json:"cca2"`
		} `json:"data"`
		Pagination struct {
			Page  int `json:"page"`
			Limit int `json:"limit"`
			Total int `json:"total"`
			Pages int `json:"pages"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(page.Body.Bytes(), &pageBody); err != nil {
		t.Fatalf("invalid paginated JSON body: %v", err)
	}
	if page.Code != http.StatusOK || !pageBody.OK || pageBody.Pagination.Total != 2 || pageBody.Pagination.Page != 2 || pageBody.Pagination.Limit != 1 || pageBody.Pagination.Pages != 2 || len(pageBody.Data) != 1 {
		t.Errorf("paginated response = status %d, %+v", page.Code, pageBody)
	}
	filtered := doRequest(s, http.MethodGet, "/api/v1/countries?region=Europe", nil)
	if filtered.Code != http.StatusOK || !strings.Contains(filtered.Body.String(), "Testland") || strings.Contains(filtered.Body.String(), "Otherland") {
		t.Errorf("region-filtered response = status %d, body %s", filtered.Code, filtered.Body.String())
	}
	invalidPage := doRequest(s, http.MethodGet, "/api/v1/countries?page=0", nil)
	if invalidPage.Code != http.StatusBadRequest {
		t.Errorf("invalid page: status = %d, want 400", invalidPage.Code)
	}
}

func TestHandleSearchCountries(t *testing.T) {
	s := newTestServer(t)

	rec := doRequest(s, http.MethodGet, "/api/v1/countries/search?q=Test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Testland") {
		t.Errorf("body = %s, want it to contain Testland", rec.Body.String())
	}
	// Missing query parameter must 400.
	recMissing := doRequest(s, http.MethodGet, "/api/v1/countries/search", nil)
	if recMissing.Code != http.StatusBadRequest {
		t.Errorf("missing q: status = %d, want 400", recMissing.Code)
	}
}

func TestHandleGetCountryByCode(t *testing.T) {
	s := newTestServer(t)

	rec := doRequest(s, http.MethodGet, "/api/v1/countries/tl", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Testland") {
		t.Errorf("body = %s, want it to contain Testland", rec.Body.String())
	}
	for _, code := range []string{"TST", "001"} {
		result := doRequest(s, http.MethodGet, "/api/v1/countries/"+code, nil)
		if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "Testland") {
			t.Errorf("GET country by %q: status=%d body=%q", code, result.Code, result.Body.String())
		}
	}

	recNotFound := doRequest(s, http.MethodGet, "/api/v1/countries/zz", nil)
	if recNotFound.Code != http.StatusNotFound {
		t.Errorf("unknown code: status = %d, want 404", recNotFound.Code)
	}
}

func TestHandleFindNearestCountry(t *testing.T) {
	s := newTestServer(t)

	rec := doRequest(s, http.MethodGet, "/api/v1/coordinates?lat=10&lon=20", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Testland") {
		t.Errorf("body = %s, want nearest to be Testland", rec.Body.String())
	}

	recMissing := doRequest(s, http.MethodGet, "/api/v1/coordinates", nil)
	if recMissing.Code != http.StatusBadRequest {
		t.Errorf("missing lat/lon: status = %d, want 400", recMissing.Code)
	}

	recBad := doRequest(s, http.MethodGet, "/api/v1/coordinates?lat=x&lon=20", nil)
	if recBad.Code != http.StatusBadRequest {
		t.Errorf("invalid lat: status = %d, want 400", recBad.Code)
	}

	recBadLon := doRequest(s, http.MethodGet, "/api/v1/coordinates?lat=10&lon=x", nil)
	if recBadLon.Code != http.StatusBadRequest {
		t.Errorf("invalid lon: status = %d, want 400", recBadLon.Code)
	}
}

func TestHandleFindNearestCountryPost(t *testing.T) {
	s := newTestServer(t)

	body, _ := json.Marshal(map[string]float64{"lat": 30, "lon": 40})
	rec := doRequest(s, http.MethodPost, "/api/v1/coordinates", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Otherland") {
		t.Errorf("body = %s, want nearest to be Otherland", rec.Body.String())
	}

	recBadJSON := doRequest(s, http.MethodPost, "/api/v1/coordinates", []byte("not json"))
	if recBadJSON.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON body: status = %d, want 400", recBadJSON.Code)
	}
}

func TestHandleFindNearby(t *testing.T) {
	s := newTestServer(t)

	rec := doRequest(s, http.MethodGet, "/api/v1/nearby?lat=10&lon=20&radius=5000", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	recDefaultRadius := doRequest(s, http.MethodGet, "/api/v1/nearby?lat=10&lon=20", nil)
	if recDefaultRadius.Code != http.StatusOK {
		t.Errorf("default radius: status = %d, want 200", recDefaultRadius.Code)
	}

	recMissing := doRequest(s, http.MethodGet, "/api/v1/nearby", nil)
	if recMissing.Code != http.StatusBadRequest {
		t.Errorf("missing lat/lon: status = %d, want 400", recMissing.Code)
	}

	recBadRadius := doRequest(s, http.MethodGet, "/api/v1/nearby?lat=10&lon=20&radius=x", nil)
	if recBadRadius.Code != http.StatusBadRequest {
		t.Errorf("invalid radius: status = %d, want 400", recBadRadius.Code)
	}
}

func TestHandleStats(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/api/v1/stats", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "test-version") {
		t.Errorf("body = %s, want it to contain the version", rec.Body.String())
	}
}

func TestHandleStatsTextRepresentation(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/api/v1/stats.txt", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	want := "OK: Retrieved successfully\ndata_source: embedded country dataset\ntotal_countries: 2\nversion: test-version\n"
	if rec.Body.String() != want {
		t.Errorf("body = %q, want %q", rec.Body.String(), want)
	}
}

func TestHandleCount(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/api/v1/count", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got struct {
		OK   bool `json:"ok"`
		Data struct {
			Count int `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON body: %v", err)
	}
	if !got.OK || got.Data.Count != 2 {
		t.Errorf("response = %+v, want ok=true and data.count=2", got)
	}
}

func TestHandleCountTextRepresentation(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/api/v1/count.txt", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "2\n" {
		t.Errorf("body = %q, want %q", rec.Body.String(), "2\\n")
	}
}

func TestHandleManifest(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/manifest.json", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "application/manifest+json" {
		t.Errorf("Content-Type = %q, want application/manifest+json", rec.Header().Get("Content-Type"))
	}
	var manifest struct {
		Icons []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	for _, want := range []struct{ name, size, purpose string }{
		{"icon-192.png", "192x192", "any"},
		{"icon-512.png", "512x512", "any"},
		{"icon-maskable-192.png", "192x192", "maskable"},
		{"icon-maskable-512.png", "512x512", "maskable"},
	} {
		found := false
		for _, icon := range manifest.Icons {
			if strings.Contains(icon.Src, want.name) && icon.Sizes == want.size && icon.Purpose == want.purpose {
				found = true
				asset := doRequest(s, http.MethodGet, strings.Split(icon.Src, "?")[0], nil)
				if asset.Code != http.StatusOK || !strings.HasPrefix(asset.Header().Get("Content-Type"), "image/png") {
					t.Errorf("manifest icon %s response status=%d content-type=%q", want.name, asset.Code, asset.Header().Get("Content-Type"))
				}
				break
			}
		}
		if !found {
			t.Errorf("manifest omitted icon %s with size %s and purpose %s", want.name, want.size, want.purpose)
		}
	}
}

func TestPagesAndPWAAssetsHonorTrustedProxyPrefix(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "http://example.com/server/about", nil)
	request.Header.Set("Accept", "text/html")
	request.RemoteAddr = "127.0.0.1:1234"
	request.Header.Set("X-Forwarded-Prefix", "/countries")
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("page status = %d, want 200", recorder.Code)
	}
	for _, want := range []string{`content="/countries"`, `href="/countries/static/css/common.css?v=test-version-abc123"`, `href="/countries/static/css/components.css?v=test-version-abc123"`, `href="/countries/static/css/public.css?v=test-version-abc123"`, `href="/countries/search"`, `action="/countries/server/preferences"`} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("page does not contain prefixed URL %q", want)
		}
	}
	manifestRequest := httptest.NewRequest(http.MethodGet, "http://example.com/manifest.json", nil)
	manifestRequest.Header.Set("Accept", "application/json")
	manifestRequest.RemoteAddr = "127.0.0.1:1234"
	manifestRequest.Header.Set("X-Forwarded-Prefix", "/countries")
	manifest := httptest.NewRecorder()
	s.router.ServeHTTP(manifest, manifestRequest)
	if !strings.Contains(manifest.Body.String(), `"start_url": "/countries/"`) {
		t.Errorf("manifest start_url omitted trusted proxy prefix: %s", manifest.Body.String())
	}
}

func TestSingleFrontendScriptIsServed(t *testing.T) {
	s := newTestServer(t)
	app := doRequest(s, http.MethodGet, "/static/js/app.js", nil)
	if app.Code != http.StatusOK || strings.TrimSpace(app.Body.String()) == "" {
		t.Fatalf("unified frontend script status=%d body bytes=%d", app.Code, app.Body.Len())
	}
	for _, path := range []string{"/static/js/main.js", "/static/js/home.js", "/static/js/search.js", "/static/js/coordinates.js", "/static/js/graphql.js"} {
		if response := doRequest(s, http.MethodGet, path, nil); response.Code != http.StatusNotFound {
			t.Errorf("retired script %s status=%d, want 404", path, response.Code)
		}
	}
}

func TestPWAActionsUseLocalizedAccessibleCopy(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/?lang=fr", nil)
	request.Header.Set("Accept", "text/html")
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	for _, required := range []string{
		`<html lang="fr"`,
		`id="offline-indicator"`,
		`Vous êtes hors ligne. Certaines fonctions peuvent être indisponibles.`,
		`data-update-available="Une nouvelle version est disponible."`,
		`data-install-label="Installer l&#39;application"`,
		`data-ios-install-step1="Touchez le bouton Partager dans Safari."`,
	} {
		if !strings.Contains(body, required) {
			t.Errorf("French PWA page omitted %q", required)
		}
	}
	app := doRequest(s, http.MethodGet, "/static/js/app.js", nil).Body.String()
	for _, required := range []string{"navigator.onLine", "addEventListener('offline'", "beforeinstallprompt", "appinstalled", "showModal()", "aria-labelledby", "iosInstallStep3", "updateViaCache: 'none'", "isInstalledApp()", "workerRequired", "removeServiceWorkers()", "registration.update()", "visibilitychange"} {
		if !strings.Contains(app, required) {
			t.Errorf("PWA frontend omitted %q", required)
		}
	}
	if !strings.Contains(app, ".filter(name => name.startsWith(appCachePrefix)).map(name => caches.delete(name))") {
		t.Error("PWA frontend must delete only this app's caches")
	}
}

func TestFallbackHTMLIsMinimalAndIndependentOfServerState(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "http://example.com/missing-template", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	request.Header.Set("X-Forwarded-Prefix", "/countries")
	request.Header.Set("Accept-Language", "fr")
	request.Header.Set("Accept", "text/html")
	recorder := httptest.NewRecorder()
	s.renderTemplateResponse(recorder, request, "missing-template.html", nil, http.StatusOK)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("fallback status = %d, want 500", recorder.Code)
	}
	body := recorder.Body.String()
	for _, required := range []string{"<!doctype html>", `<title>500 Internal Server Error</title>`, `<main><h1>500 Internal Server Error</h1>`, `<a href="/">Home</a>`} {
		if !strings.Contains(body, required) {
			t.Errorf("fallback response omitted %q", required)
		}
	}
	if !strings.Contains(body, `<html lang="en">`) {
		t.Error("minimal fallback response omitted its deterministic language")
	}
	for _, forbidden := range []string{"dir=", "theme-", "stylesheet", "<header", "<footer", "Vous êtes hors ligne", "/countries/"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("minimal fallback response depends on %q", forbidden)
		}
	}
	if strings.Count(body, "<main>") != 1 || strings.Count(body, "<h1>") != 1 {
		t.Errorf("minimal fallback structure has %d main elements and %d h1 elements", strings.Count(body, "<main>"), strings.Count(body, "<h1>"))
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("fallback cache control = %q, want no-store", recorder.Header().Get("Cache-Control"))
	}
}

func TestRecoverMiddlewareReturnsNegotiatedFallback(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		accept      string
		contentType string
	}{
		{name: "browser", path: "/", accept: "text/html", contentType: "text/html"},
		{name: "json accept", path: "/", accept: "application/json", contentType: "application/json"},
		{name: "api path", path: "/api/v1/server/preferences/tokens", accept: "text/html", contentType: "application/json"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := RecoverMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("private panic details") }))
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			request.Header.Set("Accept", test.accept)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", recorder.Code)
			}
			if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, test.contentType) {
				t.Fatalf("content type = %q, want prefix %q", got, test.contentType)
			}
			if recorder.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("cache control = %q, want no-store", recorder.Header().Get("Cache-Control"))
			}
			body := recorder.Body.String()
			if strings.Contains(body, "private panic details") || strings.Contains(body, "goroutine") {
				t.Fatalf("panic details leaked in response: %q", body)
			}
			if test.contentType == "application/json" {
				var payload map[string]any
				if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
					t.Fatalf("fallback JSON: %v", err)
				}
				if payload["ok"] != false || payload["error"] != "SERVER_ERROR" || payload["message"] != "Internal Server Error" {
					t.Errorf("fallback JSON = %#v", payload)
				}
				if _, exists := payload["status"]; exists {
					t.Error("fallback JSON unexpectedly includes a status field")
				}
				return
			}
			for _, required := range []string{"<!doctype html>", `<main><h1>500 Internal Server Error</h1>`, `<a href="/">Home</a>`} {
				if !strings.Contains(body, required) {
					t.Errorf("HTML fallback omitted %q", required)
				}
			}
			for _, forbidden := range []string{"theme-", "stylesheet", "<header", "<footer"} {
				if strings.Contains(body, forbidden) {
					t.Errorf("HTML fallback includes forbidden %q", forbidden)
				}
			}
		})
	}
}

func TestHandleServiceWorker(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/sw.js", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("ETag") != `"test-version-abc123"` || rec.Header().Get("Service-Worker-Allowed") != "/" {
		t.Fatalf("service worker headers = %v", rec.Header())
	}
	body := rec.Body.String()
	for _, required := range []string{
		"const CACHE_VERSION = 'test-version-abc123'",
		"const CACHE_NAME = CACHE_PREFIX + CACHE_VERSION",
		"Countries API-cache-",
		"APP_BASE + '/static/css/common.css?v=' + CACHE_VERSION",
		"APP_BASE + '/static/css/components.css?v=' + CACHE_VERSION",
		"APP_BASE + '/static/css/public.css?v=' + CACHE_VERSION",
		"APP_BASE + '/static/js/app.js?v=' + CACHE_VERSION",
		"APP_BASE + '/static/icons/icon-192.png?v=' + CACHE_VERSION",
		"APP_BASE + '/static/icons/icon-512.png?v=' + CACHE_VERSION",
		"APP_BASE + '/static/icons/icon-maskable-192.png?v=' + CACHE_VERSION",
		"APP_BASE + '/static/icons/icon-maskable-512.png?v=' + CACHE_VERSION",
		"const NAV_TIMEOUT_MS = 8000",
		"self.clients.claim()",
		"SKIP_WAITING",
		"offlineFallbackResponse()",
		"request.mode === 'navigate'",
		"response.redirected",
		"response.headers.get('X-Offline-Cache') !== 'public'",
		"Countries API-offline-strings",
		"const stored = await cache.match(new URL(APP_BASE + '/offline-strings.json'",
	} {
		if !strings.Contains(body, required) {
			t.Errorf("service worker omitted %q", required)
		}
	}
	if strings.Contains(body, `'<h1>`) {
		t.Error("offline fallback must not render an h1")
	}
	if strings.Contains(body, "APP_BASE + '/'") || strings.Contains(body, "skipWaiting();\n});\n\nself.addEventListener('activate'") {
		t.Errorf("service worker precaches HTML or activates updates without approval: %s", body)
	}
}

func TestAutodiscoverPublishesCurrentAPIVersionAndPublicOrigins(t *testing.T) {
	t.Setenv("DOMAIN", "request.example.test,api.example.test,hidden.onion,service.b32.i2p")
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "https://request.example.test/api/autodiscover", nil)
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	var response struct {
		Data struct {
			API struct {
				CurrentVersion string `json:"current_version"`
			} `json:"api"`
			URLs []string `json:"urls"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode autodiscover response (status %d, body %q): %v", recorder.Code, recorder.Body.String(), err)
	}
	if recorder.Code != http.StatusOK || response.Data.API.CurrentVersion == "" {
		t.Fatalf("autodiscover status/version = %d/%q", recorder.Code, response.Data.API.CurrentVersion)
	}
	if len(response.Data.URLs) < 2 || response.Data.URLs[0] != "https://request.example.test" {
		t.Fatalf("public URLs = %#v, want request origin first", response.Data.URLs)
	}
	for _, origin := range response.Data.URLs {
		if strings.Contains(origin, ".onion") || strings.Contains(origin, ".b32.i2p") || strings.Contains(strings.TrimPrefix(origin, "https://"), "/") {
			t.Errorf("non-public or non-origin autodiscover URL %q", origin)
		}
	}
}

func TestAutodiscoverOmitsInvalidCLIMinVersion(t *testing.T) {
	directory := t.TempDir()
	binaryName := "countries-cli-linux-amd64"
	binary := []byte("cli artifact")
	if err := os.WriteFile(filepath.Join(directory, binaryName), binary, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(binary)
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(hex.EncodeToString(digest[:])+"  "+binaryName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t)
	s.config.CLI.BinaryDownload.Dir = directory
	s.config.Server.Update.CLIMinVersion = "20261226000002-beta"
	request := httptest.NewRequest(http.MethodGet, "https://example.test/api/autodiscover", nil)
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	var response struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode autodiscover response: %v", err)
	}
	if _, exists := response.Data["cli_min_version"]; exists {
		t.Fatalf("autodiscover published format-mismatched cli_min_version: %s", recorder.Body.String())
	}
}

func TestStaticCLIBinaryNameExcludesGUIArtifacts(t *testing.T) {
	for _, name := range []string{
		"countries-cli-linux-amd64",
		"countries-cli-windows-arm64.exe",
	} {
		if !isStaticCLIBinaryName(name) {
			t.Errorf("isStaticCLIBinaryName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"countries-cli-gui-linux-amd64",
		"countries-cli-gui-windows-arm64.exe",
		"../countries-cli-linux-amd64",
	} {
		if isStaticCLIBinaryName(name) {
			t.Errorf("isStaticCLIBinaryName(%q) = true, want false", name)
		}
	}
}

func TestCLIBinaryManifestPublishesOnlyVerifiedReleaseFiles(t *testing.T) {
	directory := t.TempDir()
	files := map[string][]byte{
		"countries-cli-linux-amd64":       []byte("linux cli"),
		"countries-cli-windows-amd64.exe": []byte("windows cli"),
		"countries-cli-gui-linux-amd64":   []byte("gui cli"),
		"countries-cli-darwin-arm64":      []byte("corrupt cli"),
	}
	var manifest strings.Builder
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(directory, name), contents, 0o600); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(name, "corrupt") {
			continue
		}
		if name == "countries-cli-gui-linux-amd64" {
			continue
		}
		digest := sha256.Sum256(contents)
		manifest.WriteString(hex.EncodeToString(digest[:]) + "  " + name + "\n")
	}
	// Deliberately record the wrong checksum for the Darwin artifact.
	manifest.WriteString(strings.Repeat("0", sha256.Size*2) + "  countries-cli-darwin-arm64\n")
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(manifest.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t)
	s.config.CLI.BinaryDownload.Dir = directory
	available := s.availableCLIBinaries()
	if len(available) != 2 || available["linux-amd64"].version != "1.2.3" || available["windows-amd64"].name != "countries-cli-windows-amd64.exe" {
		t.Fatalf("available CLI binaries = %#v, want verified Linux and Windows assets", available)
	}
	if _, exists := available["darwin-arm64"]; exists {
		t.Fatal("binary with a mismatched checksum was published")
	}
	if _, exists := available["linux-amd64"]; !exists {
		t.Fatal("static CLI binary was not published")
	}

	response := doRequest(s, http.MethodGet, "/api/v1/cli/binaries/countries-cli-windows-amd64", nil)
	if response.Code != http.StatusOK || response.Body.String() != "windows cli" {
		t.Fatalf("Windows extensionless download = %d %q, want verified .exe contents", response.Code, response.Body.String())
	}
	missing := doRequest(s, http.MethodGet, "/api/v1/cli/binaries/countries-cli-gui-linux-amd64", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("GUI download status = %d, want 404", missing.Code)
	}
}

func TestCLIBinaryManifestRequiresSingleVersionLine(t *testing.T) {
	directory := t.TempDir()
	contents := []byte("cli")
	digest := sha256.Sum256(contents)
	if err := os.WriteFile(filepath.Join(directory, "countries-cli-linux-amd64"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(hex.EncodeToString(digest[:])+"  countries-cli-linux-amd64\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n4.5.6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t)
	s.config.CLI.BinaryDownload.Dir = directory
	if available := s.availableCLIBinaries(); len(available) != 0 {
		t.Fatalf("invalid multi-line version manifest published binaries: %#v", available)
	}
}

func TestAutodiscoverExposesOverlayAddressesOnlyWhenOptedIn(t *testing.T) {
	s := newTestServer(t)
	s.overlayMu.Lock()
	s.torHealth = HealthOverlayInfo{Enabled: true, Running: true, Hostname: "hiddenservice.onion"}
	s.i2pHealth = HealthI2PInfo{Enabled: true, Running: true, Hostname: "destination.b32.i2p"}
	s.overlayMu.Unlock()
	request := httptest.NewRequest(http.MethodGet, "https://example.test/api/autodiscover", nil)
	request.Header.Set("Accept", "application/json")
	withoutConsent := httptest.NewRecorder()
	s.router.ServeHTTP(withoutConsent, request)
	if strings.Contains(withoutConsent.Body.String(), "hiddenservice.onion") || strings.Contains(withoutConsent.Body.String(), "destination.b32.i2p") {
		t.Fatal("autodiscover exposed overlay addresses without operator opt-in")
	}
	s.config.Server.Tor.Expose = true
	s.config.Server.I2P.Expose = true
	withConsent := httptest.NewRecorder()
	withConsentRequest := httptest.NewRequest(http.MethodGet, "https://example.test/api/autodiscover", nil)
	withConsentRequest.Header.Set("Accept", "application/json")
	s.router.ServeHTTP(withConsent, withConsentRequest)
	if !strings.Contains(withConsent.Body.String(), "hiddenservice.onion") || !strings.Contains(withConsent.Body.String(), "destination.b32.i2p") {
		t.Fatalf("autodiscover omitted opted-in overlay addresses: %s", withConsent.Body.String())
	}
}

func TestAutodiscoverTorRequestUsesOnlyExposedOnionAddress(t *testing.T) {
	for _, expose := range []bool{false, true} {
		t.Run(strconv.FormatBool(expose), func(t *testing.T) {
			s := newTestServer(t)
			s.config.Server.Tor.Expose = expose
			s.overlayMu.Lock()
			s.torHealth = HealthOverlayInfo{Enabled: true, Running: true, Hostname: "hiddenservice.onion"}
			s.overlayMu.Unlock()
			request := httptest.NewRequest(http.MethodGet, "http://example.test/api/autodiscover", nil)
			request.RemoteAddr = "tor:opaque-circuit-id"
			request.Header.Set("Accept", "application/json")
			recorder := httptest.NewRecorder()
			s.router.ServeHTTP(recorder, request)
			var response struct {
				Data struct {
					URLs  []string `json:"urls"`
					Onion string   `json:"onion"`
				} `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode autodiscover response: %v", err)
			}
			if recorder.Code != http.StatusOK || response.Data.URLs == nil || len(response.Data.URLs) != 0 {
				t.Fatalf("Tor autodiscover URLs = %#v (status %d), want an empty array", response.Data.URLs, recorder.Code)
			}
			if expose && response.Data.Onion != "hiddenservice.onion" {
				t.Errorf("exposed onion address = %q, want hiddenservice.onion", response.Data.Onion)
			}
			if !expose && response.Data.Onion != "" {
				t.Errorf("unexposed onion address = %q, want omitted", response.Data.Onion)
			}
		})
	}
}

func TestMaintenanceModeBlocksWritesAndAppearsInHealth(t *testing.T) {
	s := newTestServer(t)
	s.SetSelfHealingState("database_connection", time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), 2, false)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/coordinates", strings.NewReader("{}"))
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get("Retry-After") != "30" || recorder.Header().Get("X-Maintenance-Reason") != "database_connection" {
		t.Fatalf("maintenance write response = %d headers=%v", recorder.Code, recorder.Header())
	}
	if !strings.Contains(recorder.Body.String(), `"error": "MAINTENANCE"`) || !strings.Contains(recorder.Body.String(), `"self_healing": true`) {
		t.Fatalf("maintenance error body = %s", recorder.Body.String())
	}
	health := httptest.NewRecorder()
	healthRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	healthRequest.Header.Set("Accept", "application/json")
	s.router.ServeHTTP(health, healthRequest)
	if health.Code != http.StatusServiceUnavailable || !strings.Contains(health.Body.String(), `"exhausted": false`) || !strings.Contains(health.Body.String(), `"attempts": 2`) {
		t.Fatalf("maintenance health response = %d %s", health.Code, health.Body.String())
	}
}

func TestSelfHealingMaintenanceTransitionsPersistInAuditLog(t *testing.T) {
	s := newTestServer(t)
	since := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	s.SetSelfHealingState("database_connection", since, 1, false)
	path := filepath.Join(s.auditLogDir, "audit.log")
	state, err := auditlog.ReadMaintenanceState(path)
	if err != nil || !state.Active || state.Reason != "database_connection" || !state.Since.Equal(since) {
		t.Fatalf("maintenance audit state after entry = %+v, %v", state, err)
	}
	s.SetMaintenanceMode(false)
	state, err = auditlog.ReadMaintenanceState(path)
	if err != nil || state.Active {
		t.Fatalf("maintenance audit state after exit = %+v, %v", state, err)
	}
}

func TestServerStartsInMaintenanceAfterSchemaInitializationFailure(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "failed-schema.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE VIEW scheduler_tasks AS SELECT 1 AS id`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.OpenSQLiteDatabase(path, 2)
	if err != nil {
		t.Fatalf("open database with schema failure: %v", err)
	}
	t.Cleanup(func() { _ = database.Close(db) })
	countryService, err := countries.NewService([]byte(fixtureJSON))
	if err != nil {
		t.Fatalf("countries.NewService() error = %v", err)
	}
	s := New(countryService, config.DefaultConfig(), "", "", "test", "", "", db)
	if !s.IsMaintenanceMode() {
		t.Fatal("server did not enter maintenance mode after schema initialization failed")
	}
	if !s.startupMaintenance.Load() {
		t.Fatal("startup maintenance middleware was not enabled after schema initialization failed")
	}
	if !strings.Contains(strings.Join(s.degradedReasons, ","), "database_schema_failed") {
		t.Fatalf("degraded reasons = %v, missing schema initialization failure", s.degradedReasons)
	}
}

func TestDatabaseSyncMaintenanceResponse(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/tokens", nil)
	recorder := httptest.NewRecorder()
	s.writeDatabaseSyncMaintenanceResponse(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get("Retry-After") != "5" || recorder.Header().Get("X-Maintenance-Reason") != "database_sync" {
		t.Fatalf("database sync response = %d headers=%v", recorder.Code, recorder.Header())
	}
	for _, expected := range []string{`"error": "MAINTENANCE"`, `"reason": "database_sync"`} {
		if !strings.Contains(recorder.Body.String(), expected) {
			t.Fatalf("database sync response body missing %s: %s", expected, recorder.Body.String())
		}
	}
}

func TestServiceWorkerUsesTrustedProxyPrefix(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "http://example.com/sw.js", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	request.Header.Set("X-Forwarded-Prefix", "/countries")
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	if !strings.Contains(recorder.Body.String(), "APP_BASE + '/static/js/app.js?v=' + CACHE_VERSION") {
		t.Errorf("service worker cache path omitted prefix: %s", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "APP_BASE = '/countries'") {
		t.Errorf("service worker API/cache scope omitted trusted proxy prefix: %s", recorder.Body.String())
	}
}

// robots.txt must reflect the configured Allow/Deny lists.
func TestHandleRobots(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/robots.txt", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Allow: /") || !strings.Contains(body, "Disallow: /debug") || !strings.Contains(body, "Sitemap: http://example.com/sitemap.xml") {
		t.Errorf("body = %q, want configured allow/deny entries", body)
	}
}

func TestAboutPageShowsRequiredGeoIPAttribution(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/server/about", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `<a href="https://db-ip.com/">IP Geolocation by DB-IP</a>`) {
		t.Fatalf("about page does not include the required visible DB-IP attribution")
	}
}

func TestHandleSitemapContainsOnlyAllowedPublicPages(t *testing.T) {
	s := newTestServer(t)
	s.config.WebRobots.Deny = append(s.config.WebRobots.Deny, "/server/security")
	rec := doRequest(s, http.MethodGet, "/sitemap.xml", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"http://example.com/", "http://example.com/search", "http://example.com/server/docs/swagger"} {
		if !strings.Contains(body, want) {
			t.Errorf("sitemap missing %q: %s", want, body)
		}
	}
	for _, forbidden := range []string{"/api/", "/server/contact", "/server/preferences", "/server/security"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("sitemap contains forbidden path %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/xml") {
		t.Errorf("Content-Type = %q, want application/xml", rec.Header().Get("Content-Type"))
	}
}

func TestHandleSitemapUsesRequiredPagePrioritiesAndFrequencies(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/sitemap.xml", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, entry := range []string{
		"<loc>http://example.com/</loc><changefreq>daily</changefreq><priority>1.0</priority>",
		"<loc>http://example.com/search</loc><changefreq>weekly</changefreq><priority>0.8</priority>",
		"<loc>http://example.com/server/docs/swagger</loc><changefreq>weekly</changefreq><priority>0.7</priority>",
		"<loc>http://example.com/server/docs/graphql</loc><changefreq>weekly</changefreq><priority>0.7</priority>",
	} {
		if !strings.Contains(body, entry) {
			t.Errorf("sitemap missing required metadata %q", entry)
		}
	}
}

func TestSitemapSplitRoutesAreMountedAndReturnNotFoundWhenUnsplit(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/sitemap-1.xml", "/sitemap-2.xml", "/sitemap-0.xml"} {
		rec := doRequest(s, http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
}

func TestBuildURLUsesTrustedProxyAndRejectsUntrustedForwardedHost(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "http://public.example/page", nil)
	request.RemoteAddr = "203.0.113.8:1234"
	request.Header.Set("X-Forwarded-Host", "attacker.example")
	request.Header.Set("X-Forwarded-Proto", "https")
	if got := s.BuildURL(request, "/server/about"); got != "http://public.example/server/about" {
		t.Errorf("untrusted proxy headers produced URL %q", got)
	}
	request.RemoteAddr = "127.0.0.1:1234"
	request.Header.Set("X-Forwarded-Host", "public.example")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Prefix", "/countries")
	if got := s.BuildURL(request, "/server/about"); got != "https://public.example/countries/server/about" {
		t.Errorf("trusted proxy URL = %q", got)
	}
}

func TestBuildURLHonorsConfiguredDomainBoundary(t *testing.T) {
	previous, hadPrevious := os.LookupEnv("DOMAIN")
	if err := os.Setenv("DOMAIN", "example.com"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadPrevious {
			_ = os.Setenv("DOMAIN", previous)
		} else {
			_ = os.Unsetenv("DOMAIN")
		}
	})
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "http://attacker.com/page", nil)
	if got := s.BuildURL(request, "/server/about"); got == "" || strings.Contains(got, "attacker.com") || !strings.HasSuffix(got, "/server/about") {
		t.Errorf("unlisted host produced URL %q", got)
	}
	request = httptest.NewRequest(http.MethodGet, "http://sub.example.com/page", nil)
	if got := s.BuildURL(request, "/server/about"); got != "http://sub.example.com/server/about" {
		t.Errorf("same-base-domain host produced URL %q", got)
	}
}

func TestHandleSecurity(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/.well-known/security.txt"} {
		rec := doRequest(s, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Contact:") {
			t.Errorf("%s: body = %q, want a Contact line", path, rec.Body.String())
		}
		for _, required := range []string{"Policy:", "Expires:"} {
			if !strings.Contains(rec.Body.String(), required) {
				t.Errorf("%s: body = %q, want %s line", path, rec.Body.String(), required)
			}
		}
	}
	if rec := doRequest(s, http.MethodGet, "/security.txt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("/security.txt status = %d, want 404", rec.Code)
	}
}

func TestHandleLLMS(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/llms.txt", "/.well-known/llms.txt"} {
		rec := doRequest(s, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Base URL:") || !strings.Contains(rec.Body.String(), "GET /api/v1/countries") || !strings.Contains(rec.Body.String(), "POST /api/v1/server/preferences/tokens/primary") {
			t.Errorf("%s: status=%d body=%q", path, rec.Code, rec.Body.String())
		}
	}
}

// The Web UI pages render through the embedded templates; a status of 200
// confirms the templates parsed and executed without error.
func TestHandleWebUIPages(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/", "/search", "/coordinates", "/server/docs/swagger", "/server/about", "/server/help", "/server/help/mcp", "/server/preferences", "/server/preferences/sync", "/server/privacy", "/server/terms", "/server/security", "/server/contact", "/server/dpo", "/server/docs/graphql"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, request)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200, body: %s", path, rec.Code, rec.Body.String())
			continue
		}
		body := rec.Body.String()
		if path == "/server/help/mcp" && (!strings.Contains(body, `id="project"`) || !strings.Contains(body, "getCountries")) {
			t.Errorf("%s: rendered page is missing project-specific tool guidance", path)
		}
		if path == "/server/preferences/sync" {
			for _, required := range []string{
				`class="code-content copy-value"`, `name="code"`, `action="/server/preferences/sync"`,
				`data-copy=`,
			} {
				if !strings.Contains(body, required) {
					t.Errorf("%s: sync page is missing %q", path, required)
				}
			}
			if strings.Count(body, `class="code-content copy-value"`) != 2 || strings.Count(body, `data-copy=`) != 2 {
				t.Errorf("%s: expected selectable URL and code, each with one Copy control", path)
			}
		}
		if strings.Count(body, "<main") != 1 || strings.Count(body, "<h1") != 1 {
			t.Errorf("%s: rendered page must contain exactly one main and one h1", path)
		}
		skipLinkIndex := strings.Index(body, `class="skip-link"`)
		if strings.Count(body, `class="skip-link"`) != 2 || !strings.Contains(body, `href="#main-content"`) || !strings.Contains(body, `href="#navigation"`) || !strings.Contains(body, `Skip to navigation`) || skipLinkIndex < 0 || skipLinkIndex > strings.Index(body, `<header`) {
			t.Errorf("%s: main and navigation skip links must precede the header", path)
		}
		if !strings.Contains(body, `class="site-header-actions"`) || !strings.Contains(body, `class="nav-links" id="navigation"`) || !strings.Contains(body, `id="nav-toggle"`) {
			t.Errorf("%s: rendered page is missing the shared responsive header", path)
		}
		if strings.Contains(body, `<style`) || strings.Contains(body, ` style=`) || strings.Contains(body, ` onclick=`) || strings.Contains(body, `<script>`) {
			t.Errorf("%s: rendered page contains inline CSS, JavaScript, or event handlers", path)
		}
		for _, form := range strings.Split(body, "<form") {
			close := strings.Index(form, "</form>")
			if close < 0 {
				continue
			}
			openingAndBody := form[:close]
			if strings.Contains(openingAndBody, `method="post"`) && !strings.Contains(openingAndBody, `name="csrf_token"`) {
				t.Errorf("%s: POST form is missing a CSRF token", path)
			}
		}
	}
}

func TestSwaggerUIPageUsesLocalAssetsAndVersionedSpec(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/server/docs/swagger", nil)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("Swagger UI page status = %d, want 200", response.Code)
	}
	for _, expected := range []string{
		`id="swagger-ui"`,
		`data-spec-url="/api/v1/server/swagger?lang=en"`,
		`/static/vendor/swagger-ui/swagger-ui.css`,
		`/static/vendor/swagger-ui/swagger-ui-bundle.js`,
		`/static/css/swagger-theme.css`,
		`/static/js/docs-swagger.js`,
	} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("Swagger UI page is missing %q", expected)
		}
	}
	if strings.Contains(response.Body.String(), "cdn.") || strings.Contains(response.Body.String(), "validator.swagger.io") {
		t.Fatal("Swagger UI page contains an external runtime dependency")
	}

	for _, path := range []string{
		"/static/vendor/swagger-ui/swagger-ui.css",
		"/static/vendor/swagger-ui/swagger-ui-bundle.js",
		"/static/css/swagger-theme.css",
		"/static/js/docs-swagger.js",
	} {
		assetRequest := httptest.NewRequest(http.MethodGet, path, nil)
		assetResponse := httptest.NewRecorder()
		s.router.ServeHTTP(assetResponse, assetRequest)
		if assetResponse.Code != http.StatusOK || assetResponse.Body.Len() == 0 {
			t.Errorf("asset %s: status=%d body bytes=%d, want non-empty 200", path, assetResponse.Code, assetResponse.Body.Len())
		}
	}
}

func TestSwaggerTextBrowserRendersServerSideOperations(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/server/docs/swagger", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("User-Agent", "Lynx/2.9")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("Swagger text-browser page status = %d, want 200", response.Code)
	}
	for _, expected := range []string{"<strong>GET</strong>", "/api/v1/countries", "List and filter countries"} {
		if !strings.Contains(body, expected) {
			t.Errorf("Swagger text-browser page is missing %q", expected)
		}
	}
	for _, forbidden := range []string{"swagger-ui-bundle.js", "docs-swagger.js", `id="swagger-ui"`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("Swagger text-browser page contains %q", forbidden)
		}
	}
}

func TestGraphiQLPageUsesLocalAssetsAndKeepsNoJavaScriptFallback(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/server/docs/graphql", nil)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GraphiQL page status = %d, want 200", response.Code)
	}
	for _, expected := range []string{
		`id="graphiql"`,
		`data-endpoint="/api/v1/server/graphql?lang=en"`,
		`/static/vendor/graphiql/graphiql.min.css`,
		`/static/vendor/graphiql/react.production.min.js`,
		`/static/vendor/graphiql/react-dom.production.min.js`,
		`/static/vendor/graphiql/graphiql.min.js`,
		`/static/js/docs-graphql.js`,
		`<noscript>`,
		`id="graphql-form"`,
		`method="get" action="/api/v1/server/graphql?lang=en"`,
	} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("GraphiQL page is missing %q", expected)
		}
	}
	for _, path := range []string{
		"/static/vendor/graphiql/graphiql.min.css",
		"/static/vendor/graphiql/react.production.min.js",
		"/static/vendor/graphiql/react-dom.production.min.js",
		"/static/vendor/graphiql/graphiql.min.js",
		"/static/css/graphql-theme.css",
		"/static/js/docs-graphql.js",
	} {
		assetRequest := httptest.NewRequest(http.MethodGet, path, nil)
		assetResponse := httptest.NewRecorder()
		s.router.ServeHTTP(assetResponse, assetRequest)
		if assetResponse.Code != http.StatusOK || assetResponse.Body.Len() == 0 {
			t.Errorf("asset %s: status=%d body bytes=%d, want non-empty 200", path, assetResponse.Code, assetResponse.Body.Len())
		}
	}
}

func TestGraphiQLTextBrowserHasServerRenderedFallbackWithoutScripts(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/server/docs/graphql", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("User-Agent", "Lynx/2.9")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GraphiQL text-browser page status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, expected := range []string{
		`<form id="graphql-form" method="get" action="/api/v1/server/graphql?lang=en">`,
		`<textarea class="input graphql-query" id="graphql-query" name="query"`,
		`{ countries { name { common official } cca2 capital region currencies { key value { name symbol } } } }`,
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("GraphiQL text-browser page is missing %q", expected)
		}
	}
	for _, forbidden := range []string{"<noscript>", "id=\"graphiql\"", "graphiql.min.js", "react.production.min.js", "docs-graphql.js"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GraphiQL text-browser page contains %q", forbidden)
		}
	}
}

func TestAnnouncementControlsFollowSkipLinks(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Web.Announcements.Enabled = true
	cfg.Web.Announcements.Messages = []config.AnnouncementConfig{{
		ID: "maintenance", Type: "warning", Title: "Maintenance", Message: "Scheduled maintenance", Dismissible: true,
	}}
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET / with announcement returned %d, want 200", response.Code)
	}
	body := response.Body.String()
	mainSkip := strings.Index(body, `href="#main-content"`)
	navigationSkip := strings.Index(body, `href="#navigation"`)
	announcement := strings.Index(body, `data-announcement-id="maintenance"`)
	dismiss := strings.Index(body, `class="site-banner-close"`)
	header := strings.Index(body, "<header")
	main := strings.Index(body, "<main")
	if announcement <= navigationSkip || mainSkip < 0 || navigationSkip <= mainSkip || dismiss <= announcement || header <= dismiss || main <= announcement {
		t.Fatalf("announcement/skip-link order is wrong: main skip=%d navigation skip=%d announcement=%d dismiss=%d header=%d main=%d", mainSkip, navigationSkip, announcement, dismiss, header, main)
	}
	if !strings.Contains(body, "Scheduled maintenance") || !strings.Contains(body, `name="id" value="maintenance"`) || strings.Contains(body, `id="announcement-slot"`) {
		t.Fatalf("announcement content or server-rendered dismissal form is missing: %q", body)
	}
}

func TestRenderedPagesUseThemeClasses(t *testing.T) {
	s := newTestServer(t)
	for _, theme := range []string{"dark", "light", "auto"} {
		t.Run(theme, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Accept", "text/html")
			if theme != "dark" {
				request.AddCookie(&http.Cookie{Name: "theme", Value: theme})
				request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
			}
			response := httptest.NewRecorder()
			s.router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("GET / returned %d, want 200", response.Code)
			}
			if !strings.Contains(response.Body.String(), `class="theme-`+theme+`"`) || strings.Contains(response.Body.String(), "data-theme=") {
				t.Errorf("rendered page does not use theme-%s on html", theme)
			}
			body := response.Body.String()
			common := strings.Index(body, `/static/css/common.css`)
			components := strings.Index(body, `/static/css/components.css`)
			public := strings.Index(body, `/static/css/public.css`)
			if common < 0 || components <= common || public <= components {
				t.Errorf("stylesheets are not loaded common, components, public: %d, %d, %d", common, components, public)
			}
		})
	}
}

func TestThemeCSSUsesThemeClasses(t *testing.T) {
	s := newTestServer(t)
	assets := map[string]string{
		"/static/css/common.css":        "@layer reset, tokens, base, components, pages, utilities;",
		"/static/css/components.css":    ".btn-primary {",
		"/static/css/public.css":        "@layer pages {",
		"/static/css/swagger-theme.css": swagger.CSSVariables(),
		"/static/css/graphql-theme.css": graphqlapi.CSSVariables(),
	}
	commonCSS := doRequest(s, http.MethodGet, "/static/css/common.css", nil)
	if !strings.HasPrefix(commonCSS.Body.String(), "@layer reset, tokens, base, components, pages, utilities;") {
		t.Error("common stylesheet does not begin with the canonical cascade layer order")
	}
	if !strings.Contains(commonCSS.Body.String(), "--color-bg: "+commontheme.ThemePaletteDark.Background+";") {
		t.Error("common stylesheet does not contain the shared dark palette")
	}
	if !strings.Contains(commonCSS.Body.String(), "--color-muted: "+commontheme.ThemePaletteDark.Muted+";") {
		t.Error("common stylesheet does not contain the shared muted text color")
	}
	if !strings.Contains(commonCSS.Body.String(), "@layer tokens {") || !strings.Contains(commonCSS.Body.String(), ".theme-preview.theme-light") {
		t.Error("generated theme tokens are not layered or do not support gallery previews")
	}
	for _, palette := range []commontheme.ThemePalette{commontheme.ThemePaletteDark, commontheme.ThemePaletteLight} {
		secondary, card, hover := "#21222c", "#2b2d3a", "#343746"
		if palette.Background == "#ffffff" {
			secondary, card, hover = "#f6f8fa", "#ffffff", "#eff2f5"
		}
		for role, declaration := range map[string]string{
			"background":    "--color-bg: " + palette.Background + ";",
			"surface":       "--color-bg-card: " + card + ";",
			"surface_alt":   "--color-bg-secondary: " + secondary + ";",
			"surface_hover": "--color-bg-hover: " + hover + ";",
			"foreground":    "--color-text: " + palette.Foreground + ";",
			"muted":         "--color-muted: " + palette.Muted + ";",
			"primary":       "--color-primary: " + palette.Primary + ";",
			"secondary":     "--color-secondary: " + palette.Secondary + ";",
			"accent":        "--color-accent: " + palette.Accent + ";",
			"success":       "--color-success: " + palette.Success + ";",
			"warning":       "--color-warning: " + palette.Warning + ";",
			"error":         "--color-error: " + palette.Error + ";",
			"info":          "--color-info: " + palette.Info + ";",
			"border":        "--color-border: " + palette.Border + ";",
		} {
			if !strings.Contains(commonCSS.Body.String(), declaration) {
				t.Errorf("common stylesheet omitted shared %s role declaration %q", role, declaration)
			}
		}
		borderHover := "#6272a4"
		if palette.Background == "#ffffff" {
			borderHover = "#818b98"
		}
		if !strings.Contains(commonCSS.Body.String(), "--color-border-hover: "+borderHover+";") {
			t.Errorf("common stylesheet omitted page-only border-hover role %q", borderHover)
		}
	}
	for path, required := range assets {
		response := doRequest(s, http.MethodGet, path, nil)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), required) {
			t.Errorf("GET %s status=%d omitted expected theme content", path, response.Code)
		}
	}
	for path := range assets {
		response := doRequest(s, http.MethodGet, path, nil)
		if strings.Contains(response.Body.String(), "[data-theme=") {
			t.Errorf("%s still uses data-theme selectors", path)
		}
	}
}

func TestHTMLAndAPINotFoundResponses(t *testing.T) {
	s := newTestServer(t)
	pageRequest := httptest.NewRequest(http.MethodGet, "/missing", nil)
	pageRequest.Header.Set("Accept", "text/html")
	page := httptest.NewRecorder()
	s.router.ServeHTTP(page, pageRequest)
	if page.Code != http.StatusNotFound || !strings.Contains(page.Header().Get("Content-Type"), "text/html") || !strings.Contains(page.Body.String(), `class="site-brand"`) || !strings.Contains(page.Body.String(), "not found") {
		t.Fatalf("HTML not-found response status=%d type=%q body=%q", page.Code, page.Header().Get("Content-Type"), page.Body.String())
	}
	apiRequest := httptest.NewRequest(http.MethodGet, "/api/v1/missing", nil)
	apiRequest.Header.Set("Accept", "text/html")
	apiRequest.Header.Set("User-Agent", "Mozilla/5.0")
	api := httptest.NewRecorder()
	s.router.ServeHTTP(api, apiRequest)
	if api.Code != http.StatusNotFound || !strings.Contains(api.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("API not-found response status=%d type=%q", api.Code, api.Header().Get("Content-Type"))
	}
}

func TestGraphQLGETEndpointSupportsNoJavaScriptExplorer(t *testing.T) {
	s := newTestServer(t)
	query := url.QueryEscape("{ countries { cca2 } }")
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/graphql?query="+query, nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Header().Get("Content-Type"), "application/json") || !strings.Contains(response.Body.String(), `"cca2"`) || !strings.Contains(response.Body.String(), `"TL"`) {
		t.Fatalf("GraphQL GET endpoint response status=%d type=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

// The coordinates path serves the server-rendered location finder. API lookup
// requests use the versioned `/api/v1/coordinates` endpoint.
func TestCoordinatesRouteServesWebPage(t *testing.T) {
	s := newTestServer(t)
	rec := doRequest(s, http.MethodGet, "/coordinates", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Find Nearest Country") {
		t.Errorf("GET /coordinates = %d, want the location finder page", rec.Code)
	}
}

// corsMiddleware must short-circuit OPTIONS requests and set CORS headers
// on every response.
func TestCorsMiddleware(t *testing.T) {
	s := newTestServer(t)

	request := httptest.NewRequest(http.MethodOptions, "/api/healthz", nil)
	request.Header.Set("Origin", "https://client.example")
	request.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, request)
	if rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS status = %d, want 204", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if rec.Header().Get("Access-Control-Allow-Methods") != "GET, HEAD, OPTIONS" {
		t.Errorf("Access-Control-Allow-Methods = %q", rec.Header().Get("Access-Control-Allow-Methods"))
	}
	if rec.Header().Get("Access-Control-Max-Age") != "86400" {
		t.Errorf("Access-Control-Max-Age = %q, want 86400", rec.Header().Get("Access-Control-Max-Age"))
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("wildcard CORS credentials = %q, want empty", rec.Header().Get("Access-Control-Allow-Credentials"))
	}

	recGet := doRequest(s, http.MethodGet, "/api/healthz", nil)
	if recGet.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("GET without Origin has Access-Control-Allow-Origin = %q, want empty", recGet.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestCORSPreflightUsesMatchedRouteMethodsAndRejectsUnknownPaths(t *testing.T) {
	server := newTestServer(t)

	request := httptest.NewRequest(http.MethodOptions, "/api/v1/server/reports/csp", nil)
	request.Header.Set("Origin", "https://client.example")
	request.Header.Set("Access-Control-Request-Method", http.MethodPost)
	response := httptest.NewRecorder()
	server.router.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("known-route preflight status = %d, want %d", response.Code, http.StatusNoContent)
	}
	if got, want := response.Header().Get("Access-Control-Allow-Methods"), "POST, OPTIONS"; got != want {
		t.Fatalf("known-route preflight methods = %q, want %q", got, want)
	}

	request = httptest.NewRequest(http.MethodOptions, "/unknown-cors-route", nil)
	request.Header.Set("Origin", "https://client.example")
	request.Header.Set("Access-Control-Request-Method", http.MethodGet)
	response = httptest.NewRecorder()
	server.router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown-route preflight status = %d, want %d", response.Code, http.StatusNotFound)
	}
	for name := range response.Header() {
		if strings.HasPrefix(name, "Access-Control-") {
			t.Errorf("unknown-route preflight set %s = %q", name, response.Header().Get(name))
		}
	}
}

func TestCORSLearnsOnlyTrustedProxyHosts(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Web.CORS.AllowedOrigins = []string{"https://configured.example"}
	cfg.Server.TrustedProxies.Trusted = []string{"192.0.2.10"}
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
	request.RemoteAddr = "192.0.2.10:4000"
	request.Header.Set("X-Forwarded-Host", "learned.example")
	request.Header.Set("Origin", "https://learned.example")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "https://learned.example" {
		t.Fatalf("trusted proxy origin = %q, want learned origin", response.Header().Get("Access-Control-Allow-Origin"))
	}
	request = httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
	request.RemoteAddr = "192.0.2.20:4000"
	request.Header.Set("X-Forwarded-Host", "untrusted.example")
	request.Header.Set("Origin", "https://untrusted.example")
	response = httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("untrusted forwarded host received CORS origin %q", response.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestCORSLearnedOriginPreservesTrustedProxySchemeAndPort(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Web.CORS.AllowedOrigins = []string{"https://configured.example"}
	cfg.Server.TrustedProxies.Trusted = []string{"192.0.2.10"}
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
	request.RemoteAddr = "192.0.2.10:4000"
	request.Header.Set("X-Forwarded-Host", "learned.example:8443")
	request.Header.Set("X-Forwarded-Proto", "http")
	request.Header.Set("Origin", "http://learned.example:8443")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "http://learned.example:8443" {
		t.Fatalf("learned origin = %q, want forwarded HTTP origin with port", got)
	}
	request.Header.Set("Origin", "https://learned.example:8443")
	response = httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("different scheme received CORS origin %q", got)
	}
}

func TestCORSRemotePolicyDoesNotBroadenWhenNoOriginsAreKnown(t *testing.T) {
	t.Setenv("DOMAIN", "")
	cfg := config.DefaultConfig()
	cfg.Web.CORS.AllowedOrigins = []string{"remote"}
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
	request.RemoteAddr = "198.51.100.20:4000"
	origins, wildcard, disabled := s.resolveCORSOrigins(request)
	if wildcard || disabled || len(origins) != 0 {
		t.Fatalf("empty remote policy = origins %v, wildcard %t, disabled %t; want empty allow-list", origins, wildcard, disabled)
	}
}

func TestCORSExplicitOriginCredentialsAndDisable(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Web.CORS = config.CORSConfig{AllowedOrigins: []string{"https://app.example"}}
	s := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodOptions, "/api/healthz", nil)
	request.Header.Set("Origin", "https://app.example")
	request.Header.Set("Access-Control-Request-Method", "POST")
	response := httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || response.Header().Get("Access-Control-Allow-Origin") != "https://app.example" || response.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("credentialed preflight = status %d headers %v", response.Code, response.Header())
	}
	cfg.Web.CORS.AllowedOrigins = []string{""}
	s = newTestServerWithConfig(t, cfg)
	request = httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
	request.Header.Set("Origin", "https://app.example")
	response = httptest.NewRecorder()
	s.router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disabled CORS emitted origin %q", response.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestCoordinatesWebPageHandler(t *testing.T) {
	s := newTestServer(t)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/coordinates", nil)
	s.handleCoordinatesPage(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("coordinates page status = %d, want 200", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "Find Nearest Country") {
		t.Errorf("coordinates page body lacks its heading: %q", recorder.Body.String())
	}
}

func TestRunReturnsListenError(t *testing.T) {
	s := newTestServer(t)
	if err := s.Run(context.Background(), "invalid-address"); err == nil {
		t.Fatal("Run() with an invalid listen address returned nil")
	}
}

func TestCountrySearchRejectsOversizedInputAndInvalidPagination(t *testing.T) {
	s := newTestServer(t)
	longQuery := strings.Repeat("x", 257)
	for _, test := range []struct {
		name string
		path string
	}{
		{name: "query exceeds limit", path: "/api/v1/countries/search?q=" + url.QueryEscape(longQuery)},
		{name: "page is not an integer", path: "/api/v1/countries/search?q=Test&page=next"},
		{name: "limit exceeds maximum", path: "/api/v1/countries/search?q=Test&limit=1001"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodGet, test.path, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
			}
			var response struct {
				OK      bool   `json:"ok"`
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("invalid JSON error response: %v", err)
			}
			if response.OK || response.Error != "BAD_REQUEST" || response.Message == "" {
				t.Errorf("error envelope = %+v, want BAD_REQUEST with a safe message", response)
			}
			if strings.Contains(rec.Body.String(), longQuery) || strings.Contains(rec.Body.String(), `"status"`) {
				t.Errorf("error response echoed oversized input or duplicated status: %q", rec.Body.String())
			}
		})
	}
}

func TestCoordinateAPIRejectsInvalidRangesAndOversizedBody(t *testing.T) {
	s := newTestServer(t)
	for _, test := range []struct {
		name string
		path string
	}{
		{name: "latitude above range", path: "/api/v1/coordinates?lat=90.1&lon=0"},
		{name: "longitude below range", path: "/api/v1/coordinates?lat=0&lon=-180.1"},
		{name: "non-finite latitude", path: "/api/v1/coordinates?lat=NaN&lon=0"},
		{name: "nearby radius above range", path: "/api/v1/nearby?lat=0&lon=0&radius=20039"},
		{name: "non-finite nearby radius", path: "/api/v1/nearby?lat=0&lon=0&radius=Inf"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodGet, test.path, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
			}
			var response struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("invalid JSON error response: %v", err)
			}
			if response.OK || response.Error != "BAD_REQUEST" {
				t.Errorf("error envelope = %+v, want BAD_REQUEST", response)
			}
		})
	}

	for _, test := range []struct {
		name string
		body []byte
	}{
		{name: "missing coordinate", body: []byte(`{"lat":10}`)},
		{name: "out of range coordinate", body: []byte(`{"lat":91,"lon":20}`)},
		{name: "body exceeds limit", body: []byte(strings.Repeat(" ", 4097))},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodPost, "/api/v1/coordinates", test.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
			}
			var response struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("invalid JSON error response: %v", err)
			}
			if response.OK || response.Error != "BAD_REQUEST" {
				t.Errorf("error envelope = %+v, want BAD_REQUEST", response)
			}
		})
	}
}
