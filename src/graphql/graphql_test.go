package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/countries"
	"github.com/apimgr/countries/src/swagger"
	"github.com/go-chi/chi/v5"
)

func testHandler(t *testing.T) *Handler {
	t.Helper()
	service, err := countries.NewService([]byte(`[
		{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL","cca3":"TST","capital":["Testville"],"latlng":[10,20],"timezones":["Etc/UTC"]},
		{"name":{"common":"Otherland","official":"Republic of Otherland"},"cca2":"OL","cca3":"OTH","capital":["Elsewhere"],"latlng":[30,40],"timezones":["Etc/GMT"]}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(service, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func TestSchemaSDLForRoutesUsesRegistryPublicReads(t *testing.T) {
	routes := []RouteMetadata{
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/countries", OperationID: "getCountries", Auth: "none", Listed: true},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/server/healthz", OperationID: "getHealthzAtapiv1serverhealthz", Auth: "none", Listed: true},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/count", OperationID: "getCount", Auth: "none", Listed: true},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/server/preferences", OperationID: "getPreferences", Auth: "owner", Listed: true},
		{Method: http.MethodGet, Kind: "internal", Path: "/api/v1/server/metrics", OperationID: "getMetrics", Auth: "service", Internal: true},
	}
	schema, err := SchemaSDLForRoutes("en", routes)
	if err != nil {
		t.Fatalf("SchemaSDLForRoutes: %v", err)
	}
	queryStart := strings.Index(schema, "type Query {")
	if queryStart < 0 {
		t.Fatal("route-derived schema has no Query type")
	}
	queryEnd := strings.Index(schema[queryStart:], "\n}")
	if queryEnd < 0 {
		t.Fatal("route-derived Query type is not closed")
	}
	query := schema[queryStart : queryStart+queryEnd]
	for _, expected := range []string{"countries(", "health: Health!", "count: Count!"} {
		if !strings.Contains(query, expected) {
			t.Errorf("route-derived schema is missing %q", expected)
		}
	}
	for _, excluded := range []string{"preferences:", "metrics:"} {
		if strings.Contains(query, excluded) {
			t.Errorf("route-derived schema unexpectedly includes %q", excluded)
		}
	}
}

func TestHandlerExecutesReadQueries(t *testing.T) {
	handler := testHandler(t)
	query := `{ countries { name { common official } cca2 capital timezones latlng } countriesCode(code: "TL") { name { common } } countriesSearch(q: "Test") { cca2 } coordinates(lat: 10, lon: 20) { distance name { common } cca2 } nearby(lat: 10, lon: 20, radius: 100) { distance cca2 } count { count } stats { totalCountries version dataSource } }`
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader(`{"query":`+quoteJSONString(query)+`}`))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "public, max-age=30" {
		t.Fatalf("public country query cache policy = %q", response.Header().Get("Cache-Control"))
	}
	for _, expected := range []string{"Testland", "Testville", "cca2", "totalCountries", "test-version"} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("response lacks %q: %s", expected, response.Body.String())
		}
	}
}

func TestCoordinatesUsesFlattenedCountryDistanceShape(t *testing.T) {
	handler := testHandler(t)
	query := `{ coordinates(lat: 10, lon: 20) { cca2 name { common } distance } nearby(lat: 10, lon: 20, radius: 100) { cca2 distance } }`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(query)+`}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var payload struct {
		Data struct {
			Coordinates struct {
				CCA2 string `json:"cca2"`
				Name struct {
					Common string `json:"common"`
				} `json:"name"`
				Distance float64 `json:"distance"`
			} `json:"coordinates"`
			Nearby []struct {
				CCA2     string  `json:"cca2"`
				Distance float64 `json:"distance"`
			} `json:"nearby"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if got := payload.Data.Coordinates; got.CCA2 != "TL" || got.Name.Common != "Testland" || got.Distance != 0 {
		t.Errorf("coordinates result = %#v, want flat country fields and zero distance", got)
	}
	if len(payload.Data.Nearby) != 1 || payload.Data.Nearby[0].CCA2 != "TL" {
		t.Errorf("nearby result = %#v, want flat country fields", payload.Data.Nearby)
	}
	if strings.Contains(response.Body.String(), `"country"`) {
		t.Errorf("distance response contains a nested country field: %s", response.Body.String())
	}
}

func TestGETWithoutQueryUsesDocumentedGraphQLError(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/graphql", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	wantBody := `{"errors":[{"message":"Missing required query parameter: query","extensions":{"code":"VALIDATION_FAILED","status":422}}]}` + "\n"
	if response.Code != http.StatusUnprocessableEntity || response.Header().Get("Content-Type") != "application/graphql-response+json" || response.Body.String() != wantBody {
		t.Fatalf("GET without query = status %d, content type %q, body %q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

func TestHandlerRejectsInvalidRequests(t *testing.T) {
	handler := testHandler(t)
	for _, tc := range []struct {
		name, method, contentType, body string
		status                          int
	}{
		{"method", http.MethodPut, "", "", http.StatusMethodNotAllowed},
		{"media type", http.MethodPost, "text/plain", `{}`, http.StatusUnsupportedMediaType},
		{"empty body", http.MethodPost, "application/json", "", http.StatusBadRequest},
		{"invalid JSON", http.MethodPost, "application/json", `{`, http.StatusBadRequest},
		{"trailing JSON", http.MethodPost, "application/json", `{"query":"{ countries { cca2 } }"} {}`, http.StatusBadRequest},
		{"empty query", http.MethodPost, "application/json", `{"query":"  "}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, "/api/graphql", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", tc.contentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.status {
				t.Fatalf("status = %d body=%s, want %d", response.Code, response.Body.String(), tc.status)
			}
		})
	}
}

