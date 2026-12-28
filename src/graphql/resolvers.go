package graphql

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/countries"
)

type queryResolver struct {
	service *countries.Service
	version string
	reader  APIReader
}

type countryResolver struct {
	value countries.Country
}

type distanceResolver struct {
	*countryResolver
	distance float64
}

func newDistanceResolver(value countries.CountryWithDistance) *distanceResolver {
	return &distanceResolver{countryResolver: &countryResolver{value: value.Country}, distance: value.Distance}
}

type statsResolver struct {
	total   int32
	version string
	source  string
}

type healthResolver struct {
	project                        healthProjectResolver
	status                         string
	pendingRestart                 *bool
	restartReason, degradedReasons []string
	version, goVersion             string
	build                          healthBuildResolver
	uptime, mode, timestamp        string
	features                       healthFeaturesResolver
	checks                         []*healthCheckResolver
	stats                          []*healthStatResolver
	dbType, dbLocality             string
	maintenance                    *healthMaintenanceResolver
}
type healthProjectResolver struct{ name, tagline, description string }
type healthBuildResolver struct{ commit, date string }
type healthFeaturesResolver struct {
	database *healthDatabaseResolver
	tor      *overlayResolver
	i2p      *i2pOverlayResolver
	cache    *healthCacheResolver
	geoIP    bool
}
type healthDatabaseResolver struct{ fallback bool }
type healthCacheResolver struct{ fallback bool }
type overlayResolver struct {
	enabled, running        bool
	state, status, hostname string
}
type i2pOverlayResolver struct {
	enabled, running                  bool
	status, state, hostname, provider string
}
type healthCheckResolver struct{ name, status, message string }
type healthStatResolver struct {
	name  string
	value int64Scalar
}
type healthMaintenanceResolver struct {
	reason, message, since string
	selfHealing            *healthSelfHealingResolver
}
type healthSelfHealingResolver struct {
	enabled, exhausted       bool
	attempts                 int32
	lastAttempt, nextAttempt *string
}
type publicInfoResolver struct {
	title, description, content, format, policy, name, email, privacyURL *string
	expires, policyURL, thanksURL, reportURL                             *string
	sections                                                             []*publicInfoSectionResolver
	pages                                                                []*publicInfoPageResolver
	entries                                                              []*securityThanksEntryResolver
	contacts                                                             []*securityContactResolver
	pgp                                                                  *pgpInfoResolver
}
type publicInfoSectionResolver struct {
	id, title, text     string
	bullets, bulletKeys []string
}
type publicInfoPageResolver struct{ path, title string }
type securityThanksEntryResolver struct{ credit, date, severity string }
type securityContactResolver struct{ kind, value string }
type pgpInfoResolver struct {
	available        bool
	url, fingerprint *string
}
type discoveryResolver struct {
	name, version string
	cliMinVersion *string
	api           *discoveryAPIResolver
	urls          []string
	cliVersions   []*cliVersionEntryResolver
	onion, i2p    *string
}
type discoveryAPIResolver struct{ currentVersion string }
type cliVersionResolver struct{ version, sha256 string }
type cliVersionEntryResolver struct {
	key   string
	value *cliVersionResolver
}
type homepageResolver struct {
	title, description string
	badge              *homepageBadgeResolver
	leadComponent      *string
	actions            []*homepageActionResolver
	stats              []*homepageStatResolver
	sections           []*homepageSectionResolver
}
type homepageBadgeResolver struct{ label, status string }
type homepageActionResolver struct {
	id, label, url string
	primary        bool
}
type homepageStatResolver struct{ id, label, value string }
type homepageSectionResolver struct {
	id, title, description string
	items                  []*homepageItemResolver
	commands               []*homepageCommandResolver
	component              *string
}
type homepageItemResolver struct {
	id, label   string
	url         *string
	description string
}
type homepageCommandResolver struct{ id, lang, command string }

func (q *queryResolver) Countries(_ context.Context, args struct {
	Page     *int32
	Limit    *int32
	Q        *string
	Code     *string
	Region   *string
	Currency *string
	Language *string
}) ([]*countryResolver, error) {
	return q.countryPage(args.Page, args.Limit, args.Q, args.Code, args.Region, args.Currency, args.Language, false)
}

func (q *queryResolver) CountriesSearch(_ context.Context, args struct {
	Q        *string
	Code     *string
	Region   *string
	Currency *string
	Language *string
}) ([]*countryResolver, error) {
	return q.countryPage(nil, nil, args.Q, args.Code, args.Region, args.Currency, args.Language, true)
}

