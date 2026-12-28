package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	servermetrics "github.com/apimgr/countries/src/server/metrics"
	"github.com/redis/go-redis/v9"
)

type rateLimitKey struct {
	client string
	class  string
}

type rateLimitWindow struct {
	count        int64
	previous     int64
	windowStart  int64
	windowSecond int64
}

type rateLimitSnapshot struct {
	key          string
	class        string
	count        int64
	previous     int64
	windowStart  int64
	windowSecond int64
}

type rateLimiter struct {
	mu            sync.Mutex
	windows       map[rateLimitKey]rateLimitWindow
	lastPrunedAt  time.Time
	config        config.RateLimitConfig
	secret        []byte
	db            *sql.DB
	now           func() time.Time
	metrics       *servermetrics.Metrics
	cache         redis.UniversalClient
	cachePrefix   string
	cacheFailure  func()
	cacheRecovery func()
	seeded        map[rateLimitKey]bool
	seedMu        sync.Mutex
	pending       map[string]rateLimitSnapshot
	pendingMu     sync.Mutex
	persisted     map[string]rateLimitSnapshot
	flushMu       sync.Mutex
	flushStop     chan struct{}
	flushDone     chan struct{}
	closeOnce     sync.Once
	clientKey     func(*http.Request) string
	authRequired  func(*http.Request) bool
	authValid     func(*http.Request) bool
	authPrefix    func(*http.Request) (string, error)
}

func newRateLimiter(cfg config.RateLimitConfig, db ...*sql.DB) *rateLimiter {
	l := &rateLimiter{
		windows: make(map[rateLimitKey]rateLimitWindow),
		config:  cfg,
		now:     time.Now,
		seeded:  make(map[rateLimitKey]bool),
		pending: make(map[string]rateLimitSnapshot), persisted: make(map[string]rateLimitSnapshot),
		secret: make([]byte, 32),
	}
	if _, err := rand.Read(l.secret); err != nil {
		l.secret = []byte("countries-process-rate-limit-secret")
	}
	if len(db) > 0 {
		l.db = db[0]
	}
	l.clientKey = func(r *http.Request) string { return requestClientIP(r.RemoteAddr) }
	if l.db != nil {
		if err := database.EnsureGeneratedSecrets(context.Background(), l.db); err != nil {
			log.Printf("rate-limit installation secret unavailable")
		}
		if encoded, found, err := database.GetAppSecret(context.Background(), l.db, "installation_secret"); err == nil && found {
			if decoded, decodeErr := base64.StdEncoding.DecodeString(encoded); decodeErr == nil {
				l.secret = decoded
			}
		}
		l.flushStop = make(chan struct{})
		l.flushDone = make(chan struct{})
		go l.runRateLimitFlush()
	}
	return l
}

func (l *rateLimiter) runRateLimitFlush() {
	defer close(l.flushDone)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := l.flushPersistedCounters(context.Background()); err != nil {
				log.Printf("rate-limit counter flush failed")
			}
		case <-l.flushStop:
			return
		}
	}
}

func (l *rateLimiter) queuePersistedCounter(client, class string, state rateLimitWindow) {
	if l.db == nil {
		return
	}
	if state.windowSecond != l.classWindowSeconds(class) {
		return
	}
	key := "hmac:" + l.identityClassKey(client, class)
	l.pendingMu.Lock()
	if l.pending == nil {
		l.pending = make(map[string]rateLimitSnapshot)
	}
	snapshot := rateLimitSnapshot{
		key: key, class: class, count: state.count, previous: state.previous,
		windowStart: state.windowStart, windowSecond: state.windowSecond,
	}
	l.queueSnapshotLocked(snapshot)
	l.pendingMu.Unlock()
}

