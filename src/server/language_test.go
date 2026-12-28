package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLanguageForRequestUsesConfiguredFallbackOrder(t *testing.T) {
	s := newTestServer(t)

	query := httptest.NewRequest("GET", "/?lang=fr", nil)
	query.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	queryRecorder := httptest.NewRecorder()
	if got := s.languageForRequest(queryRecorder, query); got != "fr" {
		t.Fatalf("query language = %q, want fr", got)
	}
	cookies := queryRecorder.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "lang" || cookies[0].Value != "fr" || !cookies[0].HttpOnly {
		t.Fatalf("language cookies = %+v, want lang=fr", cookies)
	}

	invalid := httptest.NewRequest("GET", "/?lang=xx", nil)
	invalid.AddCookie(&http.Cookie{Name: "lang", Value: "de"})
	invalid.Header.Set("Accept-Language", "es")
	if got := s.languageForRequest(httptest.NewRecorder(), invalid); got != "en" {
		t.Fatalf("unsupported query language = %q, want en", got)
	}

	accepted := httptest.NewRequest("GET", "/", nil)
	accepted.Header.Set("Accept-Language", "fr;q=0.5, es;q=0.9, en;q=0.1")
	if got := s.languageForRequest(httptest.NewRecorder(), accepted); got != "es" {
		t.Fatalf("Accept-Language result = %q, want es", got)
	}

	cookieRequest := httptest.NewRequest("GET", "/", nil)
	cookieRequest.AddCookie(&http.Cookie{Name: "lang", Value: "de"})
	cookieRequest.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	cookieRequest.Header.Set("Accept-Language", "es")
	if got := s.languageForRequest(httptest.NewRecorder(), cookieRequest); got != "de" {
		t.Fatalf("cookie language = %q, want de", got)
	}
}

func TestLanguageQueryAppliesForOneResponseWithoutConsent(t *testing.T) {
	s := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/search?q=place&lang=fr", nil)
	request.Header.Set("Accept", "text/html")
	recorder := httptest.NewRecorder()
	s.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `lang="fr"`) {
		t.Fatalf("language query status/body did not use request language: %d/%q", recorder.Code, recorder.Body.String())
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == "lang" {
			t.Errorf("request-scoped language query persisted without consent: %+v", cookie)
		}
	}
}
