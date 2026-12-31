package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/config"
)

func TestNewHTTPServerUsesConfiguredAndFixedTimeouts(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Limit.IdleTimeout = "90s"
	s := &Server{config: cfg}
	got := s.newHTTPServer(http.NotFoundHandler())
	if got.ReadHeaderTimeout != requestHeaderTimeout || got.IdleTimeout != 90*time.Second {
		t.Fatalf("HTTP server timeouts = (%s, %s), want (%s, 90s)", got.ReadHeaderTimeout, got.IdleTimeout, requestHeaderTimeout)
	}
}

func TestHTTPServerGenerationSwapsSettingsWithoutReplacingListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config.DefaultConfig()
	s := &Server{config: cfg}
	handler := http.NotFoundHandler()
	oldServer := s.newHTTPServer(handler)
	s.installHTTPServerGeneration([]httpListenerSpec{{listener: listener, handler: handler}}, []*http.Server{oldServer})
	cfg.Limit.IdleTimeout = "90s"
	s.config = cfg
	s.replaceHTTPServerGeneration()
	newServer := s.currentHTTPServer(0)
	if newServer == oldServer || newServer.IdleTimeout != 90*time.Second {
		t.Fatalf("server generation did not swap in reloaded timeout: old=%p new=%p idle=%s", oldServer, newServer, newServer.IdleTimeout)
	}
	if s.httpListenerSpecs[0].listener != listener {
		t.Fatal("server generation swap replaced the existing listener")
	}
}

func TestHTTPServerGenerationContinuesServingAfterReload(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	s := &Server{config: cfg}
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	s.installHTTPServerGeneration([]httpListenerSpec{{listener: listener, handler: handler}}, []*http.Server{s.newHTTPServer(handler)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listenerErrors := make(chan error, 1)
	listenerDone := make(chan struct{})
	go func() {
		s.serveListener(ctx, 0, listener, listenerErrors)
		close(listenerDone)
	}()
	client := &http.Client{Timeout: time.Second}
	request := func() {
		req, requestErr := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		req.Close = true
		response, requestErr := client.Do(req)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("request status = %d, want 204", response.StatusCode)
		}
	}
	request()
	cfg.Limit.IdleTimeout = "90s"
	s.config = cfg
	s.replaceHTTPServerGeneration()
	request()
	cancel()
	_ = listener.Close()
	select {
	case <-listenerDone:
	case <-time.After(time.Second):
		t.Fatal("listener did not stop after cancellation")
	}
	for _, server := range s.currentHTTPServers() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		_ = server.Shutdown(shutdownCtx)
		shutdownCancel()
	}
	select {
	case err := <-listenerErrors:
		t.Fatalf("listener stopped with error: %v", err)
	default:
	}
}

func TestRequestLimitsRejectOversizedBodiesAndExcessHandlers(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Limit.MaxBodySize = "1MB"
	cfg.Limit.MaxActiveRequests = 1
	s := &Server{config: cfg}
	called := false
	limitBody := s.requestLimitsMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	bodyRequest := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(strings.Repeat("x", (1<<20)+1)))
	bodyResponse := httptest.NewRecorder()
	limitBody.ServeHTTP(bodyResponse, bodyRequest)
	if bodyResponse.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("oversized request = status %d, handler called %t; want 413 without invoking handler", bodyResponse.Code, called)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	limited := s.requestLimitsMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		limited.ServeHTTP(firstResponse, httptest.NewRequest(http.MethodGet, "/server/about", nil))
		close(firstDone)
	}()
	<-entered
	secondResponse := httptest.NewRecorder()
	limited.ServeHTTP(secondResponse, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	close(release)
	<-firstDone
	if secondResponse.Code != http.StatusServiceUnavailable || secondResponse.Header().Get("Retry-After") != "1" {
		t.Fatalf("excess request = status %d and Retry-After %q, want 503 and 1", secondResponse.Code, secondResponse.Header().Get("Retry-After"))
	}
}

func TestDownloadTransferLimitIsPerClient(t *testing.T) {
	cfg := config.DefaultConfig()
	s := &Server{config: cfg}
	entered := make(chan struct{}, maxTransfersPerClient)
	release := make(chan struct{})
	limited := s.downloadTransferMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	finished := make(chan struct{}, maxTransfersPerClient)
	for range maxTransfersPerClient {
		go func() {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/cli/binaries/countries-cli-linux-amd64", nil)
			request.RemoteAddr = "192.0.2.10:4321"
			limited.ServeHTTP(httptest.NewRecorder(), request)
			finished <- struct{}{}
		}()
	}
	for range maxTransfersPerClient {
		<-entered
	}
	secondRequest := httptest.NewRequest(http.MethodGet, "/api/v1/cli/binaries/countries-cli-linux-amd64", nil)
	secondRequest.RemoteAddr = "192.0.2.10:9876"
	secondResponse := httptest.NewRecorder()
	limited.ServeHTTP(secondResponse, secondRequest)
	close(release)
	for range maxTransfersPerClient {
		<-finished
	}
	if secondResponse.Code != http.StatusTooManyRequests || secondResponse.Header().Get("Retry-After") != "1" {
		t.Fatalf("excess transfer = status %d and Retry-After %q, want 429 and 1", secondResponse.Code, secondResponse.Header().Get("Retry-After"))
	}
}