func (l *rateLimiter) flushPersistedCounters(ctx context.Context) error {
	if l.db == nil {
		return nil
	}
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.pendingMu.Lock()
	pending := make([]rateLimitSnapshot, 0, len(l.pending))
	for _, snapshot := range l.pending {
		pending = append(pending, snapshot)
	}
	l.pendingMu.Unlock()
	now := time.Now().UTC().Unix()
	err := database.Write(ctx, l.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM rate_limits WHERE window_start < ? AND updated_at < ?`, now-48*60*60, now-48*60*60); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM server_state WHERE key LIKE 'rate_limit_window:hmac:%' AND updated_at < datetime('now', '-48 hours')`); err != nil {
			return err
		}
		for _, snapshot := range pending {
			if _, err := tx.ExecContext(ctx, `INSERT INTO rate_limits (key, count, prev_count, window_start, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET count=excluded.count, prev_count=excluded.prev_count, window_start=excluded.window_start, updated_at=excluded.updated_at`, snapshot.key, snapshot.count, snapshot.previous, snapshot.windowStart, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO server_state (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, "rate_limit_window:"+snapshot.key, strconv.FormatInt(snapshot.windowSecond, 10)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	l.pendingMu.Lock()
	for _, snapshot := range pending {
		if current, ok := l.persisted[snapshot.key]; !ok || l.rateLimitSnapshotNewer(snapshot, current) {
			l.persisted[snapshot.key] = snapshot
		}
		if current, ok := l.pending[snapshot.key]; ok && !l.rateLimitSnapshotNewer(current, snapshot) {
			delete(l.pending, snapshot.key)
		}
	}
	cutoff := time.Now().Add(-48 * time.Hour).Unix()
	for key, snapshot := range l.persisted {
		if snapshot.windowStart < cutoff {
			delete(l.persisted, key)
		}
	}
	l.pendingMu.Unlock()
	return nil
}

func (l *rateLimiter) Close() error {
	if l.db == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		close(l.flushStop)
		<-l.flushDone
	})
	return l.flushPersistedCounters(context.Background())
}

func (l *rateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAllowlisted(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		ip := requestClientIP(r.RemoteAddr)
		if l.authRequired != nil && l.authRequired(r) {
			if blocked, retry, err := l.authFailureBlocked(r.Context(), ip); err != nil {
				writeRateLimitUnavailable(w)
				return
			} else if blocked {
				writeRateLimited(w, retry)
				return
			}
			if l.authValid != nil && !l.authValid(r) {
				prefixAllowed, prefixRetry := true, ""
				globalAllowed, globalRetry := true, ""
				window := time.Duration(l.config.AuthFailures.Window) * time.Second
				var err error
				if l.authPrefix != nil {
					prefix, prefixErr := l.authPrefix(r)
					if prefixErr != nil {
						writeRateLimitUnavailable(w)
						return
					}
					if prefix != "" && l.config.AuthFailures.PrefixRequests > 0 {
						prefixAllowed, prefixRetry, err = l.recordClass(r.Context(), prefix, "auth_prefix", l.now(), l.config.AuthFailures.PrefixRequests, window)
						if err != nil {
							writeRateLimitUnavailable(w)
							return
						}
					}
				}
				if l.config.AuthFailures.GlobalRequests > 0 {
					globalAllowed, globalRetry, err = l.recordClass(r.Context(), "server", "auth_global", l.now(), l.config.AuthFailures.GlobalRequests, window)
					if err != nil {
						writeRateLimitUnavailable(w)
						return
					}
				}
				allowed, retry, err := l.recordAuthFailure(r.Context(), ip)
				if err != nil {
					writeRateLimitUnavailable(w)
					return
				}
				if !prefixAllowed || !globalAllowed || !allowed {
					if !prefixAllowed {
						retry = prefixRetry
					} else if !globalAllowed {
						retry = globalRetry
					}
					writeRateLimited(w, retry)
					return
				}
			}
		} else if blocked, retry, err := l.authFailureBlocked(r.Context(), ip); err != nil {
			writeRateLimitUnavailable(w)
			return
		} else if blocked {
			writeRateLimited(w, retry)
			return
		}
		client := l.clientKey(r)
		class, rule := l.classify(r)
		allowed, retryAfter, err := l.allow(r.Context(), client, class, rule)
		if err != nil {
			writeRateLimitUnavailable(w)
			return
		}
		if !allowed {
			if l.metrics != nil {
				l.metrics.RecordRateLimit(rateLimitMetricName(class), true)
			}
			writeRateLimited(w, retryAfter)
			return
		}
		if l.metrics != nil {
			l.metrics.RecordRateLimit(rateLimitMetricName(class), false)
		}
		next.ServeHTTP(w, r)
	})
}

func writeRateLimitUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
		"ok": false, "error": "RATE_LIMIT_UNAVAILABLE", "message": "Request limits are temporarily unavailable",
	})
}

func writeRateLimited(w http.ResponseWriter, retry string) {
	w.Header().Set("Retry-After", retry)
	writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
		"ok": false, "error": "RATE_LIMITED", "message": "Too many requests",
	})
}

