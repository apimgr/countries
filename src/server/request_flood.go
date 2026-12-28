package server

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/apimgr/countries/src/database"
)

type requestFloodHit struct {
	at    time.Time
	class string
}

const requestFloodWindow = time.Minute

func (s *Server) requestFloodMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAllowlisted(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		class, rule := s.rateLimiter.classify(r)
		now := time.Now()
		if token := bearerValue(r); token != "" && s.validRequestFloodToken(r, token) {
			digest := sha256.Sum256([]byte(token))
			key := "token:" + hex.EncodeToString(digest[:])
			tokenHash := hex.EncodeToString(digest[:])
			prefixCorrelation := tokenPrefixCorrelation(token)
			if s.db != nil {
				blocked, retryAfter, err := database.CheckAPIAbuseThrottle(r.Context(), s.db, tokenHash, now)
				if err != nil {
					writeRateLimitUnavailable(w)
					return
				}
				if blocked {
					writeRateLimited(w, strconv.Itoa(retryAfter))
					return
				}
			}
			flooded, triggered := s.recordFloodRequest(key, class, rule.Requests, rule.Window, 0, now)
			if flooded {
				if triggered {
					alert := true
					if s.db != nil {
						blocked, shouldAlert, err := database.StartAPIAbuseThrottle(r.Context(), s.db, tokenHash, now)
						if err != nil {
							writeRateLimitUnavailable(w)
							return
						}
						if !blocked {
							writeRateLimited(w, "900")
							return
						}
						alert = shouldAlert
					}
					if alert {
						s.recordAudit(r, "abuse", "abuse.api_abuse", "token", prefixCorrelation, map[string]any{"class": class, "window_seconds": int(requestFloodWindow.Seconds()), "throttle_seconds": 900, "token_prefix_sha256": prefixCorrelation}, true)
						if s.notificationManager != nil {
							manager := s.notificationManager
							digestText := prefixCorrelation
							go func() {
								if err := manager.Notify("security_alert", map[string]string{"event": "Abuse Detection", "reason": "api_abuse", "details": "A valid token exceeded the fixed endpoint-class abuse threshold: " + digestText}); err != nil {
									log.Printf("WARN: API abuse alert delivery failed: %v", err)
								}
							}()
						}
					}
				}
				writeRateLimited(w, "900")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if s.db == nil {
			next.ServeHTTP(w, r)
			return
		}
		addr, err := netip.ParseAddr(requestClientIP(r.RemoteAddr))
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		addr = addr.Unmap()
		flooded, triggered := s.recordFloodRequest(addr.String(), class, rule.Requests, rule.Window, s.config.Limit.GlobalBurst, now)
		if flooded {
			if !triggered {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "FORBIDDEN", "message": "Request is blocked"})
				return
			}
			expiresAt := now.Add(time.Hour).UTC()
			block := database.IPBlock{IP: addr.String(), Type: database.BlockTypeTemporary, Reason: "request_flood", BlockedAt: now.UTC(), ExpiresAt: &expiresAt, OffenseCount: 1, AutoBlocked: true}
			if err := database.AddIPBlock(r.Context(), s.db, block); err != nil {
				writeRateLimitUnavailable(w)
				return
			}
			s.recordAudit(r, "abuse", "abuse.request_flood", "ip", addr.String(), map[string]any{"window_seconds": int(requestFloodWindow.Seconds()), "block_duration_seconds": int(time.Hour.Seconds())}, true)
			s.recordAudit(r, "security", "security.ip_blocked", "ip", addr.String(), map[string]any{"reason": "request_flood", "duration": "1h"}, true)
			if s.notificationManager != nil {
				manager := s.notificationManager
				ip := addr.String()
				go func() {
					if err := manager.Notify("security_alert", map[string]string{"event": "Abuse Detection", "ip": ip, "reason": "request_flood", "details": "Request flood exceeded the fixed abuse threshold"}); err != nil {
						log.Printf("WARN: request flood alert delivery failed: %v", err)
					}
				}()
			}
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "FORBIDDEN", "message": "Request is blocked"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tokenPrefixCorrelation(token string) string {
	prefix := token
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	digest := sha256.Sum256([]byte(prefix))
	return hex.EncodeToString(digest[:])[:8]
}

func (s *Server) validRequestFloodToken(r *http.Request, token string) bool {
	if s.validOperatorToken(token) {
		return true
	}
	if s.db == nil {
		return false
	}
	_, err := database.CheckOwnerToken(r.Context(), s.db, token, time.Now())
	return err == nil
}

func (s *Server) recordFloodRequest(ip, class string, classLimit int, classWindow int, globalBurst int, now time.Time) (bool, bool) {
	s.floodMu.Lock()
	defer s.floodMu.Unlock()
	cutoff := now.Add(-requestFloodWindow)
	hits := s.floodRequests[ip][:0]
	for _, hit := range s.floodRequests[ip] {
		if hit.at.After(cutoff) {
			hits = append(hits, hit)
		}
	}
	hits = append(hits, requestFloodHit{at: now, class: class})
	s.floodRequests[ip] = hits
	if len(s.floodRequests) > 10000 {
		for key, values := range s.floodRequests {
			if len(values) == 0 || !values[len(values)-1].at.After(cutoff) {
				delete(s.floodRequests, key)
			}
		}
		for len(s.floodRequests) > 10000 {
			oldestIP := ""
			var oldest time.Time
			for key, values := range s.floodRequests {
				if len(values) > 0 && (oldestIP == "" || values[len(values)-1].at.Before(oldest)) {
					oldestIP, oldest = key, values[len(values)-1].at
				}
			}
			if oldestIP == "" {
				break
			}
			delete(s.floodRequests, oldestIP)
		}
	}
	if classLimit > 0 && classWindow > 0 {
		limit := (classLimit*60 + classWindow - 1) / classWindow * 10
		count := 0
		for _, hit := range hits {
			if hit.class == class {
				count++
			}
		}
		if count > limit {
			return true, count == limit+1
		}
	}
	if globalBurst > 0 && len(hits) > globalBurst*10 {
		limit := globalBurst * 10
		return true, len(hits) == limit+1
	}
	return false, false
}