func (q *queryResolver) countryPage(pageArg, limitArg *int32, queryArg, codeArg, regionArg, currencyArg, languageArg *string, searchOnly bool) ([]*countryResolver, error) {
	page, limit := int32(1), int32(250)
	if pageArg != nil {
		page = *pageArg
	}
	if limitArg != nil {
		limit = *limitArg
	}
	if page < 1 || page > 1000000 {
		return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "page must be between 1 and 1000000"}
	}
	if limit < 1 || limit > 1000 {
		return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "limit must be between 1 and 1000"}
	}
	filters := countries.SearchFilters{}
	if queryArg != nil {
		filters.Query = strings.TrimSpace(*queryArg)
	}
	if codeArg != nil {
		filters.Code = strings.TrimSpace(*codeArg)
	}
	if regionArg != nil {
		filters.Region = strings.TrimSpace(*regionArg)
	}
	if currencyArg != nil {
		filters.Currency = strings.TrimSpace(*currencyArg)
	}
	if languageArg != nil {
		filters.Language = strings.TrimSpace(*languageArg)
	}
	for _, filter := range []string{filters.Query, filters.Code, filters.Region, filters.Currency, filters.Language} {
		if len(filter) > 256 {
			return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "A search filter exceeds 256 characters"}
		}
	}
	items := q.service.GetAll()
	if filters != (countries.SearchFilters{}) {
		items = q.service.SearchFiltered(filters)
	}
	if searchOnly && filters == (countries.SearchFilters{}) {
		return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "At least one search filter is required"}
	}
	start64 := int64(page-1) * int64(limit)
	if start64 > int64(len(items)) {
		start64 = int64(len(items))
	}
	end64 := start64 + int64(limit)
	if end64 > int64(len(items)) {
		end64 = int64(len(items))
	}
	pageItems := items[int(start64):int(end64)]
	result := make([]*countryResolver, 0, end64-start64)
	for _, item := range pageItems {
		result = append(result, &countryResolver{value: item})
	}
	return result, nil
}

func (q *queryResolver) CountriesCode(_ context.Context, args struct{ Code string }) (*countryResolver, error) {
	item := q.service.GetByCode(strings.TrimSpace(args.Code))
	if item == nil {
		return nil, &APIError{Code: "NOT_FOUND", Status: http.StatusNotFound, Message: "Country not found"}
	}
	return &countryResolver{value: *item}, nil
}

func (q *queryResolver) Coordinates(_ context.Context, args struct{ Lat, Lon float64 }) (*distanceResolver, error) {
	if math.IsNaN(args.Lat) || math.IsInf(args.Lat, 0) || math.IsNaN(args.Lon) || math.IsInf(args.Lon, 0) || args.Lat < -90 || args.Lat > 90 || args.Lon < -180 || args.Lon > 180 {
		return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "Latitude or longitude is outside its valid range"}
	}
	item := q.service.FindNearest(args.Lat, args.Lon)
	if item == nil {
		return nil, &APIError{Code: "NOT_FOUND", Status: http.StatusNotFound, Message: "No countries found"}
	}
	return newDistanceResolver(*item), nil
}

func (q *queryResolver) Nearby(_ context.Context, args struct {
	Lat, Lon float64
	Radius   *float64
}) ([]*distanceResolver, error) {
	radius := 500.0
	if args.Radius != nil {
		radius = *args.Radius
	}
	if math.IsNaN(args.Lat) || math.IsInf(args.Lat, 0) || math.IsNaN(args.Lon) || math.IsInf(args.Lon, 0) || math.IsNaN(radius) || math.IsInf(radius, 0) || args.Lat < -90 || args.Lat > 90 || args.Lon < -180 || args.Lon > 180 || radius < 0 || radius > 20038 {
		return nil, &APIError{Code: "BAD_REQUEST", Status: http.StatusBadRequest, Message: "Coordinates or radius are outside their valid range"}
	}
	values := q.service.FindNearby(args.Lat, args.Lon, radius)
	result := make([]*distanceResolver, 0, len(values))
	for _, item := range values {
		result = append(result, newDistanceResolver(item))
	}
	return result, nil
}

func (q *queryResolver) Count() *countResolver {
	return &countResolver{count: int32(q.service.Count())}
}
func (q *queryResolver) CountText() string { return strconv.Itoa(q.service.Count()) }
func (q *queryResolver) StatsText() string {
	return "Total Countries: " + strconv.Itoa(q.service.Count()) + "\nVersion: " + q.version + "\nData Source: embedded country dataset\n"
}

type countResolver struct{ count int32 }

func (r *countResolver) Count() int32 { return r.count }

