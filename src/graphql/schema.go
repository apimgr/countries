// Package graphql generates the GraphQL schema from its Go field annotations.
package graphql

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/apimgr/countries/src/common/i18n"
)

//go:generate go run ./cmd/schema-gen

type querySchema struct {
	Countries       struct{} `graphql:"countries(page: Int, limit: Int, q: String, code: String, region: String, currency: String, language: String): [Country!]!"`
	CountriesCode   struct{} `graphql:"countriesCode(code: String!): Country"`
	CountriesSearch struct{} `graphql:"countriesSearch(q: String, code: String, region: String, currency: String, language: String): [Country!]!"`
	Coordinates     struct{} `graphql:"coordinates(lat: Float!, lon: Float!): CountryDistance"`
	Nearby          struct{} `graphql:"nearby(lat: Float!, lon: Float!, radius: Float): [CountryDistance!]!"`
	Stats           struct{} `graphql:"stats: Stats!"`
	Count           struct{} `graphql:"count: Count!"`
	Health          struct{} `graphql:"health: Health!"`
	Get             struct{} `graphql:"get: Discovery!"`
	Autodiscover    struct{} `graphql:"autodiscover: Discovery!"`
	Homepage        struct{} `graphql:"homepage(lang: String): Homepage!"`
	About           struct{} `graphql:"about: PublicInfo!"`
	Help            struct{} `graphql:"help: PublicInfo!"`
	HelpMcp         struct{} `graphql:"helpMcp: PublicInfo!"`
	Terms           struct{} `graphql:"terms: PublicInfo!"`
	Security        struct{} `graphql:"security: PublicInfo!"`
	SecurityPolicy  struct{} `graphql:"securityPolicy: SecurityPolicy!"`
	SecurityThanks  struct{} `graphql:"securityThanks: SecurityThanks!"`
	Dpo             struct{} `graphql:"dpo: DPOInfo!"`
}

var schemaScalars = []string{"Int64"}

type countSchema struct {
	Count struct{} `graphql:"count: Int!"`
}

type healthSchema struct {
	Project         struct{}   `graphql:"project: HealthProject!"`
	Status          struct{}   `graphql:"status: String!"`
	PendingRestart  *bool      `graphql:"pendingRestart: Boolean"`
	RestartReason   []string   `graphql:"restartReason: [String!]!"`
	DegradedReasons []string   `graphql:"degradedReasons: [String!]!"`
	Version         struct{}   `graphql:"version: String!"`
	GoVersion       struct{}   `graphql:"goVersion: String!"`
	Build           struct{}   `graphql:"build: HealthBuild!"`
	Uptime          struct{}   `graphql:"uptime: String!"`
	Mode            struct{}   `graphql:"mode: String!"`
	Timestamp       struct{}   `graphql:"timestamp: String!"`
	Features        struct{}   `graphql:"features: HealthFeatures!"`
	Checks          []struct{} `graphql:"checks: [HealthCheck!]!"`
	Stats           []struct{} `graphql:"stats: [HealthStat!]!"`
	DBType          struct{}   `graphql:"dbType: String!"`
	DBLocality      struct{}   `graphql:"dbLocality: String!"`
	Maintenance     struct{}   `graphql:"maintenance: HealthMaintenance"`
}
type healthMaintenanceSchema struct {
	Reason      struct{} `graphql:"reason: String!"`
	Message     struct{} `graphql:"message: String!"`
	Since       struct{} `graphql:"since: String!"`
	SelfHealing struct{} `graphql:"selfHealing: HealthSelfHealing!"`
}
type healthSelfHealingSchema struct {
	Enabled     struct{} `graphql:"enabled: Boolean!"`
	Exhausted   struct{} `graphql:"exhausted: Boolean!"`
	Attempts    struct{} `graphql:"attempts: Int!"`
	LastAttempt struct{} `graphql:"lastAttempt: String"`
	NextAttempt struct{} `graphql:"nextAttempt: String"`
}

