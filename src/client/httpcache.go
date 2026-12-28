package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type cliCacheEntry struct {
	Server       string      `json:"server"`
	TokenHash    string      `json:"token_hash"`
	Status       int         `json:"status"`
	Header       http.Header `json:"header"`
	Body         []byte      `json:"body"`
	FreshUntil   time.Time   `json:"fresh_until"`
	LastAccess   int64       `json:"last_access,omitempty"`
	ETag         string      `json:"etag,omitempty"`
	LastModified string      `json:"last_modified,omitempty"`
}

type cliResponseCache struct {
	dir     string
	ttl     time.Duration
	maxSize int64
}

var cacheSizePattern = regexp.MustCompile(`(?i)^([1-9][0-9]*)(B|KB|MB|GB)?$`)

func parseClientCacheSize(value string) (int64, error) {
	match := cacheSizePattern.FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 3 {
		return 0, errors.New("cache.max_size must be a positive byte size such as 100MB")
	}
	amount, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, errors.New("cache.max_size is too large")
	}
	multiplier := int64(1)
	switch strings.ToUpper(match[2]) {
	case "KB":
		multiplier = 1024
	case "MB":
		multiplier = 1024 * 1024
	case "GB":
		multiplier = 1024 * 1024 * 1024
	}
	if amount > int64(^uint64(0)>>1)/multiplier {
		return 0, errors.New("cache.max_size is too large")
	}
	return amount * multiplier, nil
}

func newCLIResponseCache(cacheDir string, ttl time.Duration, maxSize int64) *cliResponseCache {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &cliResponseCache{dir: filepath.Join(cacheDir, "http"), ttl: ttl, maxSize: maxSize}
}

func (cache *cliResponseCache) Do(ctx context.Context, client *http.Client, request *http.Request, retries int, retryDelay time.Duration, token string) (*http.Response, error) {
	requestNoStore := cacheNoStore(request.Header)
	if requestNoStore && request.Method == http.MethodGet {
		return clientDoWithRetry(ctx, client, request, retries, retryDelay)
	}
	if request.Method != http.MethodGet {
		response, err := clientDoWithRetry(ctx, client, request, retries, retryDelay)
		if err == nil && response.StatusCode >= 200 && response.StatusCode < 300 && request.Method != http.MethodHead {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
			closeErr := response.Body.Close()
			if readErr != nil || closeErr != nil {
				return nil, errors.Join(readErr, closeErr)
			}
			if invalidateErr := cache.invalidate(request.URL, token); invalidateErr != nil {
				return nil, invalidateErr
			}
			response.Body = io.NopCloser(bytes.NewReader(body))
		}
		return response, err
	}
	if err := cache.ensureDirectory(); err != nil {
		return clientDoWithRetry(ctx, client, request, retries, retryDelay)
	}
	_, entryPath, tokenHash := cache.key(request, token)
	entry, found := cache.read(entryPath)
	if found && time.Now().Before(entry.FreshUntil) {
		entry.LastAccess = time.Now().UnixNano()
		if cache.write(entryPath, entry) != nil {
			lastAccess := time.Unix(0, entry.LastAccess)
			_ = os.Chtimes(entryPath, lastAccess, lastAccess)
		}
		return responseFromCache(request, entry), nil
	}
	current := request.Clone(ctx)
	if found {
		if entry.ETag != "" {
			current.Header.Set("If-None-Match", entry.ETag)
		} else if entry.LastModified != "" {
			current.Header.Set("If-Modified-Since", entry.LastModified)
		}
	}
	response, err := clientDoWithRetry(ctx, client, current, retries, retryDelay)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	if response.StatusCode == http.StatusNotModified && found {
		entry.Header = mergeCacheHeaders(entry.Header, response.Header)
		entry.FreshUntil = cacheFreshUntil(entry.Header, cache.ttl, time.Now())
		entry.LastAccess = time.Now().UnixNano()
		entry.ETag = entry.Header.Get("ETag")
		entry.LastModified = entry.Header.Get("Last-Modified")
		if cacheNoStore(entry.Header) {
			_ = os.Remove(entryPath)
		} else {
			_ = cache.write(entryPath, entry)
		}
		return responseFromCache(request, entry), nil
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	if response.StatusCode == http.StatusOK && (requestNoStore || cacheNoStore(response.Header) || !cacheVarySupported(response.Header)) {
		_ = os.Remove(entryPath)
	}
	if response.StatusCode == http.StatusOK && len(body) <= maxResponseBytes && !requestNoStore && !cacheNoStore(response.Header) && cacheVarySupported(response.Header) {
		entry = cliCacheEntry{
			Server:       request.URL.Scheme + "://" + request.URL.Host,
			TokenHash:    tokenHash,
			Status:       response.StatusCode,
			Header:       response.Header.Clone(),
			Body:         append([]byte(nil), body...),
			FreshUntil:   cacheFreshUntil(response.Header, cache.ttl, time.Now()),
			LastAccess:   time.Now().UnixNano(),
			ETag:         response.Header.Get("ETag"),
			LastModified: response.Header.Get("Last-Modified"),
		}
		if cache.write(entryPath, entry) == nil {
			_ = cache.evict()
		}
	}
	return response, nil
}

func (cache *cliResponseCache) key(request *http.Request, token string) (string, string, string) {
	tokenDigest := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(tokenDigest[:])
	keyValue, _ := json.Marshal([]string{request.Method, request.URL.String(), request.Header.Get("Accept"), request.Header.Get("Accept-Language"), tokenHash})
	digest := sha256.Sum256(keyValue)
	key := hex.EncodeToString(digest[:])
	return key, filepath.Join(cache.dir, key+".json"), tokenHash
}

func (cache *cliResponseCache) read(path string) (cliCacheEntry, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		if err == nil || !os.IsNotExist(err) {
			_ = os.Remove(path)
		}
		return cliCacheEntry{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			_ = os.Remove(path)
		}
		return cliCacheEntry{}, false
	}
	var entry cliCacheEntry
	if json.Unmarshal(data, &entry) != nil || entry.Status != http.StatusOK || entry.Header == nil || entry.FreshUntil.IsZero() {
		_ = os.Remove(path)
		return cliCacheEntry{}, false
	}
	return entry, true
}