func TestHandlerUsesCanonicalCodeForOversizedRequestBody(t *testing.T) {
	handler := testHandler(t)
	body := `{"query":"` + strings.Repeat("x", maxRequestBytes+1) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body=%s", response.Code, response.Body.String())
	}
	var envelope struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode oversized request error: %v", err)
	}
	if envelope.Error != "CONTENT_TOO_LARGE" {
		t.Fatalf("error code = %q, want CONTENT_TOO_LARGE", envelope.Error)
	}
}

func TestGraphQLExecutionErrorsUseGraphQLShape(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(`{ missingField }`)+`}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("execution error status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var result struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode GraphQL error response: %v", err)
	}
	if string(result.Data) != "null" || len(result.Errors) == 0 || result.Errors[0].Extensions["code"] == nil {
		t.Fatalf("GraphQL execution error shape = %#v", result)
	}
}

func TestGraphQLGetQuery(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/api/graphql?query=%7B%20countries%20%7B%20cca2%20%7D%20%7D", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"cca2": "TL"`) {
		t.Fatalf("GET query status=%d body=%s", response.Code, response.Body.String())
	}
	if !strings.HasSuffix(response.Body.String(), "\n") {
		t.Fatal("GraphQL JSON response must end with one newline")
	}

	usage := httptest.NewRecorder()
	handler.ServeHTTP(usage, httptest.NewRequest(http.MethodGet, "/api/graphql", nil))
	if usage.Code != http.StatusUnprocessableEntity || usage.Header().Get("Content-Type") != "application/graphql-response+json" || !strings.Contains(usage.Body.String(), `"code":"VALIDATION_FAILED"`) {
		t.Fatalf("GET missing-query response status=%d content-type=%q body=%q", usage.Code, usage.Header().Get("Content-Type"), usage.Body.String())
	}

	invalid := httptest.NewRequest(http.MethodGet, "/api/graphql?query=%7B%20countries%20%7B%20cca2%20%7D%20%7D&variables=%7B", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, invalid)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid GET variables status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestGraphQLHealthResolverUsesOnlyPublicRequestContext(t *testing.T) {
	handler := testHandler(t)
	var gotPath, gotAuthorization, gotCookie string
	handler.SetAPIReader(func(_ context.Context, request *http.Request, path string) (json.RawMessage, error) {
		gotPath = path
		gotAuthorization = request.Header.Get("Authorization")
		gotCookie = request.Header.Get("Cookie")
		return json.RawMessage(`{"project":{"name":"Countries","tagline":"","description":""},"status":"ok","version":"test","go_version":"go","build":{"commit":"","date":""},"uptime":"1s","mode":"server","timestamp":"2026-01-01T00:00:00Z","features":{"database":{"fallback":false},"tor":{"enabled":false,"running":false,"state":"disabled","status":"disabled","hostname":""},"i2p":{"enabled":false,"running":false,"status":"disabled","state":"disabled","hostname":"","provider":""},"geoip":false,"cache":{"fallback":false}},"checks":{"database":"ok"},"stats":{"requests_total":3},"db_type":"sqlite","db_locality":"local"}`), nil
	})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(`{ health { status checks { name status message } stats { name value } } }`)+`}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer preserved-token")
	request.Header.Set("Cookie", "owner_token=private")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"name": "database"`) || !strings.Contains(response.Body.String(), `"value": 3`) || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("health resolver response status=%d body=%s", response.Code, response.Body.String())
	}
	if gotPath != "/api/v1/server/healthz" || gotAuthorization != "" || gotCookie != "" {
		t.Fatalf("health resolver request = path %q, authorization %q, cookie %q", gotPath, gotAuthorization, gotCookie)
	}
}