type healthProjectSchema struct {
	Name        struct{} `graphql:"name: String!"`
	Tagline     struct{} `graphql:"tagline: String!"`
	Description struct{} `graphql:"description: String!"`
}
type healthBuildSchema struct {
	Commit struct{} `graphql:"commit: String!"`
	Date   struct{} `graphql:"date: String!"`
}
type healthFeaturesSchema struct {
	Database struct{} `graphql:"database: HealthDatabase!"`
	Tor      struct{} `graphql:"tor: Overlay!"`
	I2P      struct{} `graphql:"i2p: I2POverlay!"`
	GeoIP    struct{} `graphql:"geoip: Boolean!"`
	Cache    struct{} `graphql:"cache: HealthCache!"`
}
type healthDatabaseSchema struct {
	Fallback struct{} `graphql:"fallback: Boolean!"`
}
type healthCacheSchema struct {
	Fallback struct{} `graphql:"fallback: Boolean!"`
}
type overlaySchema struct {
	Enabled  struct{} `graphql:"enabled: Boolean!"`
	Running  struct{} `graphql:"running: Boolean!"`
	State    struct{} `graphql:"state: String!"`
	Status   struct{} `graphql:"status: String!"`
	Hostname struct{} `graphql:"hostname: String!"`
}
type i2pOverlaySchema struct {
	Enabled  struct{} `graphql:"enabled: Boolean!"`
	Running  struct{} `graphql:"running: Boolean!"`
	Status   struct{} `graphql:"status: String!"`
	State    struct{} `graphql:"state: String!"`
	Hostname struct{} `graphql:"hostname: String!"`
	Provider struct{} `graphql:"provider: String!"`
}
type healthCheckSchema struct {
	Name    struct{} `graphql:"name: String!"`
	Status  struct{} `graphql:"status: String!"`
	Message struct{} `graphql:"message: String!"`
}
type healthStatSchema struct {
	Name  struct{} `graphql:"name: String!"`
	Value struct{} `graphql:"value: Int64!"`
}

