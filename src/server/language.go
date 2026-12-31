package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/database"
)

type languageOption struct {
	Code       string
	NativeName string
}

func configuredTimeZone() *time.Location {
	name := strings.TrimSpace(os.Getenv("TZ"))
	if name == "" {
		name = "America/New_York"
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		zone, _ = time.LoadLocation("America/New_York")
	}
	if zone == nil {
		return time.UTC
	}
	return zone
}

func (s *Server) requestTimeZoneMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zone := s.timeZone
		host := strings.ToLower(strings.TrimSpace(r.Host))
		if parsedHost, _, err := net.SplitHostPort(host); err == nil {
			host = parsedHost
		}
		if strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".b32.i2p") {
			zone = time.UTC
		}
		next.ServeHTTP(w, i18n.WithTimeZone(r, zone))
	})
}

func nextTheme(theme string) string {
	switch theme {
	case "dark":
		return "light"
	case "light":
		return "auto"
	default:
		return "dark"
	}
}

func languagePreference(r *http.Request) string {
	if requestPrivacySignal(r) != "" {
		return "auto"
	}
	if cookie, err := r.Cookie("lang"); err == nil && i18n.IsSupported(cookie.Value) {
		return strings.ToLower(cookie.Value)
	}
	return "auto"
}

func (s *Server) pageContext(w http.ResponseWriter, r *http.Request, path string) map[string]interface{} {
	lang := s.languageForRequest(w, r)
	csrf := s.csrfToken(w, r, strings.HasPrefix(s.reportOrigin(r), "https://"))
	health := s.buildHealthResponse()
	return map[string]interface{}{
		"AppName": s.appName(),
		"Version": health.Version, "BuildDate": health.Build.Date,
		"RepositoryURL": "https://github.com/apimgr/countries",
		"TorEnabled":    health.Features.Tor.Enabled, "TorRunning": health.Features.Tor.Running,
		"OnionAddress": health.Features.Tor.Hostname,
		"I2PEnabled":   health.Features.I2P.Enabled, "I2PRunning": health.Features.I2P.Running,
		"I2PAddress": health.Features.I2P.Hostname, "I2PExpose": s.config.Server.I2P.Expose,
		"Lang": lang, "Dir": i18n.Direction(lang), "Languages": languageOptions(),
		"Theme": s.themeForRequest(r), "Path": path, "URLPrefix": s.requestURLPrefix(r), "APIBasePath": s.requestURLPrefix(r) + api.APIBasePath(), "CSRFToken": csrf, "Request": r,
		"HasConsentCookie":   s.hasConsentCookie(r),
		"ConsentRequired":    r.URL.Query().Get("consent_required") == "1",
		"LanguagePreference": languagePreference(r), "DetectedLanguageName": i18n.NativeName(lang),
	}
}

func (s *Server) appName() string {
	if name := strings.TrimSpace(s.config.Server.Branding.Title); name != "" {
		return name
	}
	return "Countries API"
}

func (s *Server) hasConsentCookie(r *http.Request) bool {
	return readCookieConsent(r).Essential
}

const csrfCookieName = "countries_csrf"

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request, _ bool) string {
	if cookie, err := r.Cookie(csrfCookieName); err == nil && s.validCSRFValue(r, cookie.Value) {
		if r.Method == http.MethodGet {
			s.setCSRFCookie(w, r, cookie.Value)
		}
		return cookie.Value
	}
	if r.Method == http.MethodHead {
		return strings.Repeat("x", 108)
	}
	if r.Method != http.MethodGet && !(r.Method == http.MethodPost && isSetupEntryPath(r.URL.Path)) {
		return ""
	}
	secret := s.csrfTokenSecret()
	if len(secret) != 32 {
		return ""
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	nonceValue := base64.RawURLEncoding.EncodeToString(nonce)
	token := nonceValue + "." + hex.EncodeToString(csrfMAC(secret, nonceValue))
	s.setCSRFCookie(w, r, token)
	return token
}

func (s *Server) setCSRFCookie(w http.ResponseWriter, r *http.Request, value string) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookieName, Value: value, Path: "/", MaxAge: 30 * 24 * 60 * 60,
		SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), HttpOnly: false,
	})
}

func (s *Server) rotateCSRFCookie(w http.ResponseWriter, r *http.Request) {
	secret := s.csrfTokenSecret()
	if len(secret) != 32 {
		return
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return
	}
	nonceValue := base64.RawURLEncoding.EncodeToString(nonce)
	s.setCSRFCookie(w, r, nonceValue+"."+hex.EncodeToString(csrfMAC(secret, nonceValue)))
}