func (q *queryResolver) About(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/about"))
}
func (q *queryResolver) Help(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/help"))
}
func (q *queryResolver) HelpMcp(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/help/mcp"))
}
func (q *queryResolver) Terms(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/terms"))
}
func (q *queryResolver) Security(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/security"))
}
func (q *queryResolver) SecurityPolicy(ctx context.Context) (*securityPolicyResolver, error) {
	info, err := q.publicInfo(ctx, api.APIPath("server/security/policy"))
	if err != nil {
		return nil, err
	}
	if info.policy == nil {
		return nil, &APIError{Code: "INTERNAL_ERROR", Status: http.StatusInternalServerError, Message: "Security policy is unavailable"}
	}
	return &securityPolicyResolver{policy: *info.policy}, nil
}
func (q *queryResolver) SecurityThanks(ctx context.Context) (*publicInfoResolver, error) {
	return q.publicInfo(ctx, api.APIPath("server/security/thanks"))
}
func (q *queryResolver) Dpo(ctx context.Context) (*dpoInfoResolver, error) {
	info, err := q.publicInfo(ctx, api.APIPath("server/dpo"))
	if err != nil {
		return nil, err
	}
	return &dpoInfoResolver{name: valueOrEmpty(info.name), email: valueOrEmpty(info.email), privacyURL: valueOrEmpty(info.privacyURL)}, nil
}
func (q *queryResolver) Get(ctx context.Context) (*discoveryResolver, error) {
	return q.discovery(ctx, api.APIBasePath())
}
func (q *queryResolver) Autodiscover(ctx context.Context) (*discoveryResolver, error) {
	return q.discovery(ctx, "/api/autodiscover")
}

func (q *queryResolver) discovery(ctx context.Context, path string) (*discoveryResolver, error) {
	data, err := q.readPublicData(ctx, path)
	if err != nil {
		return nil, err
	}
	var value struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		API     struct {
			CurrentVersion string `json:"current_version"`
		} `json:"api"`
		URLs        []string `json:"urls"`
		CLIVersions map[string]struct {
			Version string `json:"version"`
			SHA256  string `json:"sha256"`
		} `json:"cli_versions"`
		CLIMinVersion string  `json:"cli_min_version"`
		Onion         *string `json:"onion"`
		I2P           *string `json:"i2p"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &APIError{Code: "INTERNAL_ERROR", Status: http.StatusInternalServerError, Message: "Discovery data is unavailable"}
	}
	result := &discoveryResolver{name: value.Name, version: value.Version, api: &discoveryAPIResolver{currentVersion: value.API.CurrentVersion}, urls: value.URLs, cliVersions: []*cliVersionEntryResolver{}, onion: value.Onion, i2p: value.I2P}
	if value.CLIMinVersion != "" {
		result.cliMinVersion = &value.CLIMinVersion
	}
	platforms := make([]string, 0, len(value.CLIVersions))
	for platform := range value.CLIVersions {
		platforms = append(platforms, platform)
	}
	sort.Strings(platforms)
	for _, platform := range platforms {
		item := value.CLIVersions[platform]
		result.cliVersions = append(result.cliVersions, &cliVersionEntryResolver{key: platform, value: &cliVersionResolver{version: item.Version, sha256: item.SHA256}})
	}
	if result.urls == nil {
		result.urls = []string{}
	}
	return result, nil
}

func (q *queryResolver) Homepage(ctx context.Context, args struct{ Lang *string }) (*homepageResolver, error) {
	path := api.APIPath("homepage")
	if args.Lang != nil {
		path += "?lang=" + url.QueryEscape(*args.Lang)
	}
	data, err := q.readPublicData(ctx, path)
	if err != nil {
		return nil, err
	}
	var value struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Badge       *struct {
			Label  string `json:"label"`
			Status string `json:"status"`
		} `json:"badge"`
		LeadComponent *string `json:"lead_component"`
		Actions       []struct {
			ID      string `json:"id"`
			Label   string `json:"label"`
			URL     string `json:"url"`
			Primary bool   `json:"primary"`
		} `json:"actions"`
		Stats []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Value string `json:"value"`
		} `json:"stats"`
		Sections []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
			Items       []struct {
				ID          string  `json:"id"`
				Label       string  `json:"label"`
				URL         *string `json:"url"`
				Description string  `json:"description"`
			} `json:"items"`
			Commands []struct {
				ID      string `json:"id"`
				Lang    string `json:"lang"`
				Command string `json:"command"`
			} `json:"commands"`
			Component *string `json:"component"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &APIError{Code: "INTERNAL_ERROR", Status: http.StatusInternalServerError, Message: "Homepage data is unavailable"}
	}
	result := &homepageResolver{title: value.Title, description: value.Description, leadComponent: value.LeadComponent, actions: []*homepageActionResolver{}, stats: []*homepageStatResolver{}, sections: []*homepageSectionResolver{}}
	if value.Badge != nil {
		result.badge = &homepageBadgeResolver{label: value.Badge.Label, status: value.Badge.Status}
	}
	for _, item := range value.Actions {
		result.actions = append(result.actions, &homepageActionResolver{id: item.ID, label: item.Label, url: item.URL, primary: item.Primary})
	}
	for _, item := range value.Stats {
		result.stats = append(result.stats, &homepageStatResolver{id: item.ID, label: item.Label, value: item.Value})
	}
	for _, item := range value.Sections {
		section := &homepageSectionResolver{id: item.ID, title: item.Title, description: item.Description, items: []*homepageItemResolver{}, commands: []*homepageCommandResolver{}, component: item.Component}
		for _, entry := range item.Items {
			section.items = append(section.items, &homepageItemResolver{id: entry.ID, label: entry.Label, url: entry.URL, description: entry.Description})
		}
		for _, entry := range item.Commands {
			section.commands = append(section.commands, &homepageCommandResolver{id: entry.ID, lang: entry.Lang, command: entry.Command})
		}
		result.sections = append(result.sections, section)
	}
	return result, nil
}