func TestGraphQLSchemaHasTypedPublicFieldsAndNoGenericRead(t *testing.T) {
	for _, field := range []string{"countries(", "countriesCode(", "countriesSearch(", "coordinates(", "nearby(", "stats:", "count:", "health:", "get:", "autodiscover:", "homepage(", "about:", "help:", "helpMcp:", "terms:", "security:", "securityPolicy:", "securityThanks:", "dpo:"} {
		if !strings.Contains(schemaDefinition, field) {
			t.Errorf("GraphQL schema lacks typed field %q", field)
		}
	}
	if strings.Contains(schemaDefinition, "read(path:") || strings.Contains(schemaDefinition, "scalar JSON") {
		t.Fatal("GraphQL schema exposes a generic read field or JSON scalar")
	}
	for _, forbidden := range []string{"privacy:", "contact:", "preferences:", "swagger:", "mcp:", "metrics:", "debug:"} {
		if strings.Contains(schemaDefinition, "  "+forbidden) {
			t.Errorf("GraphQL schema exposes forbidden read %q", forbidden)
		}
	}
}

func TestGraphQLQueryFieldsMatchIDEAAPIInventory(t *testing.T) {
	contents, err := os.ReadFile("../../IDEA.md")
	if err != nil {
		t.Fatalf("read IDEA API route inventory: %v", err)
	}
	text := string(contents)
	start := strings.Index(text, "### API routes\n")
	if start < 0 {
		t.Fatal("IDEA.md must contain an API route inventory")
	}
	end := strings.Index(text[start+len("### API routes\n"):], "### Page routes\n")
	if end < 0 {
		t.Fatal("IDEA.md must contain a Page route inventory after its API route inventory")
	}
	section := text[start : start+len("### API routes\n")+end]
	lines := strings.Split(section, "\n")
	var headers []string
	fieldCounts := make(map[string]int)
	router := chi.NewRouter()
	type inventoryRead struct{ route, field string }
	var reads []inventoryRead
	for _, line := range lines {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if len(headers) == 0 {
			headers = cells
			continue
		}
		if len(cells) != len(headers) || strings.HasPrefix(cells[0], "---") {
			continue
		}
		column := func(name string) string {
			for i, header := range headers {
				if header == name && i < len(cells) {
					return cells[i]
				}
			}
			return ""
		}
		method, route, field := column("Method"), column("Path"), column("GraphQL field")
		if method == "" || route == "" || field == "" {
			t.Fatalf("malformed API inventory row: %q", line)
		}
		if method != "GET" && method != "POST" && method != "PUT" && method != "PATCH" && method != "DELETE" {
			t.Errorf("API inventory method %q must contain one explicit method", method)
		}
		if strings.Count(route, "`") != 2 || !strings.HasPrefix(route, "`") || !strings.HasSuffix(route, "`") {
			t.Errorf("API inventory path %q must contain one backticked path", route)
		}
		path := strings.Trim(route, "`")
		path = strings.Replace(path, "/api/{api_version}", api.APIBasePath(), 1)
		if method == "GET" {
			router.Get(path, http.NotFound)
		}
		exclusion := strings.Trim(field, "`")
		if strings.HasPrefix(exclusion, "-") {
			if method == "GET" && exclusion == "-" {
				t.Errorf("public read %s %s needs a GraphQL field or exclusion reason", method, route)
			}
			if strings.HasPrefix(exclusion, "- ") {
				reason := strings.TrimSpace(strings.TrimPrefix(exclusion, "- "))
				allowed := map[string]bool{"Personalized": true, "Stateful": true, "Cookie write": true, "Authenticated": true, "Transport": true, "Document": true, "Binary": true, "Internal": true, "Compatibility": true, "Redirect": true, "service auth": true}
				if !allowed[reason] {
					t.Errorf("API route %s has unsupported GraphQL exclusion reason %q", route, reason)
				}
			}
			continue
		}
		startField, endField := strings.Index(field, "`"), strings.LastIndex(field, "`")
		if startField < 0 || endField <= startField {
			t.Errorf("GraphQL field cell %q must name one backticked field", field)
			continue
		}
		fieldName := field[startField+1 : endField]
		reads = append(reads, inventoryRead{route: path, field: fieldName})
		fieldCounts[fieldName]++
	}
	spec, err := swagger.Spec("test-version", router)
	if err != nil {
		t.Fatalf("generate OpenAPI operation inventory: %v", err)
	}
	paths, ok := spec["paths"].(map[string]interface{})
	if !ok {
		t.Fatal("generated OpenAPI document has no paths object")
	}
	for _, read := range reads {
		path, ok := paths[read.route].(map[string]interface{})
		if !ok {
			t.Errorf("OpenAPI route %s is missing", read.route)
			continue
		}
		operation, ok := path["get"].(map[string]interface{})
		if !ok {
			t.Errorf("OpenAPI GET operation %s is missing", read.route)
			continue
		}
		operationID, ok := operation["operationId"].(string)
		if !ok || operationID == "" {
			t.Errorf("OpenAPI GET %s has no operationId", read.route)
			continue
		}
		derived := graphQLFieldForOperationID(operationID)
		if strings.Contains(read.route, "healthz") {
			derived = "health"
		}
		if read.field != derived {
			t.Errorf("API route %s derives GraphQL field %q from operationId %q, IDEA says %q", read.route, derived, operationID, read.field)
		}
		assertGraphQLArgumentsMatchOpenAPI(t, operation, read.field, strings.Split(schemaDefinition, "\n"))
		expected, hasExpectedType := openAPIGraphQLResultType(operation, spec)
		if strings.Contains(read.route, "healthz") {
			expected, hasExpectedType = "Health!", true
		}
		if hasExpectedType {
			actualType, found := queryFieldResultType(strings.Split(schemaDefinition, "\n"), read.field)
			if !found {
				t.Errorf("OpenAPI operation %s has no GraphQL Query field %q", operationID, read.field)
			} else if strings.TrimSuffix(actualType, "!") != strings.TrimSuffix(expected, "!") {
				t.Errorf("OpenAPI operation %s returns %s but GraphQL field %s returns %s", operationID, expected, read.field, actualType)
			}
		}
	}
	for name, count := range fieldCounts {
		if count > 1 && name != "health" {
			t.Errorf("GraphQL field %q appears on %d API routes", name, count)
		}
	}
	queryStart := strings.Index(schemaDefinition, "type Query {\n")
	if queryStart < 0 {
		t.Fatal("GraphQL Query type is missing")
	}
	queryEnd := strings.Index(schemaDefinition[queryStart:], "\n}\n")
	if queryEnd < 0 {
		t.Fatal("GraphQL Query type is malformed")
	}
	queryLines := strings.Split(schemaDefinition[queryStart+len("type Query {\n"):queryStart+queryEnd], "\n")
	actual := make(map[string]bool)
	for _, line := range queryLines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if index := strings.IndexAny(line, "(:"); index > 0 {
			actual[line[:index]] = true
		}
	}
	for name := range fieldCounts {
		if !actual[name] {
			t.Errorf("IDEA GraphQL field %q is missing from Query", name)
		}
	}
	for name := range actual {
		if fieldCounts[name] == 0 {
			t.Errorf("Query field %q has no eligible IDEA API route", name)
		}
	}
}

