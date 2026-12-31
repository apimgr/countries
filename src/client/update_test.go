package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientStallTimeoutCancelsDownloadRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := &clientStallTimeoutReader{ReadCloser: response.Body, cancel: cancel, timeout: 20 * time.Millisecond}
	started := time.Now()
	if _, err := reader.Read(make([]byte, 1)); err == nil {
		t.Fatal("stalled response read succeeded; want context cancellation")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("stalled response read took %s; want cancellation within 1s", elapsed)
	}
}
