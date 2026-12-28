package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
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

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request, secure bool) string {
	if cookie, err := r.Cookie("csrf_token"); err == nil && s.validCSRFValue(r, cookie.Value) {
		return cookie.Value
	}
	secret := s.csrfTokenSecret()
	if len(secret) != 32 {
		return ""
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	mac := csrfMAC(secret, ownerCookieValue(r), nonce)
	token := base64.RawURLEncoding.EncodeToString(append(nonce, mac...))
	if r.Method != http.MethodHead {
		http.SetCookie(w, &http.Cookie{Name: "csrf_token", Value: token, Path: "/", SameSite: http.SameSiteStrictMode, Secure: secure, HttpOnly: false})
	}
	return token
}

func (s *Server) validCSRF(r *http.Request) bool {
	reason := "missing_cookie"
	valid := false
	cookie, err := r.Cookie("csrf_token")
	if err == nil {
		reason = "invalid_token"
		if formErr := r.ParseForm(); formErr == nil {
			submitted := r.Header.Get("X-CSRF-Token")
			if submitted == "" {
				submitted = r.PostForm.Get("csrf_token")
			}
			valid = len(submitted) == len(cookie.Value) && subtle.ConstantTimeCompare([]byte(submitted), []byte(cookie.Value)) == 1 && s.validCSRFValue(r, cookie.Value)
		}
	}
	if !valid {
		s.recordAudit(r, "security", "security.csrf_failure", "endpoint", r.URL.Path, map[string]any{"reason": reason}, false)
	}
	return valid
}

func (s *Server) validCSRFValue(r *http.Request, value string) bool {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != 64 || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return false
	}
	secret := s.csrfTokenSecret()
	if len(secret) != 32 {
		return false
	}
	expected := csrfMAC(secret, ownerCookieValue(r), decoded[:32])
	return subtle.ConstantTimeCompare(expected, decoded[32:]) == 1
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

func ownerCookieValue(r *http.Request) string {
	cookie, err := r.Cookie(ownerTokenCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func csrfMAC(secret []byte, owner string, nonce []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("csrf-v1\x00"))
	writeLengthPrefixed(mac, []byte(owner))
	writeLengthPrefixed(mac, nonce)
	return mac.Sum(nil)
}

func writeLengthPrefixed(mac interface{ Write([]byte) (int, error) }, value []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	_, _ = mac.Write(length[:])
	_, _ = mac.Write(value)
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
