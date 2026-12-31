package swagger

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/go-chi/chi/v5"
)

func TestServedSpecFiltersSupersetAndSetsRequestOrigin(t *testing.T) {
	snapshot := []byte(`{"openapi":"3.1.0","info":{"title":"Countries API","version":"generated"},"servers":[{"url":"/"}],"paths":{"/api/v1/visible":{"get":{"operationId":"getVisible","x-mounted-when":"feature.enabled","responses":{"200":{"description":"ok"}}}},"/api/v1/unlisted":{"get":{"operationId":"getUnlisted","x-listed":false,"responses":{"200":{"description":"ok"}}}},"/api/v1/absent":{"get":{"operationId":"getAbsent","responses":{"200":{"description":"ok"}}}}}}`)
	router := chi.NewRouter()
	router.Get("/api/v1/visible", http.NotFound)
	router.Get("/api/v1/unlisted", http.NotFound)
	spec, err := ServedSpecFromSnapshot(snapshot, "9.8.7", "http://example.onion", router)
	if err != nil {
		t.Fatal(err)
	}
	if spec["servers"].([]interface{})[0].(map[string]interface{})["url"] != "http://example.onion" {
		t.Fatalf("server URL does not reflect request origin: %#v", spec["servers"])
	}
	if spec["info"].(map[string]interface{})["version"] != "9.8.7" {
		t.Fatalf("served info version was not updated: %#v", spec["info"])
	}
	paths := spec["paths"].(map[string]interface{})
	if len(paths) != 1 || paths["/api/v1/visible"] == nil {
		t.Fatalf("served paths = %#v, want only mounted and listed route", paths)
	}
}