func (cache *cliResponseCache) write(path string, entry cliCacheEntry) error {
	if err := cache.ensureDirectory(); err != nil {
		return err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(cache.dir, ".http-cache-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return replaceCacheEntry(temporary, path)
}

func (cache *cliResponseCache) ensureDirectory() error {
	if err := os.MkdirAll(cache.dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(cache.dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return os.ErrPermission
	}
	return os.Chmod(cache.dir, 0o700)
}

func (cache *cliResponseCache) invalidate(serverURL *url.URL, token string) error {
	if serverURL == nil {
		return nil
	}
	if err := cache.ensureDirectory(); err != nil {
		return err
	}
	entries, err := os.ReadDir(cache.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(digest[:])
	server := serverURL.Scheme + "://" + serverURL.Host
	for _, item := range entries {
		if item.IsDir() || filepath.Ext(item.Name()) != ".json" {
			continue
		}
		path := filepath.Join(cache.dir, item.Name())
		entry, ok := cache.read(path)
		if ok && entry.Server == server && entry.TokenHash == tokenHash {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

func (cache *cliResponseCache) evict() error {
	if cache.maxSize <= 0 {
		return nil
	}
	entries, err := os.ReadDir(cache.dir)
	if err != nil {
		return err
	}
	type cacheFile struct {
		path       string
		size       int64
		lastAccess time.Time
	}
	files := make([]cacheFile, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(cache.dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		lastAccess := info.ModTime()
		if cached, ok := cache.read(path); ok && cached.LastAccess != 0 {
			lastAccess = time.Unix(0, cached.LastAccess)
		}
		files = append(files, cacheFile{path: path, size: info.Size(), lastAccess: lastAccess})
		total += info.Size()
	}
	for len(files) > 0 && total > cache.maxSize {
		oldest := 0
		for index := 1; index < len(files); index++ {
			if files[index].lastAccess.Before(files[oldest].lastAccess) {
				oldest = index
			}
		}
		file := files[oldest]
		if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		total -= file.size
		files = append(files[:oldest], files[oldest+1:]...)
	}
	return nil
}

func responseFromCache(request *http.Request, entry cliCacheEntry) *http.Response {
	return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Header: entry.Header.Clone(), Body: io.NopCloser(bytes.NewReader(entry.Body)), Request: request}
}

func cacheNoStore(header http.Header) bool {
	for _, directive := range strings.Split(header.Get("Cache-Control"), ",") {
		if strings.EqualFold(strings.TrimSpace(strings.SplitN(directive, "=", 2)[0]), "no-store") {
			return true
		}
	}
	return false
}

func cacheVarySupported(header http.Header) bool {
	for _, value := range header.Values("Vary") {
		for _, name := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "", "accept", "accept-language", "authorization":
			default:
				return false
			}
		}
	}
	return true
}

func cacheFreshUntil(header http.Header, fallback time.Duration, now time.Time) time.Time {
	for _, directive := range strings.Split(header.Get("Cache-Control"), ",") {
		parts := strings.SplitN(strings.TrimSpace(directive), "=", 2)
		if strings.EqualFold(parts[0], "no-cache") {
			return now
		}
		if strings.EqualFold(parts[0], "max-age") && len(parts) == 2 {
			seconds, err := strconv.Atoi(strings.Trim(strings.TrimSpace(parts[1]), `"`))
			if err == nil && seconds >= 0 {
				age, _ := strconv.Atoi(header.Get("Age"))
				return now.Add(time.Duration(seconds-age) * time.Second)
			}
		}
	}
	if expires, err := http.ParseTime(header.Get("Expires")); err == nil {
		return expires
	}
	return now.Add(fallback)
}

func mergeCacheHeaders(original, update http.Header) http.Header {
	merged := original.Clone()
	for key, values := range update {
		merged.Del(key)
		for _, value := range values {
			merged.Add(key, value)
		}
	}
	return merged
}
