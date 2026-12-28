package server

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/apimgr/countries/src/auditlog"
	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/database"
)

func (s *Server) handlePreferencesPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.templates == nil {
		renderFallbackError(w, r, http.StatusInternalServerError)
		return
	}
	data := s.pageContext(w, r, "/server/preferences")
	data["PreferencePages"] = s.registeredPages("/server/preferences")
	data["PrivacySignal"] = requestPrivacySignal(r)
	data["ShowCCPA"] = s.config.Server.Privacy.Data.Sold
	data["CookiePreferencesEnabled"] = s.config.Server.Privacy.Cookies.Preferences.Enabled
	data["CookieAnalyticsEnabled"] = s.config.Server.Privacy.Cookies.Analytics.Enabled
	consent := readCookieConsent(r)
	data["ConsentPreferences"] = consent.Preferences
	data["ConsentAnalytics"] = consent.Analytics
	if cookie, err := r.Cookie("ccpa_opt_out"); err == nil && cookie.Value == "true" {
		data["CCPAOptOut"] = true
	}
	s.renderTemplateResponse(w, r, "preferences-page.html", data, http.StatusOK)
}

func (s *Server) handlePreferencesAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	lang := s.languageForRequest(w, r)
	s.jsonResponse(w, map[string]interface{}{"ok": true, "data": map[string]interface{}{
		"theme": s.themeForRequest(r), "lang": lang, "prefs": map[string]string{},
	}})
}

func (s *Server) handleSavePreferencesAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	values := make(map[string]string)
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&values); err != nil {
			writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", "Invalid preferences JSON")
			return
		}
	} else if err := r.ParseForm(); err != nil {
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", "Invalid preferences form")
		return
	} else {
		for key := range r.Form {
			values[key] = r.Form.Get(key)
		}
	}
	applied := make([]string, 0, len(values))
	ignored := make([]string, 0)
	consentRequired := s.preferencesConsentRequired(r)
	theme := s.themeForRequest(r)
	lang := s.languageForRequest(w, r)
	for key, value := range values {
		switch key {
		case "theme":
			if !validTheme(value) {
				ignored = append(ignored, key)
				continue
			}
			if !s.preferencesConsentAccepted(r) {
				ignored = append(ignored, key)
				continue
			}
			http.SetCookie(w, &http.Cookie{Name: "theme", Value: value, Path: "/", MaxAge: 365 * 24 * 60 * 60, HttpOnly: true, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode})
			theme = value
			applied = append(applied, key)
		case "lang":
			value = strings.ToLower(strings.TrimSpace(value))
			if !i18n.IsSupported(value) {
				ignored = append(ignored, key)
				continue
			}
			if !s.preferencesConsentAccepted(r) {
				ignored = append(ignored, key)
				continue
			}
			http.SetCookie(w, &http.Cookie{Name: "lang", Value: value, Path: "/", MaxAge: 365 * 24 * 60 * 60, HttpOnly: true, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode})
			lang = value
			applied = append(applied, key)
		default:
			ignored = append(ignored, key)
		}
	}
	if len(applied) == 0 && !consentRequired && s.config.Server.Privacy.Cookies.Preferences.Enabled {
		writeAPIError(w, http.StatusBadRequest, "VALIDATION_FAILED", "No supplied preference value was valid")
		return
	}
	data := map[string]interface{}{"theme": theme, "lang": lang, "prefs": map[string]string{}, "applied": applied, "ignored": ignored}
	if consentRequired {
		data["consent_required"] = true
	}
	s.jsonResponse(w, map[string]interface{}{"ok": true, "data": data})
}

func (s *Server) preferencesConsentAccepted(r *http.Request) bool {
	return s.config.Server.Privacy.Cookies.Preferences.Enabled && readCookieConsent(r).Preferences
}

func (s *Server) preferencesConsentRequired(r *http.Request) bool {
	return s.config.Server.Privacy.Cookies.Preferences.Enabled && !readCookieConsent(r).Preferences
}

type storedCookieConsent struct {
	Essential   bool  `json:"essential"`
	Preferences bool  `json:"preferences"`
	Analytics   bool  `json:"analytics"`
	Timestamp   int64 `json:"timestamp"`
}

func readCookieConsent(r *http.Request) storedCookieConsent {
	cookie, err := r.Cookie("cookie_consent")
	if err != nil {
		return storedCookieConsent{}
	}
	value, err := url.PathUnescape(cookie.Value)
	if err != nil {
		return storedCookieConsent{}
	}
	var consent storedCookieConsent
	if err := json.Unmarshal([]byte(value), &consent); err != nil {
		return storedCookieConsent{}
	}
	if !consent.Essential || consent.Timestamp <= 0 {
		return storedCookieConsent{}
	}
	return consent
}