func (l *rateLimiter) authFailureBlocked(ctx context.Context, ip string) (bool, string, error) {
	rule := l.config.AuthFailures
	if rule.Requests <= 0 || rule.Window <= 0 {
		return false, "", nil
	}
	window := time.Duration(rule.Window) * time.Second
	if l.cache != nil {
		count, first, err := l.redisCount(ctx, ip, "auth_failures", l.now().Add(-window))
		if err == nil {
			if l.cacheRecovery != nil {
				l.cacheRecovery()
			}
			if count >= float64(rule.Requests) {
				return true, retrySeconds(first, window, l.now()), nil
			}
			return false, "", nil
		}
		l.cacheUnavailable()
	}
	now := l.now()
	if err := l.seedMemoryFromDatabase(ip, "auth_failures", now); err != nil {
		return false, "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := rateLimitKey{client: l.identityClassKey(ip, "auth_failures"), class: "auth_failures"}
	current := l.advanceCounter(l.windows[key], now, window)
	l.pruneCountersLocked(now)
	l.windows[key] = current
	l.seeded[key] = true
	if weightedCounter(current, now, window) < float64(rule.Requests) {
		return false, "", nil
	}
	return true, retryWindowBoundary(now, window), nil
}

func (l *rateLimiter) recordAuthFailure(ctx context.Context, ip string) (bool, string, error) {
	rule := l.config.AuthFailures
	if rule.Requests <= 0 || rule.Window <= 0 {
		return true, "", nil
	}
	window := time.Duration(rule.Window) * time.Second
	if l.cache != nil {
		allowed, retry, err := l.redisRecord(ctx, ip, "auth_failures", l.now(), rule.Requests-1, window)
		if err == nil {
			if l.cacheRecovery != nil {
				l.cacheRecovery()
			}
			return allowed, retry, nil
		}
		l.cacheUnavailable()
	}
	now := l.now()
	if err := l.seedMemoryFromDatabase(ip, "auth_failures", now); err != nil {
		return false, "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := rateLimitKey{client: l.identityClassKey(ip, "auth_failures"), class: "auth_failures"}
	current := l.advanceCounter(l.windows[key], now, window)
	l.pruneCountersLocked(now)
	current.count++
	l.windows[key] = current
	l.seeded[key] = true
	l.queuePersistedCounter(ip, "auth_failures", current)
	if weightedCounter(current, now, window) >= float64(rule.Requests) {
		return false, retryWindowBoundary(now, window), nil
	}
	return true, "", nil
}

func (l *rateLimiter) recordClass(ctx context.Context, client, class string, now time.Time, requests int, window time.Duration) (bool, string, error) {
	if requests <= 0 || window <= 0 {
		return true, "", nil
	}
	if l.cache != nil {
		allowed, retry, err := l.redisRecord(ctx, client, class, now, requests, window)
		if err == nil {
			if l.cacheRecovery != nil {
				l.cacheRecovery()
			}
			return allowed, retry, nil
		}
		l.cacheUnavailable()
	}
	key := rateLimitKey{client: l.identityClassKey(client, class), class: class}
	if err := l.seedMemoryFromDatabase(client, class, now); err != nil {
		return false, "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	current := l.advanceCounter(l.windows[key], now, window)
	l.pruneCountersLocked(now)
	current.count++
	l.windows[key] = current
	l.seeded[key] = true
	l.queuePersistedCounter(client, class, current)
	if weightedCounter(current, now, window) > float64(requests) {
		return false, retryWindowBoundary(now, window), nil
	}
	return true, "", nil
}

func (s *Server) rateLimitClientKey(r *http.Request) string {
	remoteIP := requestClientIP(r.RemoteAddr)
	raw := bearerValue(r)
	if raw == "" {
		return remoteIP
	}
	valid := s.validOperatorToken(raw)
	if !valid && s.db != nil {
		var err error
		if r.URL.Path == api.APIBasePath()+"/server/auth/check" {
			_, err = database.CheckOwnerToken(r.Context(), s.db, raw, time.Now())
		} else if r.Method == http.MethodHead {
			_, err = database.CheckOwnerToken(r.Context(), s.db, raw, time.Now())
		} else {
			_, err = database.LookupOwnerToken(r.Context(), s.db, raw, time.Now())
		}
		valid = err == nil
	}
	if !valid {
		return remoteIP
	}
	hash := sha256.Sum256([]byte(raw))
	return "token:" + hex.EncodeToString(hash[:])
}

func (s *Server) rateLimitAuthRequired(r *http.Request) bool {
	path := r.URL.Path
	if path == api.APIBasePath()+"/server/auth/check" {
		return true
	}
	if path == "/mcp" || path == "/api/mcp" || path == api.APIBasePath()+"/server/mcp" {
		return true
	}
	base := api.APIBasePath() + "/server/preferences/tokens"
	if strings.HasPrefix(path, base) {
		return path != base+"/primary"
	}
	switch path {
	case "/server/preferences/token/reveal", "/server/preferences/token/rotate", "/server/preferences/tokens":
		return true
	}
	return strings.HasPrefix(path, "/server/preferences/tokens/")
}

func (s *Server) rateLimitAuthValid(r *http.Request) bool {
	path := r.URL.Path
	if path == api.APIBasePath()+"/server/auth/check" {
		token := bearerValue(r)
		if s.validOperatorToken(token) {
			return true
		}
		if token == "" || s.db == nil {
			return false
		}
		_, err := database.CheckOwnerToken(r.Context(), s.db, token, time.Now())
		return err == nil
	}
	if path == "/mcp" || path == "/api/mcp" || path == api.APIBasePath()+"/server/mcp" {
		token := bearerValue(r)
		if s.validOperatorToken(token) {
			return true
		}
		if token == "" || s.db == nil {
			return false
		}
		var err error
		if r.Method == http.MethodHead {
			_, err = database.CheckOwnerToken(r.Context(), s.db, token, time.Now())
		} else {
			_, err = database.LookupOwnerToken(r.Context(), s.db, token, time.Now())
		}
		return err == nil
	}
	if strings.HasPrefix(path, "/server/preferences/") {
		cookie, err := r.Cookie(ownerTokenCookieName)
		if err != nil || s.db == nil {
			return false
		}
		var identity database.TokenIdentity
		if r.Method == http.MethodHead {
			identity, err = database.CheckOwnerToken(r.Context(), s.db, cookie.Value, time.Now())
		} else {
			identity, err = database.LookupOwnerToken(r.Context(), s.db, cookie.Value, time.Now())
		}
		return err == nil && identity.Kind == "primary"
	}
	token := bearerValue(r)
	if token == "" || s.db == nil {
		return false
	}
	var err error
	if r.Method == http.MethodHead {
		_, err = database.CheckOwnerToken(r.Context(), s.db, token, time.Now())
	} else {
		_, err = database.LookupOwnerToken(r.Context(), s.db, token, time.Now())
	}
	return err == nil
}

func (s *Server) rateLimitAuthPrefix(r *http.Request) (string, error) {
	raw := bearerValue(r)
	if strings.HasPrefix(r.URL.Path, "/server/preferences/") {
		if cookie, err := r.Cookie(ownerTokenCookieName); err == nil {
			raw = cookie.Value
		}
	}
	prefix, found, err := database.ExistingOwnerTokenPrefix(r.Context(), s.db, raw)
	if err != nil || !found {
		return "", err
	}
	return prefix, nil
}

func rateLimitMetricName(class string) string {
	switch class {
	case "read", "write", "health":
		return "per_endpoint"
	default:
		return "global"
	}
}

func (l *rateLimiter) classify(r *http.Request) (string, config.RateLimitRuleConfig) {
	if strings.HasSuffix(r.URL.Path, "/server/healthz") || r.URL.Path == "/healthz" {
		return "health", l.config.Health
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return "read", l.config.Read
	}
	return "write", l.config.Write
}

func (l *rateLimiter) allow(ctx context.Context, client, class string, rule config.RateLimitRuleConfig) (bool, string, error) {
	now := l.now()
	window := time.Duration(rule.Window) * time.Second
	if window <= 0 || rule.Requests <= 0 || l.config.GlobalBurst <= 0 {
		return true, "", nil
	}
	if l.cache != nil {
		allowed, retry, err := l.redisAllow(ctx, client, class, now, rule.Requests, window, l.config.GlobalBurst)
		if err == nil {
			if l.cacheRecovery != nil {
				l.cacheRecovery()
			}
			return allowed, retry, nil
		}
		l.cacheUnavailable()
	}
	classKey := rateLimitKey{client: l.identityClassKey(client, class), class: class}
	globalKey := rateLimitKey{client: l.identityClassKey(client, "global"), class: "global"}
	if err := l.seedMemoryFromDatabase(client, class, now); err != nil {
		return false, "", err
	}
	if err := l.seedMemoryFromDatabase(client, "global", now); err != nil {
		return false, "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	classWindow := l.advanceCounter(l.windows[classKey], now, window)
	globalWindow := l.advanceCounter(l.windows[globalKey], now, time.Minute)
	l.pruneCountersLocked(now)
	classWindow.count++
	globalWindow.count++
	l.windows[classKey] = classWindow
	l.windows[globalKey] = globalWindow
	l.seeded[classKey] = true
	l.seeded[globalKey] = true
	l.queuePersistedCounter(client, class, classWindow)
	l.queuePersistedCounter(client, "global", globalWindow)
	if weightedCounter(classWindow, now, window) > float64(rule.Requests) {
		return false, retryWindowBoundary(now, window), nil
	}
	if weightedCounter(globalWindow, now, time.Minute) > float64(l.config.GlobalBurst) {
		return false, retryWindowBoundary(now, time.Minute), nil
	}
	return true, "", nil
}

const redisSlidingWindowScript = `
local now, class_window, global_window = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local class_limit, global_limit = tonumber(ARGV[4]), tonumber(ARGV[5])
local function increment(key, window)
  local start = now - (now % window)
  local old_start = tonumber(redis.call('HGET', key, 'window_start') or start)
  local old_window = tonumber(redis.call('HGET', key, 'window_seconds') or '0')
  local count = tonumber(redis.call('HGET', key, 'count') or '0')
  local previous = tonumber(redis.call('HGET', key, 'prev_count') or '0')
  if old_window ~= window then
    count = 0
    previous = 0
    old_start = start
  elseif old_start ~= start then
    if old_start + window == start then previous = count else previous = 0 end
    count = 0
  end
  count = count + 1
  redis.call('HSET', key, 'count', count, 'prev_count', previous, 'window_start', start, 'window_seconds', window)
  redis.call('PEXPIRE', key, 172800000)
  local weighted = count + previous * (window - (now - start)) / window
  return weighted, count, previous, start, window
end
local class_weighted, class_count, class_previous, class_start, class_seconds = increment(KEYS[1], class_window)
local global_weighted, global_count, global_previous, global_start, global_seconds = increment(KEYS[2], global_window)
local allowed = class_weighted <= class_limit and global_weighted <= global_limit
local retry = 0
if not allowed then
  if class_weighted > class_limit then retry = class_window - (now - class_start)
  else retry = global_window - (now - global_start) end
end
return {allowed and 1 or 0, math.max(0, retry), class_count, class_previous, class_start, class_seconds, global_count, global_previous, global_start, global_seconds}
`

const redisClassWindowScript = `
local now, window, limit = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local start = now - (now % window)
local old_start = tonumber(redis.call('HGET', KEYS[1], 'window_start') or start)
local old_window = tonumber(redis.call('HGET', KEYS[1], 'window_seconds') or '0')
local count = tonumber(redis.call('HGET', KEYS[1], 'count') or '0')
local previous = tonumber(redis.call('HGET', KEYS[1], 'prev_count') or '0')
if old_window ~= window then
  count = 0
  previous = 0
  old_start = start
elseif old_start ~= start then
  if old_start + window == start then previous = count else previous = 0 end
  count = 0
end
count = count + 1
redis.call('HSET', KEYS[1], 'count', count, 'prev_count', previous, 'window_start', start, 'window_seconds', window)
redis.call('PEXPIRE', KEYS[1], 172800000)
local weighted = count + previous * (window - (now - start)) / window
local allowed = weighted <= limit
local retry = allowed and 0 or window - (now - start)
return {allowed and 1 or 0, math.max(0, retry), count, previous, start, window}
`

const redisReadCounterScript = `
local now, window = tonumber(ARGV[1]), tonumber(ARGV[2])
local start = now - (now % window)
local old_start = tonumber(redis.call('HGET', KEYS[1], 'window_start') or start)
local old_window = tonumber(redis.call('HGET', KEYS[1], 'window_seconds') or '0')
local count = tonumber(redis.call('HGET', KEYS[1], 'count') or '0')
local previous = tonumber(redis.call('HGET', KEYS[1], 'prev_count') or '0')
if old_window ~= window then
  count = 0
  previous = 0
  old_start = start
elseif old_start ~= start then
  if old_start + window == start then previous = count else previous = 0 end
  count = 0
end
redis.call('HSET', KEYS[1], 'count', count, 'prev_count', previous, 'window_start', start, 'window_seconds', window)
redis.call('PEXPIRE', KEYS[1], 172800000)
return {count, previous, start, window}
`

const redisMigrateEventSetScript = `
local key, now, window = KEYS[1], tonumber(ARGV[1]), tonumber(ARGV[2])
if redis.call('TYPE', key).ok ~= 'zset' then return 0 end
local start = now - (now % window)
local scores = redis.call('ZRANGEBYSCORE', key, (start - window) * 1000, (start + window) * 1000 - 1, 'WITHSCORES')
local current, previous = 0, 0
for index = 2, #scores, 2 do
  local event = math.floor(tonumber(scores[index]) / 1000)
  if event >= start then current = current + 1
  elseif event >= start - window then previous = previous + 1 end
end
local archive = key .. ':legacy:' .. start
if redis.call('EXISTS', archive) == 1 then archive = archive .. ':' .. now end
redis.call('RENAME', key, archive)
redis.call('PEXPIRE', archive, 172800000)
redis.call('HSET', key, 'count', current, 'prev_count', previous, 'window_start', start, 'window_seconds', window)
redis.call('PEXPIRE', key, 172800000)
return 1
`

const redisMergeLegacyEventSetScript = `
local source, target = KEYS[1], KEYS[2]
local now, window = tonumber(ARGV[1]), tonumber(ARGV[2])
if redis.call('TYPE', source).ok ~= 'zset' then return 0 end
local start = now - (now % window)
local function countEvents(key)
  local scores = redis.call('ZRANGEBYSCORE', key, (start - window) * 1000, (start + window) * 1000 - 1, 'WITHSCORES')
  local current, previous = 0, 0
  for index = 2, #scores, 2 do
    local event = math.floor(tonumber(scores[index]) / 1000)
    if event >= start then current = current + 1
    elseif event >= start - window then previous = previous + 1 end
  end
  return current, previous
end
local old_current, old_previous = countEvents(source)
local kind = redis.call('TYPE', target).ok
local count, previous, old_start = 0, 0, start
if kind == 'zset' then
  count, previous = countEvents(target)
  local archive = target .. ':legacy:' .. start
  if redis.call('EXISTS', archive) == 1 then archive = archive .. ':' .. now end
  redis.call('RENAME', target, archive)
  redis.call('PEXPIRE', archive, 172800000)
elseif kind == 'hash' then
  count = tonumber(redis.call('HGET', target, 'count') or '0')
  previous = tonumber(redis.call('HGET', target, 'prev_count') or '0')
  old_start = tonumber(redis.call('HGET', target, 'window_start') or start)
  local old_window = tonumber(redis.call('HGET', target, 'window_seconds') or '0')
  if old_window ~= window then
    count = 0
    previous = 0
    old_start = start
  elseif old_start ~= start then
    if old_start + window == start then previous = count else previous = 0 end
    count = 0
  end
end
count = count + old_current
previous = previous + old_previous
local archive = source .. ':legacy:' .. start
if redis.call('EXISTS', archive) == 1 then archive = archive .. ':' .. now end
redis.call('RENAME', source, archive)
redis.call('PEXPIRE', archive, 172800000)
redis.call('HSET', target, 'count', count, 'prev_count', previous, 'window_start', start, 'window_seconds', window)
redis.call('PEXPIRE', target, 172800000)
return 1
`

func (l *rateLimiter) migrateRedisEventSet(ctx context.Context, key string, now time.Time, window time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := l.cache.Eval(ctx, redisMigrateEventSetScript, []string{key}, now.Unix(), int64(window/time.Second)).Result()
	return err
}

func (l *rateLimiter) mergeLegacyRedisEventSet(ctx context.Context, source, target string, now time.Time, window time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := l.cache.Eval(ctx, redisMergeLegacyEventSetScript, []string{source, target}, now.Unix(), int64(window/time.Second)).Result()
	return err
}

func (l *rateLimiter) redisAllow(ctx context.Context, client, class string, now time.Time, classLimit int, classWindow time.Duration, globalLimit int) (bool, string, error) {
	classWindowSeconds := int64(classWindow / time.Second)
	globalWindowSeconds := int64(time.Minute / time.Second)
	classKey, globalKey := l.cacheKey(client, class), l.cacheKey(client, "global")
	if err := l.migrateRedisEventSet(ctx, classKey, now, classWindow); err != nil {
		return false, "", err
	}
	if err := l.migrateRedisEventSet(ctx, globalKey, now, time.Minute); err != nil {
		return false, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := l.cache.Eval(ctx, redisSlidingWindowScript, []string{
		classKey, globalKey,
	}, now.Unix(), classWindowSeconds, globalWindowSeconds, classLimit, globalLimit).Result()
	if err != nil {
		return false, "", err
	}
	values, ok := result.([]interface{})
	if !ok || len(values) < 10 {
		return false, "", fmt.Errorf("unexpected cache rate-limit response")
	}
	allowed := redisInt(values[0]) == 1
	l.queueRedisSnapshot(client, class, values[2:6])
	l.queueRedisSnapshot(client, "global", values[6:10])
	retry := redisInt(values[1])
	if retry < 1 {
		retry = 1
	}
	return allowed, strconv.FormatInt(retry, 10), nil
}

func (l *rateLimiter) redisRecord(ctx context.Context, client, class string, now time.Time, limit int, window time.Duration) (bool, string, error) {
	windowSeconds := int64(window / time.Second)
	key := l.cacheKey(client, class)
	if class == "reports_minute" {
		if err := l.mergeLegacyRedisEventSet(ctx, l.cacheKey(client, "reports"), key, now, window); err != nil {
			return false, "", err
		}
	}
	if err := l.migrateRedisEventSet(ctx, key, now, window); err != nil {
		return false, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := l.cache.Eval(ctx, redisClassWindowScript, []string{key}, now.Unix(), windowSeconds, limit).Result()
	if err != nil {
		return false, "", err
	}
	values, ok := result.([]interface{})
	if !ok || len(values) < 6 {
		return false, "", fmt.Errorf("unexpected cache rate-limit response")
	}
	l.queueRedisSnapshot(client, class, values[2:6])
	retry := redisInt(values[1])
	if retry < 1 {
		retry = 1
	}
	return redisInt(values[0]) == 1, strconv.FormatInt(retry, 10), nil
}

func (l *rateLimiter) redisCount(ctx context.Context, client, class string, cutoff time.Time) (float64, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	now := l.now()
	window := now.Sub(cutoff)
	windowSeconds := int64(window / time.Second)
	if windowSeconds <= 0 {
		return 0, time.Time{}, nil
	}
	key := l.cacheKey(client, class)
	if err := l.migrateRedisEventSet(ctx, key, now, window); err != nil {
		return 0, time.Time{}, err
	}
	values, err := l.cache.Eval(ctx, redisReadCounterScript, []string{key}, now.Unix(), windowSeconds).Result()
	if err != nil {
		return 0, time.Time{}, err
	}
	items, ok := values.([]interface{})
	if !ok || len(items) < 4 {
		return 0, time.Time{}, fmt.Errorf("unexpected cache counter response")
	}
	current, previous, start, seconds := redisInt(items[0]), redisInt(items[1]), redisInt(items[2]), redisInt(items[3])
	l.queueRedisSnapshot(client, class, items)
	state := rateLimitWindow{count: current, previous: previous, windowStart: start, windowSecond: seconds}
	return weightedCounter(state, now, window), time.Unix(start, 0), nil
}

func (l *rateLimiter) queueRedisSnapshot(client, class string, values []interface{}) {
	if len(values) < 4 {
		return
	}
	key := "hmac:" + l.identityClassKey(client, class)
	snapshot := rateLimitSnapshot{key: key, class: class, count: redisInt(values[0]), previous: redisInt(values[1]), windowStart: redisInt(values[2]), windowSecond: redisInt(values[3])}
	if snapshot.windowSecond != l.classWindowSeconds(class) {
		return
	}
	l.pendingMu.Lock()
	if l.pending == nil {
		l.pending = make(map[string]rateLimitSnapshot)
	}
	l.queueSnapshotLocked(snapshot)
	l.pendingMu.Unlock()
}

func (l *rateLimiter) classWindow(class string) time.Duration {
	switch class {
	case "read":
		return time.Duration(l.config.Read.Window) * time.Second
	case "write":
		return time.Duration(l.config.Write.Window) * time.Second
	case "health":
		return time.Duration(l.config.Health.Window) * time.Second
	case "strict":
		return time.Duration(l.config.Strict.Window) * time.Second
	case "auth_failures", "auth_prefix", "auth_global":
		return time.Duration(l.config.AuthFailures.Window) * time.Second
	case "reports_minute":
		return time.Minute
	case "reports_burst":
		return 10 * time.Second
	default:
		return time.Minute
	}
}

func (l *rateLimiter) classWindowSeconds(class string) int64 {
	return int64(l.classWindow(class) / time.Second)
}

func (l *rateLimiter) rateLimitSnapshotNewer(candidate, current rateLimitSnapshot) bool {
	if candidate.windowSecond != current.windowSecond {
		configured := l.classWindowSeconds(candidate.class)
		if candidate.windowSecond == configured {
			return true
		}
		if current.windowSecond == configured {
			return false
		}
		return candidate.windowStart > current.windowStart
	}
	if candidate.windowStart != current.windowStart {
		return candidate.windowStart > current.windowStart
	}
	if candidate.count != current.count {
		return candidate.count > current.count
	}
	return candidate.previous > current.previous
}

func (l *rateLimiter) queueSnapshotLocked(snapshot rateLimitSnapshot) {
	if l.pending == nil {
		l.pending = make(map[string]rateLimitSnapshot)
	}
	if l.persisted == nil {
		l.persisted = make(map[string]rateLimitSnapshot)
	}
	if current, ok := l.pending[snapshot.key]; ok && !l.rateLimitSnapshotNewer(snapshot, current) {
		return
	}
	if current, ok := l.persisted[snapshot.key]; ok && !l.rateLimitSnapshotNewer(snapshot, current) {
		return
	}
	l.pending[snapshot.key] = snapshot
}

func (l *rateLimiter) cacheKey(client, class string) string {
	prefix := strings.TrimSpace(l.cachePrefix)
	if prefix == "" {
		prefix = "countries:"
	}
	if !strings.HasSuffix(prefix, ":") {
		prefix += ":"
	}
	return prefix + "rate:{" + l.identityKey(client) + "):" + l.identityClassKey(client, class)
}

func (l *rateLimiter) identityKey(client string) string {
	key := l.secret
	if len(key) == 0 {
		fallback := sha256.Sum256([]byte("countries-rate-limit-fallback"))
		key = fallback[:]
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(client))
	return hex.EncodeToString(mac.Sum(nil))
}

func (l *rateLimiter) identityClassKey(client, class string) string {
	key := l.secret
	if len(key) == 0 {
		fallback := sha256.Sum256([]byte("countries-rate-limit-fallback"))
		key = fallback[:]
	}
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s\x00%s", client, class)
	return hex.EncodeToString(mac.Sum(nil))
}

func (l *rateLimiter) cacheUnavailable() {
	if l.cacheFailure != nil {
		l.cacheFailure()
	}
}

func (l *rateLimiter) seedMemoryFromDatabase(client, class string, now time.Time) error {
	if l.db == nil {
		return nil
	}
	l.seedMu.Lock()
	defer l.seedMu.Unlock()
	keys := []rateLimitKey{{client: l.identityClassKey(client, class), class: class}, {client: l.identityClassKey(client, "global"), class: "global"}}
	for _, key := range keys {
		l.mu.Lock()
		if l.seeded[key] {
			l.mu.Unlock()
			continue
		}
		l.seeded[key] = true
		l.mu.Unlock()
		window := l.classWindow(key.class)
		if window <= 0 {
			l.mu.Lock()
			delete(l.seeded, key)
			l.mu.Unlock()
			continue
		}
		state := rateLimitWindow{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		digestKey := "hmac:" + key.client
		legacyDigests := []string{key.client}
		if key.class == "reports_minute" {
			legacyDigests = append(legacyDigests, l.identityClassKey(client, "reports"))
		}
		err := database.Write(ctx, l.db, func(tx *sql.Tx) error {
			var storedStart, storedWindow int64
			err := tx.QueryRowContext(ctx, `SELECT count, prev_count, window_start FROM rate_limits WHERE key = ?`, digestKey).Scan(&state.count, &state.previous, &storedStart)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil {
				var storedWindowText string
				windowErr := tx.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, "rate_limit_window:"+digestKey).Scan(&storedWindowText)
				if windowErr != nil && windowErr != sql.ErrNoRows {
					return windowErr
				}
				if windowErr == nil {
					storedWindow, _ = strconv.ParseInt(storedWindowText, 10, 64)
				}
			}
			state.windowSecond = int64(window / time.Second)
			start := fixedWindowStart(now, window)
			if err == nil && storedWindow == state.windowSecond {
				state.windowStart = storedStart
				state = l.advanceCounter(state, now, window)
			} else {
				state.count = 0
				state.previous = 0
				state.windowStart = start
			}
			var oldKeys []string
			for _, digest := range legacyDigests {
				prefix := "hmac:" + digest + ":"
				upperBound := strings.TrimSuffix(prefix, ":") + ";"
				rows, err := tx.QueryContext(ctx, `SELECT key, count, window_start FROM rate_limits WHERE key >= ? AND key < ? ORDER BY window_start`, prefix, upperBound)
				if err != nil {
					return err
				}
				for rows.Next() {
					var oldKey string
					var count, timestamp int64
					if err := rows.Scan(&oldKey, &count, &timestamp); err != nil {
						_ = rows.Close()
						return err
					}
					oldKeys = append(oldKeys, oldKey)
					if timestamp >= start {
						state.count += count
					} else if timestamp >= start-state.windowSecond {
						state.previous += count
					}
				}
				if err := rows.Err(); err != nil {
					_ = rows.Close()
					return err
				}
				if err := rows.Close(); err != nil {
					return err
				}
			}
			state.windowStart = start
			for _, oldKey := range oldKeys {
				if _, err := tx.ExecContext(ctx, `UPDATE rate_limits SET key = ? WHERE key = ?`, "legacy:"+oldKey, oldKey); err != nil {
					return err
				}
			}
			return nil
		})
		cancel()
		if err != nil {
			l.mu.Lock()
			delete(l.seeded, key)
			l.mu.Unlock()
			log.Printf("rate-limit fallback seed failed: category=%s", key.class)
			return fmt.Errorf("rate-limit fallback state unavailable for %s", key.class)
		}
		l.mu.Lock()
		l.windows[key] = state
		l.mu.Unlock()
		l.queuePersistedCounter(client, key.class, state)
	}
	return nil
}

func redisInt(value interface{}) int64 {
	switch number := value.(type) {
	case int64:
		return number
	case int:
		return int64(number)
	case string:
		parsed, _ := strconv.ParseInt(number, 10, 64)
		return parsed
	case []byte:
		parsed, _ := strconv.ParseInt(string(number), 10, 64)
		return parsed
	default:
		return 0
	}
}

func (l *rateLimiter) advanceCounter(current rateLimitWindow, now time.Time, window time.Duration) rateLimitWindow {
	seconds := int64(window / time.Second)
	if seconds < 1 {
		return rateLimitWindow{}
	}
	start := fixedWindowStart(now, window)
	if current.windowStart == 0 {
		current.windowStart = start
		current.windowSecond = seconds
	} else if current.windowStart != start || current.windowSecond != seconds {
		if current.windowSecond == seconds && current.windowStart+seconds == start {
			current.previous = current.count
		} else {
			current.previous = 0
		}
		current.count = 0
		current.windowStart = start
		current.windowSecond = seconds
	}
	return current
}

func (l *rateLimiter) pruneCountersLocked(now time.Time) {
	if !l.lastPrunedAt.IsZero() && now.Sub(l.lastPrunedAt) < time.Minute {
		return
	}
	cutoff := now.Add(-48 * time.Hour).Unix()
	for key, state := range l.windows {
		if state.windowStart < cutoff {
			delete(l.windows, key)
			delete(l.seeded, key)
		}
	}
	for key := range l.seeded {
		if _, ok := l.windows[key]; !ok {
			delete(l.seeded, key)
		}
	}
	l.lastPrunedAt = now
}

func fixedWindowStart(now time.Time, window time.Duration) int64 {
	seconds := int64(window / time.Second)
	if seconds < 1 {
		return now.Unix()
	}
	unix := now.Unix()
	return unix - unix%seconds
}

func weightedCounter(state rateLimitWindow, now time.Time, window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	seconds := float64(window / time.Second)
	if seconds <= 0 {
		return 0
	}
	elapsed := float64(now.Unix() - state.windowStart)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > seconds {
		elapsed = seconds
	}
	return float64(state.count) + float64(state.previous)*(seconds-elapsed)/seconds
}

func retryWindowBoundary(now time.Time, window time.Duration) string {
	if window <= 0 {
		return "1"
	}
	remaining := window - time.Duration(now.UnixNano()%int64(window))
	seconds := int64(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return strconv.FormatInt(seconds, 10)
}

func requestClientIP(remoteAddr string) string {
	if remoteAddr == "tor" || strings.HasPrefix(remoteAddr, "tor:") {
		return remoteAddr
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		remoteAddr = host
	}
	if ip := net.ParseIP(remoteAddr); ip != nil {
		return ip.String()
	}
	return "unknown"
}

func torCircuitIdentity(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		remoteAddr = host
	}
	ip := net.ParseIP(remoteAddr).To16()
	if ip == nil || ip.To4() != nil {
		return ""
	}
	return "tor:" + hex.EncodeToString(ip[12:16])
}

func retrySeconds(first time.Time, window time.Duration, now time.Time) string {
	remaining := first.Add(window).Sub(now)
	seconds := int(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return strconv.Itoa(seconds)
}