func (s *Server) validCSRF(r *http.Request) bool {
	if !isStateChangingMethod(r.Method) || isBackendOrCompatPath(r.URL.Path) || r.Header.Get("Authorization") != "" {
		return true
	}
	reason := "no_cookie"
	valid := false
	cookie, err := r.Cookie(csrfCookieName)
	if err == nil {
		reason = "bad_signature"
		submitted := r.Header.Get("X-CSRF-Token")
		if submitted == "" {
			if formErr := r.ParseForm(); formErr != nil {
				reason = "no_field"
			} else {
				submitted = r.PostForm.Get("csrf_token")
			}
		}
		if submitted == "" {
			reason = "no_field"
		} else if len(submitted) != len(cookie.Value) || subtle.ConstantTimeCompare([]byte(submitted), []byte(cookie.Value)) != 1 {
			reason = "mismatch"
		} else {
			valid = s.validCSRFValue(r, cookie.Value)
		}
	}
	if !valid {
		s.recordAudit(r, "security", "security.csrf_failure", "endpoint", r.URL.Path, map[string]any{"reason": reason}, false)
	}
	return valid
}

func (s *Server) validCSRFValue(_ *http.Request, value string) bool {
	nonceValue, macValue, ok := strings.Cut(value, ".")
	if !ok || nonceValue == "" || strings.Contains(macValue, ".") {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(nonceValue)
	if err != nil || len(nonce) != 32 || base64.RawURLEncoding.EncodeToString(nonce) != nonceValue {
		return false
	}
	providedMAC, err := hex.DecodeString(macValue)
	if err != nil || len(providedMAC) != sha256.Size || hex.EncodeToString(providedMAC) != macValue {
		return false
	}
	for _, secret := range s.csrfTokenSecrets() {
		expected := csrfMAC(secret, nonceValue)
		if subtle.ConstantTimeCompare(expected, providedMAC) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) csrfTokenSecret() []byte {
	if s.db == nil {
		return nil
	}
	encoded, found, err := database.GetAppSecret(context.Background(), s.db, "csrf_token_secret")
	if err != nil || !found {
		return nil
	}
	secret, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(secret) != 32 {
		return nil
	}
	return secret
}

func (s *Server) csrfTokenSecrets() [][]byte {
	current := s.csrfTokenSecret()
	if len(current) != 32 || s.db == nil {
		if len(current) == 32 {
			return [][]byte{current}
		}
		return nil
	}
	encoded, found, err := database.GetAppSecret(context.Background(), s.db, "csrf_token_secret_previous")
	if err != nil || !found {
		return [][]byte{current}
	}
	previousUntilValue, found, err := database.GetAppSecret(context.Background(), s.db, "csrf_token_secret_previous_until")
	if err != nil || !found {
		return [][]byte{current}
	}
	previousUntil, err := time.Parse(time.RFC3339Nano, previousUntilValue)
	if err != nil || !time.Now().Before(previousUntil) {
		return [][]byte{current}
	}
	previous, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(previous) != 32 {
		return [][]byte{current}
	}
	return [][]byte{current, previous}
}

func ownerCookieValue(r *http.Request) string {
	cookie, err := r.Cookie(ownerTokenCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func csrfMAC(secret []byte, nonce string) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("csrf-v1|" + nonce))
	return mac.Sum(nil)
}

func languageOptions() []languageOption {
	languages := make([]languageOption, 0, len(i18n.Languages()))
	for _, code := range i18n.Languages() {
		languages = append(languages, languageOption{Code: code, NativeName: i18n.NativeName(code)})
	}
	return languages
}

func (s *Server) languageForRequest(w http.ResponseWriter, r *http.Request) string {
	if query := r.URL.Query().Get("lang"); query != "" {
		lang := strings.ToLower(strings.TrimSpace(query))
		if !i18n.IsSupported(lang) {
			return "en"
		}
		if r.Method != http.MethodHead && s.preferencesConsentAccepted(r) && requestPrivacySignal(r) == "" {
			http.SetCookie(w, &http.Cookie{
				Name: "lang", Value: lang, Path: "/", MaxAge: 365 * 24 * 60 * 60,
				HttpOnly: true, Secure: r.TLS != nil || (s.isTrustedPeer(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")), SameSite: http.SameSiteLaxMode,
			})
		}
		return lang
	}
	if s.preferencesConsentAccepted(r) && requestPrivacySignal(r) == "" {
		if cookie, err := r.Cookie("lang"); err == nil && i18n.IsSupported(cookie.Value) {
			return strings.ToLower(cookie.Value)
		}
	}
	for _, lang := range acceptedLanguages(r.Header.Get("Accept-Language")) {
		if len(lang) > 2 {
			lang = lang[:2]
		}
		if i18n.IsSupported(lang) {
			return lang
		}
	}
	return "en"
}

func acceptedLanguages(header string) []string {
	type preference struct {
		code  string
		q     float64
		order int
	}
	preferences := make([]preference, 0)
	for index, entry := range strings.Split(header, ",") {
		parts := strings.Split(entry, ";")
		code := strings.ToLower(strings.TrimSpace(parts[0]))
		if code == "" || code == "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.TrimSpace(name) == "q" {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
			}
		}
		if quality > 0 {
			preferences = append(preferences, preference{code: code, q: quality, order: index})
		}
	}
	sort.SliceStable(preferences, func(i, j int) bool { return preferences[i].q > preferences[j].q })
	languages := make([]string, len(preferences))
	for index, item := range preferences {
		languages[index] = item.code
	}
	return languages
}