func (q *queryResolver) readPublicData(ctx context.Context, path string) (json.RawMessage, error) {
	if q.reader == nil {
		return nil, &APIError{Code: "SERVICE_UNAVAILABLE", Status: http.StatusServiceUnavailable, Message: "Public data is unavailable"}
	}
	request := requestFromContext(ctx)
	if request == nil {
		return nil, errors.New("GraphQL request context is unavailable")
	}
	publicRequest := request.Clone(ctx)
	publicRequest.Header = request.Header.Clone()
	publicRequest.Header.Del("Authorization")
	publicRequest.Header.Del("Cookie")
	data, err := q.reader(ctx, publicRequest, path)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (q *queryResolver) publicInfo(ctx context.Context, path string) (*publicInfoResolver, error) {
	data, err := q.readPublicData(ctx, path)
	if err != nil {
		return nil, err
	}
	var value struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
		Content     *string `json:"content"`
		Format      *string `json:"format"`
		Policy      *string `json:"policy"`
		Name        *string `json:"name"`
		Email       *string `json:"email"`
		PrivacyURL  *string `json:"privacy_url"`
		Expires     *string `json:"expires"`
		PolicyURL   *string `json:"policy_url"`
		ThanksURL   *string `json:"thanks_url"`
		ReportURL   *string `json:"report_url"`
		Contacts    []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"contacts"`
		PGP *struct {
			Available   bool    `json:"available"`
			URL         *string `json:"url"`
			Fingerprint *string `json:"fingerprint"`
		} `json:"pgp"`
		Sections []struct {
			ID         string   `json:"id"`
			Title      string   `json:"title"`
			Text       string   `json:"text"`
			Bullets    []string `json:"bullets"`
			BulletKeys []string `json:"bullet_keys"`
		} `json:"sections"`
		Pages []struct {
			Path  string `json:"path"`
			Title string `json:"title"`
		} `json:"pages"`
		Entries []struct {
			Credit   string `json:"credit"`
			Date     string `json:"date"`
			Severity string `json:"severity"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &APIError{Code: "INTERNAL_ERROR", Status: http.StatusInternalServerError, Message: "Public information is unavailable"}
	}
	result := &publicInfoResolver{title: value.Title, description: value.Description, content: value.Content, format: value.Format, policy: value.Policy, name: value.Name, email: value.Email, privacyURL: value.PrivacyURL, expires: value.Expires, policyURL: value.PolicyURL, thanksURL: value.ThanksURL, reportURL: value.ReportURL, sections: []*publicInfoSectionResolver{}, pages: []*publicInfoPageResolver{}, entries: []*securityThanksEntryResolver{}, contacts: []*securityContactResolver{}}
	if value.PGP != nil {
		result.pgp = &pgpInfoResolver{available: value.PGP.Available, url: value.PGP.URL, fingerprint: value.PGP.Fingerprint}
	}
	for _, item := range value.Sections {
		result.sections = append(result.sections, &publicInfoSectionResolver{id: item.ID, title: item.Title, text: item.Text, bullets: item.Bullets, bulletKeys: item.BulletKeys})
	}
	for _, item := range value.Pages {
		result.pages = append(result.pages, &publicInfoPageResolver{path: item.Path, title: item.Title})
	}
	for _, item := range value.Entries {
		result.entries = append(result.entries, &securityThanksEntryResolver{credit: item.Credit, date: item.Date, severity: item.Severity})
	}
	for _, item := range value.Contacts {
		result.contacts = append(result.contacts, &securityContactResolver{kind: item.Type, value: item.Value})
	}
	return result, nil
}

