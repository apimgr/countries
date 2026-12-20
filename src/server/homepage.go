package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/common/i18n"
)

type homepageData struct {
	Title         string            `json:"title"`
	Description   string            `json:"description"`
	Badge         *homepageBadge    `json:"badge"`
	LeadComponent *string           `json:"lead_component"`
	Actions       []homepageAction  `json:"actions"`
	Stats         []homepageStat    `json:"stats"`
	Sections      []homepageSection `json:"sections"`
}

type homepageBadge struct {
	Label  string `json:"label"`
	Status string `json:"status"`
}

type homepageAction struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	URL     string `json:"url"`
	Primary bool   `json:"primary"`
}

type homepageStat struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Value string `json:"value"`
}

type homepageSection struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Items       []homepageItem    `json:"items,omitempty"`
	Commands    []homepageCommand `json:"commands,omitempty"`
	Component   string            `json:"component,omitempty"`
}

type homepageItem struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	URL         *string `json:"url"`
	Description string  `json:"description"`
}

type homepageCommand struct {
	ID      string `json:"id"`
	Lang    string `json:"lang"`
	Command string `json:"command"`
}

func (s *Server) handleHomepageAPI(w http.ResponseWriter, r *http.Request) {
	lang := s.languageForRequest(w, r)
	data := s.homepageForRequest(r, lang)
	if err := validateHomepageData(data); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "Homepage data is unavailable")
		return
	}
	s.jsonResponse(w, map[string]any{"ok": true, "data": data})
}

func (s *Server) homepageForRequest(r *http.Request, lang string) homepageData {
	apiBase := s.requestURLPrefix(r) + api.APIBasePath()
	origin := s.reportOrigin(r)
	count := strconv.Itoa(s.countriesService.Count())
	localURL := func(value string) *string { return &value }
	return homepageData{
		Title:       i18n.Translate(lang, "homepage.title"),
		Description: i18n.Translate(lang, "homepage.description"),
		Badge:       &homepageBadge{Label: i18n.Translate(lang, "homepage.badge.label"), Status: "ok"},
		Actions: []homepageAction{
			{ID: "search", Label: i18n.Translate(lang, "homepage.actions.search.label"), URL: "/search", Primary: true},
			{ID: "api-docs", Label: i18n.Translate(lang, "homepage.actions.api-docs.label"), URL: "/server/docs/swagger"},
		},
		Stats: []homepageStat{{
			ID: "country-count", Label: i18n.Translate(lang, "homepage.stats.country-count.label"),
			Value: i18n.TranslateFormat(lang, "homepage.stats.country-count.value", map[string]string{"count": count}),
		}},
		Sections: []homepageSection{
			{
				ID: "features", Title: i18n.Translate(lang, "homepage.sections.features.title"),
				Description: i18n.Translate(lang, "homepage.sections.features.description"),
				Items: []homepageItem{
					{ID: "search", Label: i18n.Translate(lang, "homepage.sections.features.items.search.label"), URL: localURL("/search"), Description: i18n.Translate(lang, "homepage.sections.features.items.search.description")},
					{ID: "coordinates", Label: i18n.Translate(lang, "homepage.sections.features.items.coordinates.label"), URL: localURL("/coordinates"), Description: i18n.Translate(lang, "homepage.sections.features.items.coordinates.description")},
					{ID: "rest-api", Label: i18n.Translate(lang, "homepage.sections.features.items.rest-api.label"), URL: localURL("/server/docs/swagger"), Description: i18n.Translate(lang, "homepage.sections.features.items.rest-api.description")},
				},
			},
			{
				ID: "quick-start", Title: i18n.Translate(lang, "homepage.sections.quick-start.title"),
				Description: i18n.Translate(lang, "homepage.sections.quick-start.description"),
				Commands: []homepageCommand{
					{ID: "list-countries", Lang: "bash", Command: "curl -q -LSsf " + shellSingleQuote(origin+apiBase+"/countries")},
					{ID: "search-countries", Lang: "bash", Command: "curl -q -LSsf " + shellSingleQuote(origin+apiBase+"/countries/search?q=united")},
					{ID: "country-by-code", Lang: "bash", Command: "curl -q -LSsf " + shellSingleQuote(origin+apiBase+"/countries/US")},
				},
			},
		},
	}
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

var homepageSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func validateHomepageData(data homepageData) error {
	if len(data.Actions) > 2 {
		return fmt.Errorf("homepage has more than two actions")
	}
	if data.Badge != nil && (data.Badge.Status != "ok" && data.Badge.Status != "info" && data.Badge.Status != "warning" && data.Badge.Status != "neutral") {
		return fmt.Errorf("homepage badge has invalid status %q", data.Badge.Status)
	}
	for i, action := range data.Actions {
		if !homepageSlugPattern.MatchString(action.ID) || i > 0 && action.Primary {
			return fmt.Errorf("homepage action %q has invalid identity or primary position", action.ID)
		}
		if err := validateHomepageURL(action.URL); err != nil {
			return fmt.Errorf("homepage action %q: %w", action.ID, err)
		}
	}
	for _, stat := range data.Stats {
		if !homepageSlugPattern.MatchString(stat.ID) {
			return fmt.Errorf("homepage stat %q has an invalid ID", stat.ID)
		}
	}
	sectionIDs := make(map[string]struct{}, len(data.Sections))
	for _, section := range data.Sections {
		if !homepageSlugPattern.MatchString(section.ID) {
			return fmt.Errorf("homepage section %q has an invalid ID", section.ID)
		}
		if _, exists := sectionIDs[section.ID]; exists {
			return fmt.Errorf("homepage has duplicate section ID %q", section.ID)
		}
		sectionIDs[section.ID] = struct{}{}
		itemIDs := make(map[string]struct{}, len(section.Items))
		for _, item := range section.Items {
			if !homepageSlugPattern.MatchString(item.ID) {
				return fmt.Errorf("homepage section %q has an invalid item ID", section.ID)
			}
			if _, exists := itemIDs[item.ID]; exists {
				return fmt.Errorf("homepage section %q has duplicate item ID %q", section.ID, item.ID)
			}
			itemIDs[item.ID] = struct{}{}
			if item.URL != nil {
				if err := validateHomepageURL(*item.URL); err != nil {
					return fmt.Errorf("homepage item %q: %w", item.ID, err)
				}
			}
		}
		commandIDs := make(map[string]struct{}, len(section.Commands))
		for _, command := range section.Commands {
			if !homepageSlugPattern.MatchString(command.ID) {
				return fmt.Errorf("homepage section %q has an invalid command ID", section.ID)
			}
			if _, exists := commandIDs[command.ID]; exists {
				return fmt.Errorf("homepage section %q has duplicate command ID %q", section.ID, command.ID)
			}
			commandIDs[command.ID] = struct{}{}
		}
	}
	return nil
}

func validateHomepageURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil {
		return fmt.Errorf("invalid URL")
	}
	if parsed.IsAbs() {
		if parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("URL must be a same-origin path or HTTPS URL")
		}
		return nil
	}
	if parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(value, "//") {
		return fmt.Errorf("URL must be a same-origin path or HTTPS URL")
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("URL path must not traverse directories")
		}
	}
	return nil
}
