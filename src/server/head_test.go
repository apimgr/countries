package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/apimgr/countries/src/config"
)

func TestHEADPageKeepsGETStatusWithoutCookiesOrCachePurge(t *testing.T) {
	server := newTestServer(t)
	consent := url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)
	getRequest := httptest.NewRequest(http.MethodGet, "/server/about?lang=fr", nil)
	headRequest := httptest.NewRequest(http.MethodHead, "/server/about?lang=fr", nil)
	for _, request := range []*http.Request{getRequest, headRequest} {
		request.Header.Set("Accept", "text/html")
		request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
		request.AddCookie(&http.Cookie{Name: buildCookieName, Value: "old-build"})
	}
	getResponse := httptest.NewRecorder()
	headResponse := httptest.NewRecorder()
	server.router.ServeHTTP(getResponse, getRequest)
	server.router.ServeHTTP(headResponse, headRequest)
	if headResponse.Code != getResponse.Code {
		t.Fatalf("HEAD status = %d, GET status = %d", headResponse.Code, getResponse.Code)
	}
	if headResponse.Body.Len() != 0 {
		t.Fatalf("HEAD returned %d body bytes", headResponse.Body.Len())
	}
	if headResponse.Header().Get("Content-Type") != getResponse.Header().Get("Content-Type") {
		t.Fatalf("HEAD Content-Type = %q, GET Content-Type = %q", headResponse.Header().Get("Content-Type"), getResponse.Header().Get("Content-Type"))
	}
	if got, want := headResponse.Header().Get("Content-Length"), strconv.Itoa(getResponse.Body.Len()); got != want {
		t.Fatalf("HEAD Content-Length = %q, GET representation length = %q", got, want)
	}
	if headResponse.Header().Get("Set-Cookie") != "" {
		t.Fatalf("HEAD set cookies: %q", headResponse.Header().Get("Set-Cookie"))
	}
	if headResponse.Header().Get("Clear-Site-Data") != "" {
		t.Fatalf("HEAD triggered cache purge: %q", headResponse.Header().Get("Clear-Site-Data"))
	}
}

func TestHEADCanonicalRedirectHasNoBody(t *testing.T) {
	server := newTestServer(t)
	request := httptest.NewRequest(http.MethodHead, "/server/about/", nil)
	response := httptest.NewRecorder()
	server.router.ServeHTTP(response, request)
	if response.Code != http.StatusMovedPermanently || response.Header().Get("Location") != "/server/about" {
		t.Fatalf("HEAD canonical redirect = %d %q, want %d %q", response.Code, response.Header().Get("Location"), http.StatusMovedPermanently, "/server/about")
	}
	if response.Body.Len() != 0 {
		t.Fatalf("HEAD canonical redirect returned %d body bytes", response.Body.Len())
	}
}

func TestHEADPreferenceImportDoesNotPersistGETPreferenceChanges(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Privacy.Cookies.Preferences.Enabled = true
	server := newTestServerWithConfig(t, cfg)
	request := httptest.NewRequest(http.MethodHead, "/api/v1/server/preferences/sync/import?theme=dark&lang=fr", nil)
	request.Header.Set("Accept", "application/json")
	request.AddCookie(&http.Cookie{
		Name:  "cookie_consent",
		Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`),
	})
	response := httptest.NewRecorder()
	server.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("HEAD preference import status = %d, want %d", response.Code, http.StatusOK)
	}
	if response.Body.Len() != 0 {
		t.Fatalf("HEAD preference import returned %d body bytes", response.Body.Len())
	}
	if response.Header().Get("Set-Cookie") != "" {
		t.Fatalf("HEAD preference import persisted a preference cookie: %q", response.Header().Get("Set-Cookie"))
	}
}