func assertGraphQLArgumentsMatchOpenAPI(t *testing.T, operation map[string]interface{}, field string, lines []string) {
	t.Helper()
	parameters, _ := operation["parameters"].([]interface{})
	expected := make(map[string]string)
	for _, raw := range parameters {
		parameter, _ := raw.(map[string]interface{})
		location, _ := parameter["in"].(string)
		if location != "path" && location != "query" {
			continue
		}
		name, _ := parameter["name"].(string)
		schema, _ := parameter["schema"].(map[string]interface{})
		argumentType, ok := openAPIArgumentType(schema)
		if !ok {
			t.Errorf("OpenAPI parameter %s on GraphQL field %s has no supported scalar type", name, field)
			continue
		}
		if parameter["required"] == true || location == "path" {
			argumentType += "!"
		}
		expected[name] = argumentType
	}
	actual, found := graphQLFieldArguments(lines, field)
	if !found {
		t.Errorf("GraphQL Query field %q is missing", field)
		return
	}
	if len(actual) != len(expected) {
		t.Errorf("GraphQL field %s argument count = %d, OpenAPI requires %d (%v vs %v)", field, len(actual), len(expected), actual, expected)
	}
	for name, want := range expected {
		if got, ok := actual[name]; !ok || got != want {
			t.Errorf("GraphQL field %s argument %s = %q, OpenAPI requires %q", field, name, got, want)
		}
	}
}