type publicInfoSchema struct {
	Title       struct{}   `graphql:"title: String"`
	Description struct{}   `graphql:"description: String"`
	Content     struct{}   `graphql:"content: String"`
	Format      struct{}   `graphql:"format: String"`
	Policy      struct{}   `graphql:"policy: String"`
	Name        struct{}   `graphql:"name: String"`
	Email       struct{}   `graphql:"email: String"`
	PrivacyURL  struct{}   `graphql:"privacyUrl: String"`
	Contacts    []struct{} `graphql:"contacts: [SecurityContact!]!"`
	Expires     struct{}   `graphql:"expires: String"`
	PGP         struct{}   `graphql:"pgp: PGPInfo"`
	PolicyURL   struct{}   `graphql:"policyUrl: String"`
	ThanksURL   struct{}   `graphql:"thanksUrl: String"`
	ReportURL   struct{}   `graphql:"reportUrl: String"`
	Sections    []struct{} `graphql:"sections: [PublicInfoSection!]!"`
	Pages       []struct{} `graphql:"pages: [PublicInfoPage!]!"`
	Entries     []struct{} `graphql:"entries: [SecurityThanksEntry!]!"`
}
type publicInfoSectionSchema struct {
	ID         struct{}   `graphql:"id: String!"`
	Title      struct{}   `graphql:"title: String!"`
	Text       struct{}   `graphql:"text: String!"`
	Bullets    []struct{} `graphql:"bullets: [String!]!"`
	BulletKeys []struct{} `graphql:"bulletKeys: [String!]!"`
}
type publicInfoPageSchema struct {
	Path  struct{} `graphql:"path: String!"`
	Title struct{} `graphql:"title: String!"`
}
type securityPolicySchema struct {
	Policy struct{} `graphql:"policy: String!"`
}
type securityThanksSchema struct {
	Entries []struct{} `graphql:"entries: [SecurityThanksEntry!]!"`
}
type dpoInfoSchema struct {
	Name       struct{} `graphql:"name: String!"`
	Email      struct{} `graphql:"email: String!"`
	PrivacyURL struct{} `graphql:"privacyUrl: String!"`
}
type securityThanksEntrySchema struct {
	Credit   struct{} `graphql:"credit: String!"`
	Date     struct{} `graphql:"date: String!"`
	Severity struct{} `graphql:"severity: String!"`
}
type securityContactSchema struct {
	Type  struct{} `graphql:"type: String!"`
	Value struct{} `graphql:"value: String!"`
}
type pgpInfoSchema struct {
	Available   struct{} `graphql:"available: Boolean!"`
	URL         struct{} `graphql:"url: String"`
	Fingerprint struct{} `graphql:"fingerprint: String"`
}
type discoverySchema struct {
	Name          struct{}   `graphql:"name: String!"`
	Version       struct{}   `graphql:"version: String!"`
	API           struct{}   `graphql:"api: DiscoveryAPI!"`
	URLs          []struct{} `graphql:"urls: [String!]!"`
	CLIVersions   []struct{} `graphql:"cliVersions: [CLIVersionEntry!]!"`
	CLIMinVersion struct{}   `graphql:"cliMinVersion: String"`
	Onion         struct{}   `graphql:"onion: String"`
	I2P           struct{}   `graphql:"i2p: String"`
}
type discoveryAPISchema struct {
	CurrentVersion struct{} `graphql:"currentVersion: String!"`
}
type cliVersionEntrySchema struct {
	Key   struct{} `graphql:"key: String!"`
	Value struct{} `graphql:"value: CLIVersion!"`
}
type cliVersionSchema struct {
	Version struct{} `graphql:"version: String!"`
	SHA256  struct{} `graphql:"sha256: String!"`
}
type homepageSchema struct {
	Title         struct{}   `graphql:"title: String!"`
	Description   struct{}   `graphql:"description: String!"`
	Badge         struct{}   `graphql:"badge: HomepageBadge"`
	LeadComponent struct{}   `graphql:"leadComponent: String"`
	Actions       []struct{} `graphql:"actions: [HomepageAction!]!"`
	Stats         []struct{} `graphql:"stats: [HomepageStat!]!"`
	Sections      []struct{} `graphql:"sections: [HomepageSection!]!"`
}
type homepageBadgeSchema struct {
	Label  struct{} `graphql:"label: String!"`
	Status struct{} `graphql:"status: String!"`
}
type homepageActionSchema struct {
	ID      struct{} `graphql:"id: String!"`
	Label   struct{} `graphql:"label: String!"`
	URL     struct{} `graphql:"url: String!"`
	Primary struct{} `graphql:"primary: Boolean!"`
}
type homepageStatSchema struct {
	ID    struct{} `graphql:"id: String!"`
	Label struct{} `graphql:"label: String!"`
	Value struct{} `graphql:"value: String!"`
}
type homepageSectionSchema struct {
	ID          struct{}   `graphql:"id: String!"`
	Title       struct{}   `graphql:"title: String!"`
	Description struct{}   `graphql:"description: String!"`
	Items       []struct{} `graphql:"items: [HomepageItem!]!"`
	Commands    []struct{} `graphql:"commands: [HomepageCommand!]!"`
	Component   struct{}   `graphql:"component: String"`
}
type homepageItemSchema struct {
	ID          struct{} `graphql:"id: String!"`
	Label       struct{} `graphql:"label: String!"`
	URL         struct{} `graphql:"url: String"`
	Description struct{} `graphql:"description: String!"`
}
type homepageCommandSchema struct {
	ID      struct{} `graphql:"id: String!"`
	Lang    struct{} `graphql:"lang: String!"`
	Command struct{} `graphql:"command: String!"`
}

type int64Scalar int64