func (s *Server) handleSavePreferences(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		s.errorResponse(w, r, "CSRF token validation failed", http.StatusForbidden)
		return
	}
	if !s.validCSRF(r) {
		s.errorResponse(w, r, "CSRF token validation failed", http.StatusForbidden)
		return
	}
	if r.FormValue("action") == "reset" {
		cookieNames := map[string]struct{}{
			"theme": {}, "lang": {}, "cookie_consent": {}, "ccpa_opt_out": {},
			"countries_build": {}, "dismissed_announcements": {},
		}
		for _, cookie := range r.Cookies() {
			if strings.HasPrefix(cookie.Name, "countries_pref_") {
				cookieNames[cookie.Name] = struct{}{}
			}
		}
		secure := strings.HasPrefix(s.reportOrigin(r), "https://")
		for name := range cookieNames {
			http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Clear-Site-Data", `"storage"`)
		http.Redirect(w, r, "/server/preferences", http.StatusSeeOther)
		return
	}
	theme := strings.TrimSpace(r.FormValue("theme"))
	consentRequired := s.preferencesConsentRequired(r)
	if validTheme(theme) && s.preferencesConsentAccepted(r) {
		http.SetCookie(w, &http.Cookie{
			Name: "theme", Value: theme, Path: "/", MaxAge: 365 * 24 * 60 * 60,
			HttpOnly: true, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode,
		})
	}
	lang := strings.ToLower(strings.TrimSpace(r.FormValue("lang")))
	if s.preferencesConsentAccepted(r) && lang == "auto" {
		http.SetCookie(w, &http.Cookie{Name: "lang", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode})
	} else if s.preferencesConsentAccepted(r) && i18n.IsSupported(lang) {
		http.SetCookie(w, &http.Cookie{
			Name: "lang", Value: lang, Path: "/", MaxAge: 365 * 24 * 60 * 60,
			HttpOnly: true, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode,
		})
	}
	if r.FormValue("consent_form") == "1" {
		storedConsent := readCookieConsent(r)
		preferencesConsent := storedConsent.Preferences
		analyticsConsent := storedConsent.Analytics
		if s.config.Server.Privacy.Cookies.Preferences.Enabled {
			preferencesConsent = r.Form.Has("consent_preferences")
		}
		if s.config.Server.Privacy.Cookies.Analytics.Enabled {
			analyticsConsent = r.Form.Has("consent_analytics")
		}
		if s.consentWithdrawn(r, preferencesConsent, analyticsConsent) {
			w.Header().Set("Clear-Site-Data", `"cache", "storage"`)
		}
		consent, _ := json.Marshal(map[string]interface{}{
			"essential": true, "preferences": preferencesConsent,
			"analytics": analyticsConsent, "timestamp": time.Now().Unix(),
		})
		http.SetCookie(w, &http.Cookie{Name: "cookie_consent", Value: url.PathEscape(string(consent)), Path: "/", MaxAge: 31536000, Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode})
		s.recordConsentUpdated(r, "cookie_consent", map[string]any{"essential": true, "preferences": preferencesConsent, "analytics": analyticsConsent})
		if s.config.Server.Privacy.Data.Sold {
			s.setCCPAOptOut(w, r, r.Form.Has("ccpa_opt_out"))
		}
	}
	path := s.preferencesRedirect(r, "/")
	if consentRequired {
		path = addConsentRequiredQuery(path)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", path)
	w.WriteHeader(http.StatusSeeOther)
}

func addConsentRequiredQuery(path string) string {
	parsed, err := url.Parse(path)
	if err != nil {
		return path
	}
	query := parsed.Query()
	query.Set("consent_required", "1")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func (s *Server) handleCCPAOptOut(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil || !s.validCSRF(r) {
		s.errorResponse(w, r, "CSRF token validation failed", http.StatusForbidden)
		return
	}
	if !s.config.Server.Privacy.IsCCPAApplicable() {
		s.errorResponse(w, r, "Page not found", http.StatusNotFound)
		return
	}
	choice := r.FormValue("choice")
	if choice != "opt-out" && choice != "opt-in" {
		s.errorResponse(w, r, "Invalid privacy preference", http.StatusBadRequest)
		return
	}
	s.setCCPAOptOut(w, r, choice == "opt-out")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/server/privacy#ccpa-opt-out", http.StatusSeeOther)
}

func (s *Server) setCCPAOptOut(w http.ResponseWriter, r *http.Request, optedOut bool) {
	value, maxAge := "", 0
	if optedOut {
		value, maxAge = "true", 31536000
	}
	http.SetCookie(w, &http.Cookie{
		Name: "ccpa_opt_out", Value: value, Path: "/", MaxAge: maxAge,
		Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode,
	})
	s.recordConsentUpdated(r, "ccpa_opt_out", map[string]any{"opted_out": optedOut})
}

func (s *Server) handleConsent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil || !s.validCSRF(r) {
		s.errorResponse(w, r, "CSRF token validation failed", http.StatusForbidden)
		return
	}
	choice := r.FormValue("choice")
	if choice != "accept" && choice != "decline" {
		s.errorResponse(w, r, "Invalid consent choice", http.StatusBadRequest)
		return
	}
	storedConsent := readCookieConsent(r)
	preferencesConsent, analyticsConsent := storedConsent.Preferences, storedConsent.Analytics
	if s.config.Server.Privacy.Cookies.Preferences.Enabled {
		preferencesConsent = choice == "accept"
	}
	if s.config.Server.Privacy.Cookies.Analytics.Enabled {
		analyticsConsent = choice == "accept"
	}
	consent, _ := json.Marshal(map[string]interface{}{
		"essential": true, "preferences": preferencesConsent, "analytics": analyticsConsent, "timestamp": time.Now().Unix(),
	})
	if s.consentWithdrawn(r, preferencesConsent, analyticsConsent) {
		w.Header().Set("Clear-Site-Data", `"cache", "storage"`)
	}
	http.SetCookie(w, &http.Cookie{
		Name: "cookie_consent", Value: url.PathEscape(string(consent)), Path: "/", MaxAge: 31536000,
		Secure: strings.HasPrefix(s.reportOrigin(r), "https://"), SameSite: http.SameSiteLaxMode,
	})
	s.recordConsentUpdated(r, "cookie_consent", map[string]any{"essential": true, "preferences": preferencesConsent, "analytics": analyticsConsent})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, s.preferencesRedirect(r, "/"), http.StatusSeeOther)
}