func openAPIArgumentType(schema map[string]interface{}) (string, bool) {
	switch schema["type"] {
	case "string":
		return "String", true
	case "boolean":
		return "Boolean", true
	case "number":
		return "Float", true
	case "integer":
		switch schema["format"] {
		case "int64":
			return "Int64", true
		case "uint64":
			return "UInt64", true
		default:
			return "Int", true
		}
	default:
		return "", false
	}
}

func graphQLFieldArguments(lines []string, field string) (map[string]string, bool) {
	inQuery := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "type Query {" {
			inQuery = true
			continue
		}
		if inQuery && trimmed == "}" {
			return nil, false
		}
		if inQuery && strings.HasPrefix(trimmed, field+":") {
			return map[string]string{}, true
		}
		if !inQuery || !strings.HasPrefix(trimmed, field+"(") {
			continue
		}
		open := strings.IndexByte(trimmed, '(')
		close := strings.Index(trimmed[open+1:], "): ")
		if close < 0 {
			return nil, false
		}
		close += open + 1
		arguments := make(map[string]string)
		for _, rawArgument := range strings.Split(trimmed[open+1:close], ",") {
			parts := strings.SplitN(strings.TrimSpace(rawArgument), ":", 2)
			if len(parts) != 2 {
				return nil, false
			}
			arguments[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
		return arguments, true
	}
	return nil, false
}

func queryFieldResultType(lines []string, field string) (string, bool) {
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, field) || len(line) == len(field) {
			continue
		}
		if line[len(field)] != '(' && line[len(field)] != ':' {
			continue
		}
		separator := strings.LastIndex(line, "): ")
		if separator >= 0 {
			return strings.TrimSpace(line[separator+3:]), true
		}
		separator = strings.Index(line, ": ")
		if separator >= 0 {
			return strings.TrimSpace(line[separator+2:]), true
		}
	}
	return "", false
}

func openAPIGraphQLResultType(operation map[string]interface{}, specification map[string]interface{}) (string, bool) {
	responses, _ := operation["responses"].(map[string]interface{})
	response, _ := responses["200"].(map[string]interface{})
	content, _ := response["content"].(map[string]interface{})
	media := "application/json"
	if strings.HasSuffix(fmt.Sprint(operation["operationId"]), "Text") {
		media = "text/plain"
	}
	mediaObject, _ := content[media].(map[string]interface{})
	schema, _ := mediaObject["schema"].(map[string]interface{})
	if schema == nil {
		return "", false
	}
	if properties, ok := schema["properties"].(map[string]interface{}); ok {
		if data, exists := properties["data"].(map[string]interface{}); exists {
			schema = data
		}
	}
	components, _ := specification["components"].(map[string]interface{})
	schemas, _ := components["schemas"].(map[string]interface{})
	if ref, ok := schema["$ref"].(string); ok {
		return ref[strings.LastIndex(ref, "/")+1:], true
	}
	if schemaType, ok := schema["type"].(string); ok {
		switch schemaType {
		case "array":
			item, _ := schema["items"].(map[string]interface{})
			if ref, ok := item["$ref"].(string); ok {
				return "[" + ref[strings.LastIndex(ref, "/")+1:] + "!]!", true
			}
		case "string":
			return "String!", true
		case "integer":
			if schema["format"] == "int64" {
				return "Int64!", true
			}
			return "Int!", true
		case "number":
			return "Float!", true
		case "boolean":
			return "Boolean!", true
		case "object":
			switch operation["operationId"] {
			case "getSecurityPolicy":
				return "SecurityPolicy!", true
			case "getSecurityThanks":
				return "SecurityThanks!", true
			case "getDpo":
				return "DPOInfo!", true
			}
			if additional, exists := schema["additionalProperties"]; exists {
				_ = additional
				return "", false
			}
		}
	}
	_ = schemas
	return "", false
}