func (int64Scalar) ImplementsGraphQLType(name string) bool { return name == "Int64" }
func (v *int64Scalar) UnmarshalGraphQL(input interface{}) error {
	value, ok := input.(int64)
	if !ok {
		return fmt.Errorf("Int64 must be an integer")
	}
	*v = int64Scalar(value)
	return nil
}
func (v int64Scalar) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatInt(int64(v), 10)), nil
}

type countrySchema struct {
	Name           struct{} `graphql:"name: CountryName!"`
	CCA2           struct{} `graphql:"cca2: String!"`
	CCA3           struct{} `graphql:"cca3: String!"`
	NumericCode    struct{} `graphql:"ccn3: String!"`
	Capital        struct{} `graphql:"capital: [String!]!"`
	Region         struct{} `graphql:"region: String!"`
	Subregion      struct{} `graphql:"subregion: String!"`
	Currencies     struct{} `graphql:"currencies: [CurrencyEntry!]!"`
	Languages      struct{} `graphql:"languages: [LanguageEntry!]!"`
	Population     struct{} `graphql:"population: Int64"`
	PopulationYear struct{} `graphql:"populationYear: Int"`
	Area           struct{} `graphql:"area: Float!"`
	Flag           struct{} `graphql:"flag: String!"`
	FlagSvgURL     struct{} `graphql:"flagSvgUrl: String!"`
	Timezones      struct{} `graphql:"timezones: [String!]!"`
	Latlng         struct{} `graphql:"latlng: [Float!]!"`
	Borders        struct{} `graphql:"borders: [String!]!"`
	TLD            struct{} `graphql:"tld: [String!]!"`
}

type countryNameSchema struct {
	Common   struct{} `graphql:"common: String!"`
	Official struct{} `graphql:"official: String!"`
}

type currencySchema struct {
	Name   struct{} `graphql:"name: String!"`
	Symbol struct{} `graphql:"symbol: String!"`
}

type currencyEntrySchema struct {
	Key   struct{} `graphql:"key: String!"`
	Value struct{} `graphql:"value: Currency!"`
}

type languageEntrySchema struct {
	Key   struct{} `graphql:"key: String!"`
	Value struct{} `graphql:"value: String!"`
}

type countryDistanceSchema struct {
	Name           struct{} `graphql:"name: CountryName!"`
	CCA2           struct{} `graphql:"cca2: String!"`
	CCA3           struct{} `graphql:"cca3: String!"`
	NumericCode    struct{} `graphql:"ccn3: String!"`
	Capital        struct{} `graphql:"capital: [String!]!"`
	Region         struct{} `graphql:"region: String!"`
	Subregion      struct{} `graphql:"subregion: String!"`
	Currencies     struct{} `graphql:"currencies: [CurrencyEntry!]!"`
	Languages      struct{} `graphql:"languages: [LanguageEntry!]!"`
	Population     struct{} `graphql:"population: Int64"`
	PopulationYear struct{} `graphql:"populationYear: Int"`
	Area           struct{} `graphql:"area: Float!"`
	Flag           struct{} `graphql:"flag: String!"`
	FlagSvgURL     struct{} `graphql:"flagSvgUrl: String!"`
	Timezones      struct{} `graphql:"timezones: [String!]!"`
	Latlng         struct{} `graphql:"latlng: [Float!]!"`
	Borders        struct{} `graphql:"borders: [String!]!"`
	TLD            struct{} `graphql:"tld: [String!]!"`
	Distance       struct{} `graphql:"distance: Float!"`
}

type statsSchema struct {
	TotalCountries struct{} `graphql:"totalCountries: Int!"`
	Version        struct{} `graphql:"version: String!"`
	DataSource     struct{} `graphql:"dataSource: String!"`
}

type schemaType struct {
	name   string
	typeOf reflect.Type
}

