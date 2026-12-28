package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCLIResponseCacheFreshnessAndRevalidation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("If-None-Match") == `"v1"` {
			writer.Header().Set("Cache-Control", "max-age=30")
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		writer.Header().Set("ETag", `"v1"`)
		writer.Header().Set("Cache-Control", "max-age=0")
		_, _ = io.WriteString(writer, "cached body")
	}))
	defer server.Close()
	cache := newCLIResponseCache(t.TempDir(), time.Minute, 1<<20)
	client := server.Client()
	request := func(token string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/countries", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Language", "en")
		response, err := cache.Do(context.Background(), client, req, 0, time.Second, token)
		if err != nil {
			t.Fatalf("cache.Do() error = %v", err)
		}
		body, err := io.ReadAll(response.Body)
		if closeErr := response.Body.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("read cached response: %v", err)
		}
		return string(body)
	}
	if got := request("token-a"); got != "cached body" || requests.Load() != 1 {
		t.Fatalf("initial request = (%q, %d requests), want cached body and one request", got, requests.Load())
	}
	if got := request("token-a"); got != "cached body" || requests.Load() != 2 {
		t.Fatalf("revalidation = (%q, %d requests), want cached body and two requests", got, requests.Load())
	}
	if got := request("token-a"); got != "cached body" || requests.Load() != 2 {
		t.Fatalf("fresh revalidated response = (%q, %d requests), want cached body and two requests", got, requests.Load())
	}
	if got := request("token-b"); got != "cached body" || requests.Load() != 3 {
		t.Fatalf("different token response = (%q, %d requests), want isolated fetch", got, requests.Load())
	}
	entries, err := os.ReadDir(cache.dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("cache entries = %d, err=%v; want one entry per token", len(entries), err)
	}
	if info, err := os.Stat(cache.dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache directory mode = %v, err=%v; want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Join(cache.dir, entries[0].Name())); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cache entry mode = %v, err=%v; want 0600", info.Mode().Perm(), err)
	}
}

func TestCLIResponseCacheNoStoreAndMutationInvalidation(t *testing.T) {
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		count := gets.Add(1)
		if request.URL.Path == "/no-store" {
			writer.Header().Set("Cache-Control", "no-store")
		}
		_, _ = io.WriteString(writer, strings.Repeat("x", int(count)))
	}))
	defer server.Close()
	cache := newCLIResponseCache(t.TempDir(), time.Minute, 1<<20)
	client := server.Client()
	get := func(path string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
		response, err := cache.Do(context.Background(), client, req, 0, time.Second, "token-a")
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		return string(body)
	}
	firstNoStore, secondNoStore := get("/no-store"), get("/no-store")
	if firstNoStore != "x" || secondNoStore != "xx" {
		t.Fatal("no-store response was reused from cache")
	}
	firstCached, secondCached := get("/cached"), get("/cached")
	if firstCached != "xxx" || secondCached != "xxx" {
		t.Fatal("cacheable response was not reused before mutation")
	}
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/mutate", nil)
	response, err := cache.Do(context.Background(), client, request, 0, time.Second, "token-a")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if get("/cached") != "xxxx" {
		t.Fatal("successful mutation did not invalidate the server and token cache")
	}
}

func TestCLIResponseCacheNeverServesStaleAfterNetworkFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("ETag", `"v1"`)
		writer.Header().Set("Cache-Control", "max-age=0")
		_, _ = io.WriteString(writer, "cached")
	}))
	cache := newCLIResponseCache(t.TempDir(), time.Minute, 1<<20)
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/countries", nil)
	if response, err := cache.Do(context.Background(), server.Client(), request, 0, time.Second, "token"); err != nil {
		t.Fatalf("initial cache request error = %v", err)
	} else {
		_ = response.Body.Close()
	}
	server.Close()
	request, _ = http.NewRequest(http.MethodGet, server.URL+"/countries", nil)
	if response, err := cache.Do(context.Background(), http.DefaultClient, request, 0, time.Second, "token"); err == nil {
		_ = response.Body.Close()
		t.Fatal("expired entry was served after the server became unavailable")
	}
}

