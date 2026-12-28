package server

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/config"
)

func TestTorControlRouteMethodAndPeerBoundary(t *testing.T) {
	for _, test := range []struct {
		path, method string
		allowed      bool
	}{
		{"/server/tor/status", http.MethodGet, true},
		{"/server/tor/validate", http.MethodPost, true},
		{"/server/tor/restart", http.MethodPost, true},
		{"/server/tor/regenerate", http.MethodPost, true},
		{"/server/tor/vanity/start", http.MethodPost, true},
		{"/server/tor/vanity/stop", http.MethodPost, true},
		{"/server/tor/vanity/apply", http.MethodPost, true},
		{"/server/tor/import-keys", http.MethodPost, true},
		{"/server/tor/status", http.MethodPost, false},
		{"/server/tor/unknown", http.MethodGet, false},
	} {
		if got := torControlRouteMethod(test.path, test.method); got != test.allowed {
			t.Errorf("torControlRouteMethod(%q, %q) = %v, want %v", test.path, test.method, got, test.allowed)
		}
	}
	for _, test := range []struct {
		peer string
		want bool
	}{
		{"127.0.0.1:43000", true}, {"[::1]:43000", true}, {"192.0.2.1:43000", false}, {"tor:43000", false},
	} {
		if got := torControlPeer(test.peer); got != test.want {
			t.Errorf("torControlPeer(%q) = %v, want %v", test.peer, got, test.want)
		}
	}
}

func TestTorControlRouteTableMatchesAIInventory(t *testing.T) {
	all := readMethodedRouteInventory(t, filepath.Join("..", "..", "AI.md"))
	got := make(map[string]struct{})
	for route := range all {
		separator := strings.IndexByte(route, ' ')
		if separator >= 0 && strings.HasPrefix(route[separator+1:], "/server/tor/") {
			got[route] = struct{}{}
		}
	}
	want := map[string]struct{}{
		"GET /server/tor/status":        {},
		"POST /server/tor/validate":     {},
		"POST /server/tor/restart":      {},
		"POST /server/tor/regenerate":   {},
		"POST /server/tor/vanity/start": {},
		"POST /server/tor/vanity/stop":  {},
		"POST /server/tor/vanity/apply": {},
		"POST /server/tor/import-keys":  {},
	}
	assertRouteSetsMatch(t, "AI.md internal Tor inventory", got, "Tor control boundary", want)
	for route := range want {
		if _, ok := got[route]; !ok {
			t.Errorf("AI.md Tor route %q is missing", route)
		}
		separator := strings.IndexByte(route, ' ')
		if !torControlRouteMethod(route[separator+1:], route[:separator]) {
			t.Errorf("Tor boundary does not allow %s", route)
		}
	}
}

func TestInternalLoopbackAddressRequiresSpecificPublicListener(t *testing.T) {
	listener := staticAddrListener{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8080}}
	got, required := internalLoopbackAddress(listener)
	if !required || got != "127.0.0.1:8080" {
		t.Fatalf("internalLoopbackAddress() = (%q, %v), want (127.0.0.1:8080, true)", got, required)
	}
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "::"} {
		listener.addr = &net.TCPAddr{IP: net.ParseIP(ip), Port: 8080}
		if _, required := internalLoopbackAddress(listener); required {
			t.Errorf("internal listener required for %s", ip)
		}
	}
}

type staticAddrListener struct{ addr net.Addr }

func (l staticAddrListener) Accept() (net.Conn, error) { return nil, nil }
func (l staticAddrListener) Close() error              { return nil }
func (l staticAddrListener) Addr() net.Addr            { return l.addr }

func TestInternalListenerHandlerRestrictsPaths(t *testing.T) {
	s := &Server{}
	called := false
	handler := s.internalListenerHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
	for _, path := range []string{"/server/healthz", "/server/tor/status"} {
		called = false
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if !called || response.Code != http.StatusNoContent {
			t.Errorf("internal path %s was not forwarded", path)
		}
	}
	for _, path := range []string{"/server/about", "/api/v1/server/healthz", "/server/torx/status"} {
		called = false
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if called || response.Code != http.StatusNotFound {
			t.Errorf("external path %s was forwarded (status %d)", path, response.Code)
		}
	}
}

func TestDecodeTorRequestRejectsUnknownAndTrailingFields(t *testing.T) {
	for _, body := range []string{`{"confirm":true,"unexpected":1}`, `{"confirm":true} {}`} {
		request := httptest.NewRequest(http.MethodPost, "/server/tor/regenerate", bytes.NewBufferString(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		if decodeTorRequest(response, request, &torConfirmRequest{}) {
			t.Errorf("accepted invalid request body %s", body)
		}
		if response.Code != http.StatusBadRequest {
			t.Errorf("invalid body status = %d, want 400", response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/server/tor/regenerate", bytes.NewBufferString(`{"confirm":true}`))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response := httptest.NewRecorder()
	if !decodeTorRequest(response, request, &torConfirmRequest{}) {
		t.Fatal("rejected valid JSON with charset parameter")
	}
}

func TestTorControlBoundaryConcealsUnauthorizedAndNonLoopbackRequests(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Token = "operator-secret"
	s := &Server{config: cfg}
	handler := s.torControlBoundary(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	var concealedBody string
	for _, test := range []struct{ name, peer, token string }{
		{"remote peer", "192.0.2.1:44", "operator-secret"},
		{"missing token", "127.0.0.1:44", ""},
		{"wrong token", "127.0.0.1:44", "wrong"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/server/tor/status", nil)
			req.RemoteAddr = test.peer
			if test.token != "" {
				req.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", response.Code)
			}
			if concealedBody == "" {
				concealedBody = response.Body.String()
			} else if response.Body.String() != concealedBody {
				t.Errorf("concealed response differs for %s", test.name)
			}
		})
	}
	req := httptest.NewRequest(http.MethodPost, "/server/tor/status", nil)
	req.RemoteAddr = "127.0.0.1:44"
	req.Header.Set("Authorization", "Bearer operator-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNotFound {
		t.Fatalf("method mismatch status = %d, want 404", response.Code)
	}
	if response.Body.String() != concealedBody {
		t.Errorf("method-mismatch response differs from concealed rejection")
	}
}