var schemaTypes = []schemaType{
	{name: "Query", typeOf: reflect.TypeOf(querySchema{})},
	{name: "Count", typeOf: reflect.TypeOf(countSchema{})},
	{name: "Health", typeOf: reflect.TypeOf(healthSchema{})},
	{name: "HealthMaintenance", typeOf: reflect.TypeOf(healthMaintenanceSchema{})},
	{name: "HealthSelfHealing", typeOf: reflect.TypeOf(healthSelfHealingSchema{})},
	{name: "HealthProject", typeOf: reflect.TypeOf(healthProjectSchema{})},
	{name: "HealthBuild", typeOf: reflect.TypeOf(healthBuildSchema{})},
	{name: "HealthFeatures", typeOf: reflect.TypeOf(healthFeaturesSchema{})},
	{name: "HealthDatabase", typeOf: reflect.TypeOf(healthDatabaseSchema{})},
	{name: "HealthCache", typeOf: reflect.TypeOf(healthCacheSchema{})},
	{name: "Overlay", typeOf: reflect.TypeOf(overlaySchema{})},
	{name: "I2POverlay", typeOf: reflect.TypeOf(i2pOverlaySchema{})},
	{name: "HealthCheck", typeOf: reflect.TypeOf(healthCheckSchema{})},
	{name: "HealthStat", typeOf: reflect.TypeOf(healthStatSchema{})},
	{name: "PublicInfo", typeOf: reflect.TypeOf(publicInfoSchema{})},
	{name: "SecurityPolicy", typeOf: reflect.TypeOf(securityPolicySchema{})},
	{name: "SecurityThanks", typeOf: reflect.TypeOf(securityThanksSchema{})},
	{name: "DPOInfo", typeOf: reflect.TypeOf(dpoInfoSchema{})},
	{name: "PublicInfoSection", typeOf: reflect.TypeOf(publicInfoSectionSchema{})},
	{name: "PublicInfoPage", typeOf: reflect.TypeOf(publicInfoPageSchema{})},
	{name: "SecurityThanksEntry", typeOf: reflect.TypeOf(securityThanksEntrySchema{})},
	{name: "SecurityContact", typeOf: reflect.TypeOf(securityContactSchema{})},
	{name: "PGPInfo", typeOf: reflect.TypeOf(pgpInfoSchema{})},
	{name: "Discovery", typeOf: reflect.TypeOf(discoverySchema{})},
	{name: "DiscoveryAPI", typeOf: reflect.TypeOf(discoveryAPISchema{})},
	{name: "CLIVersionEntry", typeOf: reflect.TypeOf(cliVersionEntrySchema{})},
	{name: "CLIVersion", typeOf: reflect.TypeOf(cliVersionSchema{})},
	{name: "Homepage", typeOf: reflect.TypeOf(homepageSchema{})},
	{name: "HomepageBadge", typeOf: reflect.TypeOf(homepageBadgeSchema{})},
	{name: "HomepageAction", typeOf: reflect.TypeOf(homepageActionSchema{})},
	{name: "HomepageStat", typeOf: reflect.TypeOf(homepageStatSchema{})},
	{name: "HomepageSection", typeOf: reflect.TypeOf(homepageSectionSchema{})},
	{name: "HomepageItem", typeOf: reflect.TypeOf(homepageItemSchema{})},
	{name: "HomepageCommand", typeOf: reflect.TypeOf(homepageCommandSchema{})},
	{name: "Country", typeOf: reflect.TypeOf(countrySchema{})},
	{name: "CountryName", typeOf: reflect.TypeOf(countryNameSchema{})},
	{name: "Currency", typeOf: reflect.TypeOf(currencySchema{})},
	{name: "CurrencyEntry", typeOf: reflect.TypeOf(currencyEntrySchema{})},
	{name: "LanguageEntry", typeOf: reflect.TypeOf(languageEntrySchema{})},
	{name: "CountryDistance", typeOf: reflect.TypeOf(countryDistanceSchema{})},
	{name: "Stats", typeOf: reflect.TypeOf(statsSchema{})},
}