func TestParseClientCacheSize(t *testing.T) {
	for value, want := range map[string]int64{"100MB": 100 * 1024 * 1024, "2GB": 2 * 1024 * 1024 * 1024, "512": 512} {
		if got, err := parseClientCacheSize(value); err != nil || got != want {
			t.Errorf("parseClientCacheSize(%q) = (%d, %v), want %d", value, got, err, want)
		}
	}
	for _, value := range []string{"", "0MB", "-1MB", "100XB", "999999999999999999999GB"} {
		if _, err := parseClientCacheSize(value); err == nil {
			t.Errorf("parseClientCacheSize(%q) accepted invalid size", value)
		}
	}
}

func TestCLIResponseCacheKeyIncludesRepresentationAndCredentialInputs(t *testing.T) {
	cache := newCLIResponseCache(t.TempDir(), time.Minute, 1<<20)
	request, _ := http.NewRequest(http.MethodGet, "https://countries.example.test/api/v1/countries?page=1", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", "en")
	base, _, _ := cache.key(request, "token-a")
	for _, change := range []struct {
		name string
		edit func(*http.Request) string
	}{
		{name: "URL", edit: func(req *http.Request) string { req.URL.RawQuery = "page=2"; return "token-a" }},
		{name: "Accept", edit: func(req *http.Request) string { req.Header.Set("Accept", "text/plain"); return "token-a" }},
		{name: "Accept-Language", edit: func(req *http.Request) string { req.Header.Set("Accept-Language", "fr"); return "token-a" }},
		{name: "token", edit: func(*http.Request) string { return "token-b" }},
	} {
		copy := request.Clone(context.Background())
		token := change.edit(copy)
		key, _, _ := cache.key(copy, token)
		if key == base {
			t.Errorf("cache key did not change when %s changed", change.name)
		}
	}
}

func TestCLIResponseCacheEvictsLeastRecentlyUsedEntries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "max-age=60")
		_, _ = io.WriteString(writer, strings.Repeat("x", 200))
	}))
	defer server.Close()
	cache := newCLIResponseCache(t.TempDir(), time.Minute, 1<<20)
	client := server.Client()
	doGet := func(path string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
		response, err := cache.Do(context.Background(), client, request, 0, time.Second, "token")
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	doGet("/one")
	time.Sleep(10 * time.Millisecond)
	doGet("/two")
	requestOne, _ := http.NewRequest(http.MethodGet, server.URL+"/one", nil)
	keyOne, _, _ := cache.key(requestOne, "token")
	requestTwo, _ := http.NewRequest(http.MethodGet, server.URL+"/two", nil)
	keyTwo, _, _ := cache.key(requestTwo, "token")
	pathOne := filepath.Join(cache.dir, keyOne+".json")
	pathTwo := filepath.Join(cache.dir, keyTwo+".json")
	infoOne, err := os.Stat(pathOne)
	if err != nil {
		t.Fatal(err)
	}
	infoTwo, err := os.Stat(pathTwo)
	if err != nil {
		t.Fatal(err)
	}
	cache.maxSize = infoOne.Size() + infoTwo.Size() + 128
	doGet("/one")
	entryOne, foundOne := cache.read(pathOne)
	entryTwo, foundTwo := cache.read(pathTwo)
	if !foundOne || !foundTwo || entryOne.LastAccess <= entryTwo.LastAccess {
		t.Fatalf("cache access order after hit: one=%d found=%t two=%d found=%t", entryOne.LastAccess, foundOne, entryTwo.LastAccess, foundTwo)
	}
	time.Sleep(10 * time.Millisecond)
	doGet("/three")
	if _, err := os.Stat(pathOne); err != nil {
		t.Fatalf("recently used cache entry was evicted: %v", err)
	}
	if _, err := os.Stat(pathTwo); !os.IsNotExist(err) {
		t.Fatalf("least-recently-used cache entry remains, stat error=%v", err)
	}
}