func graphQLFieldForOperationID(operationID string) string {
	for _, prefix := range []string{"get", "list", "read", "fetch"} {
		if strings.HasPrefix(operationID, prefix) && len(operationID) > len(prefix) {
			field := operationID[len(prefix):]
			return strings.ToLower(field[:1]) + field[1:]
		}
	}
	return operationID
}

func TestGraphQLCachePolicyClassification(t *testing.T) {
	for _, tc := range []struct {
		query  string
		public bool
	}{
		{query: `{ countriesSearch(q:"target") { cca2 } }`, public: true},
		{query: `{ health { status } }`, public: false},
		{query: `query { alias: about { title } }`, public: false},
		{query: "# health is only a comment\n{ countries { cca2 } }", public: true},
	} {
		if got := graphqlQueryIsPublic(tc.query); got != tc.public {
			t.Errorf("graphqlQueryIsPublic(%q) = %v, want %v", tc.query, got, tc.public)
		}
	}
}

func TestGraphQLDiscoveryHomepageAndInfoResolvers(t *testing.T) {
	handler := testHandler(t)
	handler.SetAPIReader(func(_ context.Context, _ *http.Request, path string) (json.RawMessage, error) {
		switch path {
		case "/api/v1", "/api/autodiscover":
			return json.RawMessage(`{"name":"countries","version":"v1","api":{"current_version":"v1"},"urls":["https://example.test"],"cli_versions":{"linux":{"version":"1.0","sha256":"abc"}}}`), nil
		case "/api/v1/homepage?lang=en":
			return json.RawMessage(`{"title":"Home","description":"Welcome","actions":[{"id":"search","label":"Search","url":"/search","primary":true}],"sections":[{"id":"quick","title":"Quick","description":"Start","commands":[{"id":"list","lang":"bash","command":"countries list"}]}]}`), nil
		case "/api/v1/server/about":
			return json.RawMessage(`{"title":"About","description":"Service","sections":[{"ID":"intro","Title":"Intro","Text":"Public"} ]}`), nil
		case "/api/v1/server/security/policy":
			return json.RawMessage(`{"policy":"Report privately"}`), nil
		default:
			return nil, errors.New("unexpected API path")
		}
	})
	query := `{ get { name api { currentVersion } cliVersions { key value { version sha256 } } cliMinVersion } autodiscover { name } homepage(lang: "en") { title actions { id } sections { commands { command } } } about { title sections { id text } } securityPolicy { policy } stats { totalCountries version dataSource } count { count } }`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(query)+`}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"currentVersion": "v1"`) || !strings.Contains(response.Body.String(), `"key": "linux"`) || !strings.Contains(response.Body.String(), `"command": "countries list"`) || !strings.Contains(response.Body.String(), `"policy": "Report privately"`) || !strings.Contains(response.Body.String(), `"count": 2`) || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("typed public read response status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestGraphQLResolverErrorsPreserveRESTCodeAndStatus(t *testing.T) {
	handler := testHandler(t)
	handler.SetAPIReader(func(context.Context, *http.Request, string) (json.RawMessage, error) {
		return nil, &APIError{Code: "NOT_FOUND", Status: http.StatusNotFound, Message: "Public page not found"}
	})
	query := `{ about { title } }`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(query)+`}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var result struct {
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode REST-backed GraphQL error: %v", err)
	}
	if response.Code != http.StatusOK || len(result.Errors) != 1 || result.Errors[0].Message != "Public page not found" || result.Errors[0].Extensions["code"] != "NOT_FOUND" || result.Errors[0].Extensions["status"] != float64(http.StatusNotFound) {
		t.Fatalf("REST-backed GraphQL error status=%d result=%#v", response.Code, result)
	}
}

func TestGraphQLCountryResolverValidationMatchesREST(t *testing.T) {
	handler := testHandler(t)
	for _, tc := range []struct {
		query, code string
		status      int
	}{
		{query: `{ countriesSearch { cca2 } }`, code: "BAD_REQUEST", status: http.StatusBadRequest},
		{query: `{ countries(page: 1000001) { cca2 } }`, code: "BAD_REQUEST", status: http.StatusBadRequest},
		{query: `{ countriesCode(code:"ZZ") { cca2 } }`, code: "NOT_FOUND", status: http.StatusNotFound},
		{query: `{ coordinates(lat:100, lon:0) { distance } }`, code: "BAD_REQUEST", status: http.StatusBadRequest},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(tc.query)+`}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var result struct {
			Errors []struct {
				Extensions map[string]any `json:"extensions"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatalf("decode GraphQL validation error: %v", err)
		}
		if response.Code != http.StatusOK || len(result.Errors) == 0 || result.Errors[0].Extensions["code"] != tc.code || result.Errors[0].Extensions["status"] != float64(tc.status) {
			t.Errorf("query %s: status=%d errors=%#v, want %s/%d", tc.query, response.Code, result.Errors, tc.code, tc.status)
		}
	}
}

func TestGraphQLSecurityResolverReturnsTypedPublicMetadata(t *testing.T) {
	handler := testHandler(t)
	handler.SetAPIReader(func(_ context.Context, _ *http.Request, path string) (json.RawMessage, error) {
		if path != "/api/v1/server/security" {
			return nil, errors.New("unexpected path")
		}
		return json.RawMessage(`{"contacts":[{"type":"github","value":"https://github.com/apimgr/countries/security/advisories/new"}],"expires":"2027-01-01T00:00:00Z","pgp":{"available":false,"url":null,"fingerprint":null},"policy_url":"https://example.test/server/security/policy","thanks_url":"https://example.test/server/security/thanks"}`), nil
	})
	query := `{ security { contacts { type value } expires pgp { available url fingerprint } policyUrl thanksUrl } }`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/graphql", strings.NewReader(`{"query":`+quoteJSONString(query)+`}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"type": "github"`) || !strings.Contains(response.Body.String(), `"available": false`) || strings.Contains(response.Body.String(), "PRIVATE KEY") || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("security query status=%d body=%s cache=%q", response.Code, response.Body.String(), response.Header().Get("Cache-Control"))
	}
}

func TestGraphQLRequestLimit(t *testing.T) {
	handler := testHandler(t)
	body := bytes.NewReader([]byte(`{"query":"` + strings.Repeat("x", maxRequestBytes+1) + `"}`))
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), `"error": "CONTENT_TOO_LARGE"`) {
		t.Fatalf("oversized request status = %d, body=%s; want 413 CONTENT_TOO_LARGE", response.Code, response.Body.String())
	}
}

func TestGraphQLIntrospectionUsesLocalizedSchemaDescriptions(t *testing.T) {
	handler := testHandler(t)
	for _, lang := range i18n.Languages() {
		request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader(`{"query":"{ __type(name: \"Query\") { description fields { name description } } }"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTPForLanguage(response, request, lang)
		if response.Code != http.StatusOK {
			t.Fatalf("%s introspection status = %d, body = %s", lang, response.Code, response.Body.String())
		}
		wantType := i18n.TranslateFormat(lang, "graphql.type_description", map[string]string{"type": "Query"})
		wantField := i18n.TranslateFormat(lang, "graphql.field_description", map[string]string{"field": "countries", "type": "Query"})
		if !strings.Contains(response.Body.String(), wantType) || !strings.Contains(response.Body.String(), wantField) {
			t.Fatalf("%s introspection omitted localized type or field descriptions: %s", lang, response.Body.String())
		}
	}
}

func TestGeneratedSchemaMatchesAnnotations(t *testing.T) {
	if schemaDefinition != SchemaSDL() {
		t.Fatal("generated GraphQL schema is stale; run go generate ./src/graphql")
	}
	contents, err := os.ReadFile("schema.graphql")
	if err != nil {
		t.Fatalf("read committed GraphQL schema snapshot: %v", err)
	}
	if string(contents) != SchemaSDL() {
		t.Fatal("committed GraphQL schema snapshot is stale; regenerate it from annotations")
	}
}

func quoteJSONString(value string) string {
	var output bytes.Buffer
	if err := json.NewEncoder(&output).Encode(value); err != nil {
		panic(err)
	}
	return strings.TrimSpace(output.String())
}