// RouteMetadata supplies the registered API route information used to expose public reads.
type RouteMetadata struct {
	Method      string
	Kind        string
	Path        string
	OperationID string
	Auth        string
	Listed      bool
	Internal    bool
	Binary      string
}

// SchemaSDL returns the English SDL generated from the graphql annotations.
func SchemaSDL() string {
	return SchemaSDLForLanguage("en")
}

// SchemaSDLForLanguage returns the schema with localized type and field descriptions.
func SchemaSDLForLanguage(lang string) string {
	schema, _ := SchemaSDLForRoutes(lang, nil)
	return schema
}

// SchemaSDLForRoutes derives the public Query fields from registered routes and
// rejects route fields that lack a matching resolver declaration.
func SchemaSDLForRoutes(lang string, routes []RouteMetadata) (string, error) {
	var routeFields map[string]struct{}
	if routes != nil {
		routeFields = graphqlFieldsForRoutes(routes)
	}
	var output strings.Builder
	for _, scalar := range schemaScalars {
		fmt.Fprintf(&output, "scalar %s\n\n", scalar)
	}
	for _, schema := range schemaTypes {
		typeDescription := i18n.TranslateFormat(lang, "graphql.type_description", map[string]string{"type": schema.name})
		fmt.Fprintf(&output, "\"\"\"%s\"\"\"\n", typeDescription)
		fmt.Fprintf(&output, "type %s {\n", schema.name)
		for index := 0; index < schema.typeOf.NumField(); index++ {
			field := schema.typeOf.Field(index)
			annotation := field.Tag.Get("graphql")
			if annotation == "" {
				continue
			}
			fieldName := strings.SplitN(annotation, ":", 2)[0]
			fieldName = strings.TrimSpace(strings.SplitN(fieldName, "(", 2)[0])
			if schema.name == "Query" && routeFields != nil {
				if _, included := routeFields[fieldName]; !included {
					continue
				}
				delete(routeFields, fieldName)
			}
			fieldDescription := i18n.TranslateFormat(lang, "graphql.field_description", map[string]string{
				"field": fieldName,
				"type":  schema.name,
			})
			fmt.Fprintf(&output, "  \"\"\"%s\"\"\"\n", fieldDescription)
			fmt.Fprintf(&output, "  %s\n", annotation)
		}
		output.WriteString("}\n\n")
	}
	if len(routeFields) > 0 {
		missing := make([]string, 0, len(routeFields))
		for field := range routeFields {
			missing = append(missing, field)
		}
		sort.Strings(missing)
		return "", fmt.Errorf("registered public API reads have no GraphQL resolver fields: %s", strings.Join(missing, ", "))
	}
	return strings.TrimSpace(output.String()) + "\n", nil
}

func graphqlFieldsForRoutes(routes []RouteMetadata) map[string]struct{} {
	fields := make(map[string]struct{})
	for _, route := range routes {
		if route.Method != "GET" || route.Kind != "api" || !route.Listed || route.Internal || route.Binary != "" || route.Auth != "none" {
			continue
		}
		if strings.Contains(route.Path, "/server/preferences") || strings.Contains(route.Path, "/server/privacy") ||
			strings.Contains(route.Path, "/server/contact") ||
			strings.Contains(route.Path, "/server/graphql") || strings.Contains(route.Path, "/server/swagger") ||
			route.Path == "/api/swagger" || route.Path == "/api/graphql" {
			continue
		}
		if route.Path == "/api/healthz" || strings.HasSuffix(route.Path, "/server/healthz") || strings.HasSuffix(route.Path, "/server/healthz.txt") {
			fields["health"] = struct{}{}
			continue
		}
		name := route.OperationID
		for _, prefix := range []string{"get", "list", "read", "fetch"} {
			if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
				name = name[len(prefix):]
				break
			}
		}
		if name == "" {
			continue
		}
		name = strings.ToLower(name[:1]) + name[1:]
		fields[name] = struct{}{}
	}
	return fields
}
