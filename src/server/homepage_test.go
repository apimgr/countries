package server

import (
	"encoding/json"
	"html"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/common/i18n"
)

func TestHomepageAPIAndPageUseTheSameLocalizedModel(t *testing.T) {
	server := newTestServer(t)
	for _, language := range i18n.Languages() {
		request := httptest.NewRequest("GET", "/api/v1/homepage?lang="+language, nil)
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		server.router.ServeHTTP(response, request)
		if response.Code != 200 {
			t.Fatalf("GET /api/v1/homepage?lang=%s status = %d, want 200", language, response.Code)
		}
		var envelope struct {
			OK   bool            `json:"ok"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode homepage envelope for %s: %v; body %q", language, err, response.Body.String())
		}
		if !envelope.OK {
			t.Fatalf("homepage envelope for %s has ok=false", language)
		}
		var data map[string]any
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			t.Fatalf("decode homepage data for %s: %v", language, err)
		}
		if len(data) != 7 {
			t.Fatalf("homepage fields for %s = %v, want exactly seven fields", language, data)
		}
		if data["title"] != i18n.Translate(language, "homepage.title") || data["description"] != i18n.Translate(language, "homepage.description") {
			t.Fatalf("homepage copy for %s = %v", language, data)
		}
		if data["lead_component"] != nil || len(data["actions"].([]any)) != 2 || len(data["stats"].([]any)) != 1 || len(data["sections"].([]any)) != 2 {
			t.Fatalf("homepage model fields for %s = %v", language, data)
		}
		badge, ok := data["badge"].(map[string]any)
		if !ok || badge["label"] != i18n.Translate(language, "homepage.badge.label") || badge["status"] != "ok" {
			t.Fatalf("homepage badge for %s = %v", language, data["badge"])
		}
		stats := data["stats"].([]any)
		stat := stats[0].(map[string]any)
		if stat["label"] != i18n.Translate(language, "homepage.stats.country-count.label") || stat["value"] != i18n.TranslateFormat(language, "homepage.stats.country-count.value", map[string]string{"count": strconv.Itoa(server.countriesService.Count())}) {
			t.Fatalf("homepage stat for %s = %v", language, stat)
		}

		pageRequest := httptest.NewRequest("GET", "/?lang="+language, nil)
		pageRequest.Header.Set("Accept", "text/html")
		pageResponse := httptest.NewRecorder()
		server.router.ServeHTTP(pageResponse, pageRequest)
		if pageResponse.Code != 200 {
			t.Fatalf("GET /?lang=%s status = %d, want 200", language, pageResponse.Code)
		}
		pageValues := []string{
			data["title"].(string), data["description"].(string), badge["label"].(string),
		}
		for _, rawAction := range data["actions"].([]any) {
			pageValues = append(pageValues, rawAction.(map[string]any)["label"].(string))
		}
		for _, rawStat := range data["stats"].([]any) {
			statData := rawStat.(map[string]any)
			pageValues = append(pageValues, statData["label"].(string), statData["value"].(string))
		}
		for _, rawSection := range data["sections"].([]any) {
			section := rawSection.(map[string]any)
			pageValues = append(pageValues, section["title"].(string), section["description"].(string))
			if items, ok := section["items"].([]any); ok {
				for _, rawItem := range items {
					item := rawItem.(map[string]any)
					pageValues = append(pageValues, item["label"].(string), item["description"].(string))
				}
			}
			if commands, ok := section["commands"].([]any); ok {
				for _, rawCommand := range commands {
					pageValues = append(pageValues, rawCommand.(map[string]any)["command"].(string))
				}
			}
		}
		for _, value := range pageValues {
			if !strings.Contains(pageResponse.Body.String(), html.EscapeString(value)) {
				t.Fatalf("homepage page for %s does not render API model value %q", language, value)
			}
		}
	}
}