func (r *publicInfoResolver) Title() *string                          { return r.title }
func (r *publicInfoResolver) Description() *string                    { return r.description }
func (r *publicInfoResolver) Content() *string                        { return r.content }
func (r *publicInfoResolver) Format() *string                         { return r.format }
func (r *publicInfoResolver) Policy() *string                         { return r.policy }
func (r *publicInfoResolver) Name() *string                           { return r.name }
func (r *publicInfoResolver) Email() *string                          { return r.email }
func (r *publicInfoResolver) PrivacyURL() *string                     { return r.privacyURL }
func (r *publicInfoResolver) Expires() *string                        { return r.expires }
func (r *publicInfoResolver) PGP() *pgpInfoResolver                   { return r.pgp }
func (r *publicInfoResolver) PolicyURL() *string                      { return r.policyURL }
func (r *publicInfoResolver) ThanksURL() *string                      { return r.thanksURL }
func (r *publicInfoResolver) ReportURL() *string                      { return r.reportURL }
func (r *publicInfoResolver) Contacts() []*securityContactResolver    { return r.contacts }
func (r *publicInfoResolver) Sections() []*publicInfoSectionResolver  { return r.sections }
func (r *publicInfoResolver) Pages() []*publicInfoPageResolver        { return r.pages }
func (r *publicInfoResolver) Entries() []*securityThanksEntryResolver { return r.entries }

type securityPolicyResolver struct{ policy string }
type dpoInfoResolver struct{ name, email, privacyURL string }

func (r *securityPolicyResolver) Policy() string { return r.policy }
func (r *dpoInfoResolver) Name() string          { return r.name }
func (r *dpoInfoResolver) Email() string         { return r.email }
func (r *dpoInfoResolver) PrivacyURL() string    { return r.privacyURL }
func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
func (r *publicInfoSectionResolver) ID() string    { return r.id }
func (r *publicInfoSectionResolver) Title() string { return r.title }
func (r *publicInfoSectionResolver) Text() string  { return r.text }
func (r *publicInfoSectionResolver) Bullets() []string {
	if r.bullets == nil {
		return []string{}
	}
	return r.bullets
}
func (r *publicInfoSectionResolver) BulletKeys() []string {
	if r.bulletKeys == nil {
		return []string{}
	}
	return r.bulletKeys
}
func (r *publicInfoPageResolver) Path() string                          { return r.path }
func (r *publicInfoPageResolver) Title() string                         { return r.title }
func (r *securityThanksEntryResolver) Credit() string                   { return r.credit }
func (r *securityThanksEntryResolver) Date() string                     { return r.date }
func (r *securityThanksEntryResolver) Severity() string                 { return r.severity }
func (r *securityContactResolver) Type() string                         { return r.kind }
func (r *securityContactResolver) Value() string                        { return r.value }
func (r *pgpInfoResolver) Available() bool                              { return r.available }
func (r *pgpInfoResolver) URL() *string                                 { return r.url }
func (r *pgpInfoResolver) Fingerprint() *string                         { return r.fingerprint }
func (r *discoveryResolver) Name() string                               { return r.name }
func (r *discoveryResolver) Version() string                            { return r.version }
func (r *discoveryResolver) API() *discoveryAPIResolver                 { return r.api }
func (r *discoveryResolver) URLs() []string                             { return r.urls }
func (r *discoveryResolver) CLIVersions() []*cliVersionEntryResolver    { return r.cliVersions }
func (r *discoveryResolver) CLIMinVersion() *string                     { return r.cliMinVersion }
func (r *discoveryResolver) Onion() *string                             { return r.onion }
func (r *discoveryResolver) I2P() *string                               { return r.i2p }
func (r *discoveryAPIResolver) CurrentVersion() string                  { return r.currentVersion }
func (r *cliVersionResolver) Version() string                           { return r.version }
func (r *cliVersionResolver) SHA256() string                            { return r.sha256 }
func (r *cliVersionEntryResolver) Key() string                          { return r.key }
func (r *cliVersionEntryResolver) Value() *cliVersionResolver           { return r.value }
func (r *homepageResolver) Title() string                               { return r.title }
func (r *homepageResolver) Description() string                         { return r.description }
func (r *homepageResolver) Badge() *homepageBadgeResolver               { return r.badge }
func (r *homepageResolver) LeadComponent() *string                      { return r.leadComponent }
func (r *homepageResolver) Actions() []*homepageActionResolver          { return r.actions }
func (r *homepageResolver) Stats() []*homepageStatResolver              { return r.stats }
func (r *homepageResolver) Sections() []*homepageSectionResolver        { return r.sections }
func (r *homepageBadgeResolver) Label() string                          { return r.label }
func (r *homepageBadgeResolver) Status() string                         { return r.status }
func (r *homepageActionResolver) ID() string                            { return r.id }
func (r *homepageActionResolver) Label() string                         { return r.label }
func (r *homepageActionResolver) URL() string                           { return r.url }
func (r *homepageActionResolver) Primary() bool                         { return r.primary }
func (r *homepageStatResolver) ID() string                              { return r.id }
func (r *homepageStatResolver) Label() string                           { return r.label }
func (r *homepageStatResolver) Value() string                           { return r.value }
func (r *homepageSectionResolver) ID() string                           { return r.id }
func (r *homepageSectionResolver) Title() string                        { return r.title }
func (r *homepageSectionResolver) Description() string                  { return r.description }
func (r *homepageSectionResolver) Items() []*homepageItemResolver       { return r.items }
func (r *homepageSectionResolver) Commands() []*homepageCommandResolver { return r.commands }
func (r *homepageSectionResolver) Component() *string                   { return r.component }
func (r *homepageItemResolver) ID() string                              { return r.id }
func (r *homepageItemResolver) Label() string                           { return r.label }
func (r *homepageItemResolver) URL() *string                            { return r.url }
func (r *homepageItemResolver) Description() string                     { return r.description }
func (r *homepageCommandResolver) ID() string                           { return r.id }
func (r *homepageCommandResolver) Lang() string                         { return r.lang }
func (r *homepageCommandResolver) Command() string                      { return r.command }