func TestServedSpecConditionAndMissingOriginFiltering(t *testing.T) {
	snapshot := []byte(`{"openapi":"3.1.0","info":{"title":"Countries API","version":"generated"},"servers":[{"url":"/"}],"paths":{"/api/v1/conditional":{"get":{"operationId":"getConditional","x-mounted-when":"feature.enabled","responses":{"200":{"description":"ok"}}}}}}`)
	router := chi.NewRouter()
	router.Get("/api/v1/conditional", http.NotFound)
	specification, err := ServedSpecFromSnapshotWithMountCondition(snapshot, "test", "", router, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := specification["servers"]; exists {
		t.Fatalf("served spec retained a relative server URL without an origin: %#v", specification["servers"])
	}
	if paths := specification["paths"].(map[string]interface{}); len(paths) != 0 {
		t.Fatalf("disabled conditional route remained in served spec: %#v", paths)
	}
}

func TestSupersetSpecOmitsInternalRoutesAndListsAuthenticatedRoutes(t *testing.T) {
	spec, err := SupersetSpec("generated")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(spec["paths"])
	if err != nil {
		t.Fatal(err)
	}
	paths := string(encoded)
	for _, forbidden := range []string{"/metrics", "/debug/", "/server/metrics"} {
		if strings.Contains(paths, forbidden) {
			t.Errorf("OpenAPI superset includes internal path %q", forbidden)
		}
	}
	pathsMap := spec["paths"].(map[string]interface{})
	if pathsMap["/api/healthz.txt"] != nil {
		t.Fatal("superset includes the unsupported unversioned health text route")
	}
	for path, method := range map[string]string{
		"/api/v1/server/preferences/tokens": "get",
		"/api/v1/server/auth/check":         "get",
		"/api/v1/server/mcp":                "post",
		"/api/mcp":                          "post",
		"/mcp":                              "post",
	} {
		pathItem, ok := pathsMap[path].(map[string]interface{})
		if !ok {
			t.Fatalf("superset omits authenticated route %s", path)
		}
		operation, ok := pathItem[method].(map[string]interface{})
		if !ok {
			t.Fatalf("superset omits authenticated operation %s %s", method, path)
		}
		if operation["x-listed"] == false {
			t.Errorf("authenticated route %s %s is incorrectly unlisted", method, path)
		}
		security, ok := operation["security"].([]interface{})
		if !ok || len(security) == 0 {
			t.Errorf("authenticated route %s %s has no bearer security requirement", method, path)
		}
	}
}

func TestRouteDefinitionsExposeReusableOperationMetadata(t *testing.T) {
	definitions, err := RouteDefinitions()
	if err != nil {
		t.Fatalf("RouteDefinitions: %v", err)
	}
	byKey := make(map[string]RouteRecord, len(definitions))
	for _, definition := range definitions {
		key := definition.Method + " " + definition.Path
		if _, exists := byKey[key]; exists {
			t.Fatalf("duplicate route definition %s", key)
		}
		byKey[key] = definition
	}
	for _, key := range []string{"GET /api/v1/countries", "GET /api/v1/countries/{code}", "POST /api/v1/coordinates", "GET /api/v1/server/healthz"} {
		definition, exists := byKey[key]
		if !exists {
			t.Errorf("route definition %s is missing", key)
			continue
		}
		if definition.OperationID == "" || definition.Summary == "" || definition.Response == nil || definition.Metadata == nil {
			t.Errorf("route definition %s is missing OpenAPI metadata: %#v", key, definition)
		}
	}
	count, exists := byKey["GET /api/v1/count"]
	if !exists || count.Primary != "count" {
		t.Fatalf("count route definition = %#v, want explicit primary field count", count)
	}
	for _, key := range []string{"GET /api/v1/stats.txt", "GET /api/v1/count.txt"} {
		if _, exists := byKey[key]; exists {
			t.Errorf("representation suffix %s was registered as a separate route", key)
		}
	}
	if _, exists := byKey["GET /api/v1/server/metrics"]; exists {
		t.Fatal("internal metrics route leaked into public route definitions")
	}
}

func TestSpecSerializesRouteDefinitionCatalog(t *testing.T) {
	definitions, err := RouteDefinitions()
	if err != nil {
		t.Fatalf("RouteDefinitions: %v", err)
	}
	fromRecords, err := Spec("generated", nil, definitions)
	if err != nil {
		t.Fatalf("Spec from route definitions: %v", err)
	}
	fromCatalog, err := SupersetSpec("generated")
	if err != nil {
		t.Fatalf("SupersetSpec: %v", err)
	}
	if !reflect.DeepEqual(fromRecords["paths"], fromCatalog["paths"]) {
		t.Fatal("OpenAPI paths differ when serialized from the explicit RouteDefinition catalog")
	}
	paths := fromRecords["paths"].(map[string]interface{})
	operatorPath, _ := paths["/api/v1/server/metrics/prometheus"].(map[string]interface{})
	if operatorPath != nil {
		t.Fatal("internal metrics appeared in the catalog OpenAPI paths")
	}
	operatorPath, _ = paths["/api/v1/cli/binaries/{filename}"].(map[string]interface{})
	if operatorPath == nil {
		t.Fatal("binary route missing from the route-definition OpenAPI superset")
	}
}

func TestSupersetPathsMatchEmbeddedOpenAPISnapshot(t *testing.T) {
	snapshot, err := snapshotFS.ReadFile("openapi.json")
	if err != nil {
		t.Fatalf("read embedded OpenAPI snapshot: %v", err)
	}
	var embedded map[string]interface{}
	if err := json.Unmarshal(snapshot, &embedded); err != nil {
		t.Fatalf("decode embedded OpenAPI snapshot: %v", err)
	}
	specification, err := SupersetSpec("generated")
	if err != nil {
		t.Fatalf("SupersetSpec: %v", err)
	}
	generatedJSON, err := json.Marshal(specification["paths"])
	if err != nil {
		t.Fatalf("marshal generated OpenAPI paths: %v", err)
	}
	var generatedPaths interface{}
	if err := json.Unmarshal(generatedJSON, &generatedPaths); err != nil {
		t.Fatalf("normalize generated OpenAPI paths: %v", err)
	}
	if !reflect.DeepEqual(generatedPaths, embedded["paths"]) {
		t.Fatal("generated RouteDefinition paths differ from the embedded OpenAPI snapshot")
	}
}

func TestGeneratedPathsUseRouteVisibilityAuthAndMetadata(t *testing.T) {
	paths, err := generatedPathsFromRecords([]RouteRecord{
		{
			Method: http.MethodGet, Path: "/api/v1/operator/read", OperationID: "operatorRead",
			Summary: "Operator read", Auth: "operator", Listed: true,
			Response: map[string]interface{}{"200": map[string]interface{}{"description": "ok"}},
			Metadata: map[string]interface{}{"responses": map[string]interface{}{"200": map[string]interface{}{"description": "ok"}}},
		},
		{Method: http.MethodGet, Path: "/api/v1/unlisted", OperationID: "hidden", Auth: "operator", Listed: false, Metadata: map[string]interface{}{"responses": map[string]interface{}{"200": map[string]interface{}{"description": "ok"}}}},
		{Method: http.MethodGet, Path: "/api/v1/internal", OperationID: "internal", Auth: "service", Listed: false, Internal: true, Metadata: map[string]interface{}{"responses": map[string]interface{}{"200": map[string]interface{}{"description": "ok"}}}},
	})
	if err != nil {
		t.Fatalf("generatedPathsFromRecords: %v", err)
	}
	if len(paths) != 4 {
		t.Fatalf("generated paths = %#v, want two API records and their text representations", paths)
	}
	item, _ := paths["/api/v1/operator/read"].(map[string]interface{})
	operation, _ := item["get"].(map[string]interface{})
	if operation["operationId"] != "operatorRead" || operation["summary"] != "Operator read" {
		t.Fatalf("operation metadata = %#v, want route record fields", operation)
	}
	if security, ok := operation["security"].([]interface{}); !ok || len(security) != 1 {
		t.Fatalf("operation security = %#v, want Route.Auth bearer security", operation["security"])
	}
	textItem, _ := paths["/api/v1/operator/read.txt"].(map[string]interface{})
	textOperation, _ := textItem["get"].(map[string]interface{})
	if textOperation["security"] == nil {
		t.Fatalf("text representation security = %#v, want source route security", textOperation)
	}
	if hidden, _ := paths["/api/v1/unlisted"].(map[string]interface{}); hidden == nil || hidden["get"].(map[string]interface{})["x-listed"] != false {
		t.Fatalf("unlisted route = %#v, want it retained with x-listed false", hidden)
	}
	if hiddenText, _ := paths["/api/v1/unlisted.txt"].(map[string]interface{}); hiddenText == nil || hiddenText["get"].(map[string]interface{})["x-listed"] != false {
		t.Fatalf("unlisted text representation = %#v, want source visibility", hiddenText)
	}
}

func TestOpenAPIDescriptionsAreLocalizedForEveryLanguage(t *testing.T) {
	specification, err := SupersetSpec("test")
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range i18n.Languages() {
		localized := LocalizeSpec(specification, lang)
		assertLocalizedDescriptions(t, lang, specification, localized)
	}
}

func assertLocalizedDescriptions(t *testing.T, lang string, source, localized interface{}) {
	t.Helper()
	switch original := source.(type) {
	case map[string]interface{}:
		translated, ok := localized.(map[string]interface{})
		if !ok {
			t.Fatalf("localized OpenAPI object has type %T, want map", localized)
		}
		for key, value := range original {
			localizedValue := translated[key]
			if key == "summary" || key == "description" || key == "x-description" {
				message, sourceIsString := value.(string)
				result, resultIsString := localizedValue.(string)
				if sourceIsString && resultIsString && lang != "en" && (result == message || strings.HasPrefix(result, "swagger.message.")) {
					t.Errorf("%s OpenAPI %s was not translated: %q", lang, key, message)
				}
				continue
			}
			assertLocalizedDescriptions(t, lang, value, localizedValue)
		}
	case []interface{}:
		translated, ok := localized.([]interface{})
		if !ok || len(original) != len(translated) {
			t.Fatalf("localized OpenAPI array has type %T and length %d; want length %d", localized, len(translated), len(original))
		}
		for index, value := range original {
			assertLocalizedDescriptions(t, lang, value, translated[index])
		}
	}
}

func TestSpecIncludesVersionAndCoreRoutes(t *testing.T) {
	router := chi.NewRouter()
	for _, route := range []string{"/api/v1", "/api/v1/", "/api/v1/homepage", "/api/v1/countries", "/api/v1/countries/{code}", "/api/v1/countries/search", "/api/v1/coordinates", "/api/v1/nearby", "/api/v1/stats", "/api/v1/stats.txt", "/api/v1/count", "/api/v1/count.txt", "/api/v1/server/healthz", "/api/v1/server/about", "/api/v1/server/help", "/api/v1/server/help/mcp", "/api/v1/server/privacy", "/api/v1/server/terms", "/api/v1/server/security", "/api/v1/server/contact", "/api/v1/server/dpo", "/api/v1/server/preferences", "/api/v1/server/preferences/sync", "/api/v1/server/preferences/sync/import", "/api/v1/server/preferences/tokens/primary", "/api/v1/server/swagger", "/api/v1/server/graphql", "/api/v1/server/reports/{name}", "/api/v1/cli/binaries/{filename}", "/api/healthz", "/api/swagger", "/api/graphql"} {
		if route == "/api/v1/server/preferences/tokens/primary" {
			router.Post(route, http.NotFound)
			router.Delete(route, http.NotFound)
			continue
		}
		if route == "/api/v1/server/graphql" || route == "/api/v1/server/reports/{name}" || route == "/api/graphql" {
			if route == "/api/v1/server/graphql" || route == "/api/graphql" {
				router.Get(route, http.NotFound)
			}
			router.Post(route, http.NotFound)
			continue
		}
		router.Get(route, http.NotFound)
	}
	spec, err := Spec("1.2.3", router)
	if err != nil {
		t.Fatal(err)
	}
	if spec["openapi"] != "3.1.0" {
		t.Fatalf("OpenAPI version = %v", spec["openapi"])
	}
	info, ok := spec["info"].(map[string]interface{})
	if !ok || info["version"] != "1.2.3" {
		t.Fatalf("info = %#v", spec["info"])
	}
	paths, ok := spec["paths"].(map[string]interface{})
	if !ok {
		t.Fatalf("paths has type %T", spec["paths"])
	}
	for _, route := range []string{"/api/v1/countries", "/api/v1/countries/{code}", "/api/v1/countries/search", "/api/v1/coordinates", "/api/v1/nearby", "/api/v1/stats", "/api/v1/stats.txt", "/api/v1/count", "/api/v1/count.txt", "/api/v1/server/healthz", "/api/v1/server/about", "/api/v1/server/help", "/api/v1/server/privacy", "/api/v1/server/terms", "/api/v1/server/security", "/api/v1/server/contact", "/api/v1/server/dpo", "/api/v1/server/preferences", "/api/v1/server/preferences/sync", "/api/v1/server/preferences/sync/import", "/api/v1/server/swagger", "/api/v1/server/graphql", "/api/v1/server/reports/{name}", "/api/v1/cli/binaries/{filename}", "/api/healthz", "/api/swagger", "/api/graphql"} {
		if _, exists := paths[route]; !exists {
			t.Errorf("OpenAPI route %q is missing", route)
		}
	}
	graphqlPath := paths["/api/v1/server/graphql"].(map[string]interface{})
	if graphqlPath["get"] == nil || graphqlPath["post"] == nil {
		t.Fatalf("GraphQL operations = %#v, want GET and POST", graphqlPath)
	}
	graphqlAlias := paths["/api/graphql"].(map[string]interface{})
	if graphqlAlias["get"] == nil || graphqlAlias["post"] == nil {
		t.Fatalf("GraphQL alias operations = %#v, want GET and POST", graphqlAlias)
	}
	if _, exists := paths["/api/v1/cli/binaries/{filename}.txt"]; exists {
		t.Fatal("binary download route has an invalid plain-text OpenAPI variant")
	}
	if _, exists := paths["/api/v1/.txt"]; exists {
		t.Fatal("API root has an invalid plain-text OpenAPI variant")
	}
	if _, exists := paths["/api/v1/"]; exists {
		t.Fatal("redirect-only trailing-slash API root must not appear in OpenAPI")
	}
}

func TestTextRoutesUseTextOperationIDs(t *testing.T) {
	for _, test := range []struct{ path, want string }{
		{"/api/v1/stats.txt", "getStatsText"},
		{"/api/v1/count.txt", "getCountText"},
		{"/api/v1/server/healthz.txt", "getHealthzText"},
	} {
		if got := makeOperationID("get", test.path); got != test.want {
			t.Errorf("makeOperationID(%q, %q) = %q, want %q", "get", test.path, got, test.want)
		}
	}
}

func TestSpecUsesTypedPublicReadResponses(t *testing.T) {
	router := chi.NewRouter()
	for _, route := range []string{"/api/v1", "/api/v1/homepage", "/api/v1/countries", "/api/v1/countries/{code}", "/api/v1/countries/search", "/api/v1/coordinates", "/api/v1/nearby", "/api/v1/stats", "/api/v1/count", "/api/v1/server/healthz", "/api/v1/server/about", "/api/v1/server/privacy", "/api/v1/server/security/policy", "/api/v1/server/security/thanks", "/api/v1/server/dpo"} {
		router.Get(route, http.NotFound)
	}
	spec, err := Spec("1.0.0", router)
	if err != nil {
		t.Fatal(err)
	}
	components := spec["components"].(map[string]interface{})
	schemas := components["schemas"].(map[string]interface{})
	for _, name := range []string{"Country", "CountryDistance", "Pagination", "Stats", "Count", "Discovery", "Homepage", "PublicInfo", "Privacy", "Health", "Error"} {
		if _, exists := schemas[name]; !exists {
			t.Errorf("typed component %q is missing", name)
		}
	}
	distanceParts := schemas["CountryDistance"].(map[string]interface{})["allOf"].([]interface{})
	if len(distanceParts) != 2 || distanceParts[0].(map[string]interface{})["$ref"] != "#/components/schemas/Country" {
		t.Fatalf("CountryDistance schema does not compose the flat Country model: %#v", schemas["CountryDistance"])
	}
	paths := spec["paths"].(map[string]interface{})
	assertDataSchema := func(path, dataRef string) {
		t.Helper()
		operation := paths[path].(map[string]interface{})["get"].(map[string]interface{})
		response := operation["responses"].(map[string]interface{})["200"].(map[string]interface{})
		schema := response["content"].(map[string]interface{})["application/json"].(map[string]interface{})["schema"].(map[string]interface{})
		properties := schema["properties"].(map[string]interface{})
		data := properties["data"].(map[string]interface{})
		if got := data["$ref"]; got != "#/components/schemas/"+dataRef {
			t.Errorf("%s data schema ref = %v, want %s", path, got, dataRef)
		}
	}
	assertDataSchema("/api/v1/stats", "Stats")
	assertDataSchema("/api/v1/count", "Count")
	assertDataSchema("/api/v1/homepage", "Homepage")
	assertDataSchema("/api/v1/countries/{code}", "Country")
	healthOperation := paths["/api/v1/server/healthz"].(map[string]interface{})["get"].(map[string]interface{})
	healthResponse := healthOperation["responses"].(map[string]interface{})["200"].(map[string]interface{})
	healthSchema := healthResponse["content"].(map[string]interface{})["application/json"].(map[string]interface{})["schema"].(map[string]interface{})
	if got := healthSchema["$ref"]; got != "#/components/schemas/Health" {
		t.Errorf("health response schema ref = %v", got)
	}
	healthUnavailable := healthOperation["responses"].(map[string]interface{})["503"].(map[string]interface{})
	if got := healthUnavailable["content"].(map[string]interface{})["application/json"].(map[string]interface{})["schema"].(map[string]interface{})["$ref"]; got != "#/components/schemas/Health" {
		t.Errorf("unhealthy health response schema ref = %v", got)
	}
	countryList := paths["/api/v1/countries"].(map[string]interface{})["get"].(map[string]interface{})["responses"].(map[string]interface{})["200"].(map[string]interface{})
	listSchema := countryList["content"].(map[string]interface{})["application/json"].(map[string]interface{})["schema"].(map[string]interface{})
	data := listSchema["properties"].(map[string]interface{})["data"].(map[string]interface{})
	items := data["items"].(map[string]interface{})
	if items["$ref"] != "#/components/schemas/Country" {
		t.Errorf("country list item schema = %#v", items)
	}
	if listSchema["properties"].(map[string]interface{})["pagination"] == nil {
		t.Fatal("country list response is missing pagination")
	}
}

func TestSpecDocumentsPrimaryTokenRevocation(t *testing.T) {
	router := chi.NewRouter()
	router.Post("/api/v1/server/preferences/tokens/primary", http.NotFound)
	router.Delete("/api/v1/server/preferences/tokens/primary", http.NotFound)
	definitions, err := RouteDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	var records []RouteRecord
	for _, definition := range definitions {
		if definition.Method == http.MethodDelete && definition.Path == "/api/v1/server/preferences/tokens/primary" {
			records = append(records, definition)
		}
	}
	if len(records) != 1 {
		t.Fatalf("primary token revocation route definitions = %d, want 1", len(records))
	}
	spec, err := Spec("1.0.0", router, records)
	if err != nil {
		t.Fatal(err)
	}
	paths := spec["paths"].(map[string]interface{})
	path := paths["/api/v1/server/preferences/tokens/primary"].(map[string]interface{})
	operation := path["delete"].(map[string]interface{})
	body := operation["requestBody"].(map[string]interface{})
	if body["required"] != true {
		t.Fatal("primary-token revocation request body must be required")
	}
	content := body["content"].(map[string]interface{})
	schema := content["application/json"].(map[string]interface{})["schema"].(map[string]interface{})
	if got := schema["required"].([]string); len(got) != 1 || got[0] != "confirm" {
		t.Fatalf("required confirmation properties = %#v", schema["required"])
	}
	responses := operation["responses"].(map[string]interface{})
	for _, code := range []string{"200", "400", "401", "403"} {
		if _, exists := responses[code]; !exists {
			t.Errorf("primary-token revocation response %s is missing", code)
		}
	}
}

func TestSpecTokenManagementScopeAndRequestContract(t *testing.T) {
	router := chi.NewRouter()
	router.Post("/api/v1/server/preferences/tokens/primary", http.NotFound)
	router.Delete("/api/v1/server/preferences/tokens/primary", http.NotFound)
	router.Get("/api/v1/server/preferences/tokens", http.NotFound)
	router.Post("/api/v1/server/preferences/tokens", http.NotFound)
	spec, err := Spec("1.0.0", router)
	if err != nil {
		t.Fatal(err)
	}
	paths := spec["paths"].(map[string]interface{})
	primary := paths["/api/v1/server/preferences/tokens/primary"].(map[string]interface{})
	if _, exists := primary["post"].(map[string]interface{})["security"]; exists {
		t.Fatal("primary token issuance must not require a bearer token")
	}
	if _, exists := primary["delete"].(map[string]interface{})["security"]; !exists {
		t.Fatal("primary token revocation must require a bearer token")
	}
	linked := paths["/api/v1/server/preferences/tokens"].(map[string]interface{})
	create := linked["post"].(map[string]interface{})
	body := create["requestBody"].(map[string]interface{})["content"].(map[string]interface{})["application/json"].(map[string]interface{})["schema"].(map[string]interface{})
	properties := body["properties"].(map[string]interface{})
	scope := properties["scope"].(map[string]interface{})
	if got := scope["enum"].([]string); len(got) != 2 || got[0] != "read" || got[1] != "read-write" {
		t.Fatalf("linked token scope schema = %#v", scope)
	}
	if _, exists := linked["get"].(map[string]interface{})["security"]; !exists {
		t.Fatal("token listing must require a bearer token")
	}
}

func TestSpecPathsComeFromRegisteredRoutes(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/api/v1", http.NotFound)
	router.Get("/api/v1/countries", http.NotFound)
	router.Post("/api/v1/coordinates", http.NotFound)
	router.Get("/api/healthz", http.NotFound)
	router.Handle("/mcp", http.HandlerFunc(http.NotFound))
	router.Get("/api/v1/server/metrics/prometheus", http.NotFound)
	router.Get("/api/metrics/prometheus", http.NotFound)
	spec, err := Spec("1.2.3", router)
	if err != nil {
		t.Fatal(err)
	}
	paths, ok := spec["paths"].(map[string]interface{})
	if !ok {
		t.Fatalf("paths has type %T", spec["paths"])
	}
	for _, route := range []string{"/api/v1", "/api/v1/countries", "/api/v1/countries.txt", "/api/v1/coordinates", "/api/healthz", "/mcp"} {
		if _, exists := paths[route]; !exists {
			t.Errorf("registered route %q is missing from generated OpenAPI", route)
		}
	}
	mcp := paths["/mcp"].(map[string]interface{})
	if len(mcp) != 1 || mcp["post"] == nil {
		t.Fatalf("MCP alias methods = %#v, want POST only", mcp)
	}
	if _, exists := paths["/api/v1/server/preferences/tokens"]; exists {
		t.Fatal("unregistered annotated route leaked into generated OpenAPI")
	}
	countries := paths["/api/v1/countries"].(map[string]interface{})
	if _, exists := countries["get"]; !exists {
		t.Fatal("GET operation is missing")
	}
	if _, exists := countries["post"]; exists {
		t.Fatal("unregistered POST operation was generated")
	}
	for _, route := range []string{"/api/v1/server/metrics/prometheus", "/api/metrics/prometheus"} {
		if _, exists := paths[route]; exists {
			t.Errorf("internal metrics route %s must not appear in OpenAPI", route)
		}
	}
}