func (s *Server) consentWithdrawn(r *http.Request, preferences, analytics bool) bool {
	if !s.config.Web.Headers.ClearSiteData.OnConsentWithdrawal {
		return false
	}
	cookie, err := r.Cookie("cookie_consent")
	if err != nil {
		return false
	}
	value, err := url.PathUnescape(cookie.Value)
	if err != nil {
		return false
	}
	var previous storedCookieConsent
	if json.Unmarshal([]byte(value), &previous) != nil || !previous.Essential || previous.Timestamp <= 0 {
		return false
	}
	return previous.Preferences && !preferences || previous.Analytics && !analytics
}

func (s *Server) recordConsentUpdated(r *http.Request, consentType string, value map[string]any) {
	if s.auditLogDir == "" {
		return
	}
	details := map[string]any{"consent_type": consentType, "new_value": value, "policy_version": s.config.Server.Privacy.Consent.PolicyVersion}
	actor := auditlog.Actor{Type: "anonymous"}
	if r != nil {
		ip := requestClientIP(r.RemoteAddr)
		actor.IP = &ip
		if raw := ownerCookieValue(r); raw != "" && s.db != nil {
			if identity, err := database.LookupOwnerToken(r.Context(), s.db, raw, time.Now()); err == nil {
				actor.Type = "owner"
				actor.ID = identity.OwnerID
			}
		}
	}
	event := auditlog.Event{Event: "compliance.consent_updated", Category: "compliance", Severity: "info", Actor: actor, Details: details, Result: "success", Source: "web"}
	if err := auditlog.WriteAndMirror(s.auditLogDir, s.db, event, time.Now().UTC()); err != nil {
		log.Printf("audit.write_failed: event=%s error=%v", event.Event, err)
	}
}

func (s *Server) preferencesRedirect(r *http.Request, fallback string) string {
	if target := r.FormValue("redirect"); isLocalReturnPath(target) && !isPreferencesSubmitTarget(target) {
		return target
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		parsed, err := url.Parse(referer)
		origin, originErr := url.Parse(s.reportOrigin(r))
		if err == nil && originErr == nil && parsed.Scheme != "" && parsed.Host != "" && parsed.User == nil &&
			strings.EqualFold(parsed.Scheme, origin.Scheme) && strings.EqualFold(parsed.Host, origin.Host) {
			target := parsed.EscapedPath()
			if target == "" {
				target = "/"
			}
			if parsed.RawQuery != "" {
				target += "?" + parsed.RawQuery
			}
			if isLocalReturnPath(target) && !isPreferencesSubmitTarget(target) {
				return target
			}
		}
	}
	return fallback
}

func isPreferencesSubmitTarget(target string) bool {
	parsed, err := url.ParseRequestURI(target)
	if err != nil {
		return false
	}
	switch parsed.Path {
	case "/server/preferences", "/server/preferences/sync", "/server/preferences/sync/import":
		return true
	default:
		return false
	}
}

func validTheme(theme string) bool {
	return theme == "dark" || theme == "light" || theme == "auto"
}

func isLocalReturnPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.HasPrefix(path, "/\\") || strings.ContainsAny(path, "\\\r\n") {
		return false
	}
	parsed, err := url.ParseRequestURI(path)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Scheme != "" {
		return false
	}
	switch parsed.Path {
	case "/server/preferences/sync/import":
		return false
	}
	return true
}