func (q *queryResolver) Health(ctx context.Context) (*healthResolver, error) {
	if q.reader == nil {
		return nil, &APIError{Code: "SERVICE_UNAVAILABLE", Status: http.StatusServiceUnavailable, Message: "Health data is unavailable"}
	}
	request := requestFromContext(ctx)
	if request == nil {
		return nil, errors.New("GraphQL request context is unavailable")
	}
	path := api.APIPath("server/healthz")
	publicRequest := request.Clone(ctx)
	publicRequest.Header = request.Header.Clone()
	publicRequest.Header.Del("Authorization")
	publicRequest.Header.Del("Cookie")
	data, err := q.reader(ctx, publicRequest, path)
	if err != nil {
		return nil, err
	}
	var value struct {
		Project struct {
			Name        string `json:"name"`
			Tagline     string `json:"tagline"`
			Description string `json:"description"`
		} `json:"project"`
		Status          string   `json:"status"`
		PendingRestart  *bool    `json:"pending_restart"`
		RestartReason   []string `json:"restart_reason"`
		DegradedReasons []string `json:"degraded_reasons"`
		Version         string   `json:"version"`
		GoVersion       string   `json:"go_version"`
		Build           struct {
			Commit string `json:"commit"`
			Date   string `json:"date"`
		} `json:"build"`
		Uptime    string    `json:"uptime"`
		Mode      string    `json:"mode"`
		Timestamp time.Time `json:"timestamp"`
		Features  struct {
			Database struct {
				Fallback bool `json:"fallback"`
			} `json:"database"`
			Tor struct {
				Enabled  bool   `json:"enabled"`
				Running  bool   `json:"running"`
				State    string `json:"state"`
				Status   string `json:"status"`
				Hostname string `json:"hostname"`
			} `json:"tor"`
			I2P struct {
				Enabled  bool   `json:"enabled"`
				Running  bool   `json:"running"`
				Status   string `json:"status"`
				State    string `json:"state"`
				Hostname string `json:"hostname"`
				Provider string `json:"provider"`
			} `json:"i2p"`
			GeoIP bool `json:"geoip"`
			Cache struct {
				Fallback bool `json:"fallback"`
			} `json:"cache"`
		} `json:"features"`
		Checks      map[string]string `json:"checks"`
		Stats       map[string]int64  `json:"stats"`
		DBType      string            `json:"db_type"`
		DBLocality  string            `json:"db_locality"`
		Maintenance *struct {
			Reason      string    `json:"reason"`
			Message     string    `json:"message"`
			Since       time.Time `json:"since"`
			SelfHealing struct {
				Enabled     bool       `json:"enabled"`
				Exhausted   bool       `json:"exhausted"`
				Attempts    int32      `json:"attempts"`
				LastAttempt *time.Time `json:"last_attempt"`
				NextAttempt *time.Time `json:"next_attempt"`
			} `json:"self_healing"`
		} `json:"maintenance"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &APIError{Code: "INTERNAL_ERROR", Status: http.StatusInternalServerError, Message: "Health data is unavailable"}
	}
	result := &healthResolver{project: healthProjectResolver{name: value.Project.Name, tagline: value.Project.Tagline, description: value.Project.Description}, status: value.Status, pendingRestart: value.PendingRestart, restartReason: value.RestartReason, degradedReasons: value.DegradedReasons, version: value.Version, goVersion: value.GoVersion, build: healthBuildResolver{commit: value.Build.Commit, date: value.Build.Date}, uptime: value.Uptime, mode: value.Mode, timestamp: value.Timestamp.UTC().Format(time.RFC3339Nano), checks: []*healthCheckResolver{}, stats: []*healthStatResolver{}, dbType: value.DBType, dbLocality: value.DBLocality}
	result.features = healthFeaturesResolver{
		database: &healthDatabaseResolver{fallback: value.Features.Database.Fallback},
		tor:      &overlayResolver{enabled: value.Features.Tor.Enabled, running: value.Features.Tor.Running, state: value.Features.Tor.State, status: value.Features.Tor.Status, hostname: value.Features.Tor.Hostname},
		i2p:      &i2pOverlayResolver{enabled: value.Features.I2P.Enabled, running: value.Features.I2P.Running, status: value.Features.I2P.Status, state: value.Features.I2P.State, hostname: value.Features.I2P.Hostname, provider: value.Features.I2P.Provider},
		geoIP:    value.Features.GeoIP,
		cache:    &healthCacheResolver{fallback: value.Features.Cache.Fallback},
	}
	if result.restartReason == nil {
		result.restartReason = []string{}
	}
	if result.degradedReasons == nil {
		result.degradedReasons = []string{}
	}
	if value.Maintenance != nil {
		maintenance := &healthMaintenanceResolver{reason: value.Maintenance.Reason, message: value.Maintenance.Message, since: value.Maintenance.Since.UTC().Format(time.RFC3339Nano), selfHealing: &healthSelfHealingResolver{enabled: value.Maintenance.SelfHealing.Enabled, exhausted: value.Maintenance.SelfHealing.Exhausted, attempts: value.Maintenance.SelfHealing.Attempts}}
		if value.Maintenance.SelfHealing.LastAttempt != nil {
			formatted := value.Maintenance.SelfHealing.LastAttempt.UTC().Format(time.RFC3339Nano)
			maintenance.selfHealing.lastAttempt = &formatted
		}
		if value.Maintenance.SelfHealing.NextAttempt != nil {
			formatted := value.Maintenance.SelfHealing.NextAttempt.UTC().Format(time.RFC3339Nano)
			maintenance.selfHealing.nextAttempt = &formatted
		}
		result.maintenance = maintenance
	}
	for name, status := range value.Checks {
		result.checks = append(result.checks, &healthCheckResolver{name: name, status: status, message: status})
	}
	sort.Slice(result.checks, func(i, j int) bool { return result.checks[i].name < result.checks[j].name })
	for name, amount := range value.Stats {
		result.stats = append(result.stats, &healthStatResolver{name: name, value: int64Scalar(amount)})
	}
	sort.Slice(result.stats, func(i, j int) bool { return result.stats[i].name < result.stats[j].name })
	return result, nil
}

func (r *healthResolver) Project() *healthProjectResolver                    { return &r.project }
func (r *healthResolver) Status() string                                     { return r.status }
func (r *healthResolver) PendingRestart() *bool                              { return r.pendingRestart }
func (r *healthResolver) RestartReason() []string                            { return r.restartReason }
func (r *healthResolver) DegradedReasons() []string                          { return r.degradedReasons }
func (r *healthResolver) Version() string                                    { return r.version }
func (r *healthResolver) GoVersion() string                                  { return r.goVersion }
func (r *healthResolver) Build() *healthBuildResolver                        { return &r.build }
func (r *healthResolver) Uptime() string                                     { return r.uptime }
func (r *healthResolver) Mode() string                                       { return r.mode }
func (r *healthResolver) Timestamp() string                                  { return r.timestamp }
func (r *healthResolver) Features() *healthFeaturesResolver                  { return &r.features }
func (r *healthResolver) Checks() []*healthCheckResolver                     { return r.checks }
func (r *healthResolver) Stats() []*healthStatResolver                       { return r.stats }
func (r *healthResolver) DBType() string                                     { return r.dbType }
func (r *healthResolver) DBLocality() string                                 { return r.dbLocality }
func (r *healthResolver) Maintenance() *healthMaintenanceResolver            { return r.maintenance }
func (r *healthMaintenanceResolver) Reason() string                          { return r.reason }
func (r *healthMaintenanceResolver) Message() string                         { return r.message }
func (r *healthMaintenanceResolver) Since() string                           { return r.since }
func (r *healthMaintenanceResolver) SelfHealing() *healthSelfHealingResolver { return r.selfHealing }
func (r *healthSelfHealingResolver) Enabled() bool                           { return r.enabled }
func (r *healthSelfHealingResolver) Exhausted() bool                         { return r.exhausted }
func (r *healthSelfHealingResolver) Attempts() int32                         { return r.attempts }
func (r *healthSelfHealingResolver) LastAttempt() *string                    { return r.lastAttempt }
func (r *healthSelfHealingResolver) NextAttempt() *string                    { return r.nextAttempt }
func (r *healthProjectResolver) Name() string                                { return r.name }
func (r *healthProjectResolver) Tagline() string                             { return r.tagline }
func (r *healthProjectResolver) Description() string                         { return r.description }
func (r *healthBuildResolver) Commit() string                                { return r.commit }
func (r *healthBuildResolver) Date() string                                  { return r.date }
func (r *healthFeaturesResolver) Database() *healthDatabaseResolver          { return r.database }
func (r *healthFeaturesResolver) Tor() *overlayResolver                      { return r.tor }
func (r *healthFeaturesResolver) I2P() *i2pOverlayResolver                   { return r.i2p }
func (r *healthFeaturesResolver) GeoIP() bool                                { return r.geoIP }
func (r *healthFeaturesResolver) Cache() *healthCacheResolver                { return r.cache }
func (r *healthDatabaseResolver) Fallback() bool                             { return r.fallback }
func (r *healthCacheResolver) Fallback() bool                                { return r.fallback }
func (r *overlayResolver) Enabled() bool                                     { return r.enabled }
func (r *overlayResolver) Running() bool                                     { return r.running }
func (r *overlayResolver) State() string                                     { return r.state }
func (r *overlayResolver) Status() string                                    { return r.status }
func (r *overlayResolver) Hostname() string                                  { return r.hostname }
func (r *i2pOverlayResolver) Enabled() bool                                  { return r.enabled }
func (r *i2pOverlayResolver) Running() bool                                  { return r.running }
func (r *i2pOverlayResolver) Status() string                                 { return r.status }
func (r *i2pOverlayResolver) State() string                                  { return r.state }
func (r *i2pOverlayResolver) Hostname() string                               { return r.hostname }
func (r *i2pOverlayResolver) Provider() string                               { return r.provider }
func (r *healthCheckResolver) Name() string                                  { return r.name }
func (r *healthCheckResolver) Status() string                                { return r.status }
func (r *healthCheckResolver) Message() string                               { return r.message }
func (r *healthStatResolver) Name() string                                   { return r.name }
func (r *healthStatResolver) Value() int64Scalar                             { return r.value }

func (q *queryResolver) Stats() *statsResolver {
	return &statsResolver{total: int32(q.service.Count()), version: q.version, source: "embedded country dataset"}
}

func (r *countryResolver) Name() *countryNameResolver {
	return &countryNameResolver{value: r.value.Name}
}
func (r *countryResolver) Cca2() string      { return r.value.CCA2 }
func (r *countryResolver) Cca3() string      { return r.value.CCA3 }
func (r *countryResolver) Ccn3() string      { return r.value.NumericCode }
func (r *countryResolver) Capital() []string { return r.value.Capital }
func (r *countryResolver) Region() string    { return r.value.Region }
func (r *countryResolver) Subregion() string { return r.value.Subregion }
func (r *countryResolver) Currencies() []*currencyEntryResolver {
	codes := make([]string, 0, len(r.value.Currencies))
	for code := range r.value.Currencies {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	items := make([]*currencyEntryResolver, 0, len(codes))
	for _, code := range codes {
		items = append(items, &currencyEntryResolver{key: code, value: r.value.Currencies[code]})
	}
	return items
}

func (r *countryResolver) Languages() []*languageEntryResolver {
	codes := make([]string, 0, len(r.value.Languages))
	for code := range r.value.Languages {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	items := make([]*languageEntryResolver, 0, len(codes))
	for _, code := range codes {
		items = append(items, &languageEntryResolver{key: code, value: r.value.Languages[code]})
	}
	return items
}

func (r *countryResolver) Population() *int64Scalar {
	if r.value.Population == nil {
		return nil
	}
	value := int64Scalar(*r.value.Population)
	return &value
}

func (r *countryResolver) PopulationYear() *int32 {
	if r.value.PopulationYear == 0 {
		return nil
	}
	value := int32(r.value.PopulationYear)
	return &value
}
func (r *countryResolver) Area() float64       { return r.value.Area }
func (r *countryResolver) Flag() string        { return r.value.Flag }
func (r *countryResolver) FlagSvgURL() string  { return r.value.FlagSVGURL }
func (r *countryResolver) Timezones() []string { return r.value.Timezones }
func (r *countryResolver) Latlng() []float64   { return r.value.LatLng }
func (r *countryResolver) Borders() []string   { return r.value.Borders }
func (r *countryResolver) Tld() []string       { return r.value.TLD }

type countryNameResolver struct{ value countries.CountryName }

func (r *countryNameResolver) Common() string   { return r.value.Common }
func (r *countryNameResolver) Official() string { return r.value.Official }

type currencyEntryResolver struct {
	key   string
	value countries.Currency
}

func (r *currencyEntryResolver) Key() string { return r.key }
func (r *currencyEntryResolver) Value() *currencyValueResolver {
	return &currencyValueResolver{value: r.value}
}

type currencyValueResolver struct{ value countries.Currency }

func (r *currencyValueResolver) Name() string   { return r.value.Name }
func (r *currencyValueResolver) Symbol() string { return r.value.Symbol }

type languageEntryResolver struct{ key, value string }

func (r *languageEntryResolver) Key() string   { return r.key }
func (r *languageEntryResolver) Value() string { return r.value }

func (r *distanceResolver) Distance() float64 { return r.distance }

func (r *statsResolver) TotalCountries() int32 { return r.total }
func (r *statsResolver) Version() string       { return r.version }
func (r *statsResolver) DataSource() string    { return r.source }
