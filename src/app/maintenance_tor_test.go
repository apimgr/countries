package app

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/config"
)

func TestMaintenanceTorRequestUsesLoopbackAndOperatorToken(t *testing.T) {
	var gotMethod, gotAuthorization, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/server/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		gotMethod, gotAuthorization = r.Method, r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"restarted":true}}`))
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Server.Token = "operator-token"
	cfg.Server.Port = portText
	if err := maintenanceTorRequest(cfg, config.CommandOptions{Lang: "en"}, "", "", http.MethodPost, "/server/tor/regenerate", map[string]any{"confirm": true}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotAuthorization != "Bearer operator-token" {
		t.Fatalf("method/auth = %q/%q", gotMethod, gotAuthorization)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil || body["confirm"] != true {
		t.Fatalf("request body = %q, err = %v", gotBody, err)
	}
}

func TestMaintenanceTorRequestExitCodes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Server.Port = strconv.Itoa(port)
	err = maintenanceTorRequest(cfg, config.CommandOptions{Lang: "en"}, "", "", http.MethodPost, "/server/tor/restart", nil)
	exitErr, ok := err.(*maintenanceExitError)
	if !ok || exitErr.code != 69 || exitErr.message != "Error: no running server detected — start the server first" {
		t.Fatalf("no-server error = %#v, want exact exit 69 contract", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/server/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Server.Port = portText
	err = maintenanceTorRequest(cfg, config.CommandOptions{Lang: "en"}, "", "", http.MethodGet, "/server/tor/status", nil)
	exitErr, ok = err.(*maintenanceExitError)
	if !ok || exitErr.code != 77 || !strings.Contains(exitErr.message, "operator token") {
		t.Fatalf("token-rejected error = %#v, want exit 77", err)
	}
}
