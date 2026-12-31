package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestRouteRegistryRejectsContradictoryRecords(t *testing.T) {
	registry := newRouteRegistry()
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if err := registry.Add(Route{Method: http.MethodGet, Kind: "internal", Path: "/api/v1/countries", Handler: handler}); err == nil {
		t.Fatal("Add accepted an API path classified as internal")
	}
	if err := registry.Add(Route{Method: http.MethodGet, Kind: "api", Path: "/api/v1/countries", Handler: handler}); err != nil {
		t.Fatalf("Add valid API route: %v", err)
	}
	if err := registry.Add(Route{Method: http.MethodGet, Kind: "page", Path: "/api/v1/countries", Handler: handler}); err == nil {
		t.Fatal("Add accepted a conflicting duplicate route")
	}
	if err := registry.Add(Route{Method: http.MethodGet, Kind: "api", Path: "/api/v1/countries", Handler: handler}); err == nil {
		t.Fatal("Add accepted a duplicate route with matching metadata")
	}
	if err := registry.Add(Route{Method: http.MethodGet, Kind: "page", Path: "/api/v1/other", Handler: handler}); err == nil {
		t.Fatal("Add accepted a kind that contradicts the route path")
	}
}

func TestRouteRegistryMatchesMountedRouter(t *testing.T) {
	server := newTestServer(t)
	if err := server.routeRegistry.Validate(); err != nil {
		t.Fatalf("validate route registry: %v", err)
	}
	if server.graphqlHandler == nil {
		t.Fatal("GraphQL handler was not initialized from route metadata")
	}
	registered := make(map[string]struct{})
	for _, route := range server.routeRegistry.Routes() {
		registered[route.Method+" "+route.Path] = struct{}{}
	}
	if _, ok := registered[http.MethodGet+" /api/v1"]; ok {
		if !server.router.Match(chi.NewRouteContext(), http.MethodGet, "/api/v1") {
			t.Fatal("registered API root does not match the mounted router")
		}
		delete(registered, http.MethodGet+" /api/v1")
	}
	if _, ok := registered["* /server/tor/*"]; ok {
		if !server.router.Match(chi.NewRouteContext(), http.MethodGet, "/server/tor/status") {
			t.Fatal("registered Tor control wildcard does not match the mounted router")
		}
		delete(registered, "* /server/tor/*")
	}
	mounted := make(map[string]struct{})
	if err := chi.Walk(server.router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		mounted[method+" "+path] = struct{}{}
		return nil
	}); err != nil {
		t.Fatalf("walk mounted router: %v", err)
	}
	assertRouteSetsMatch(t, "route registry", normalizeMountedRouteSet(registered), "mounted router", normalizeMountedRouteSet(mounted))
}

func normalizeMountedRouteSet(routes map[string]struct{}) map[string]struct{} {
	result := make(map[string]struct{}, len(routes))
	for route := range routes {
		if strings.HasPrefix(route, http.MethodHead+" ") {
			route = http.MethodGet + strings.TrimPrefix(route, http.MethodHead)
		}
		result[route] = struct{}{}
	}
	return normalizeRouteSet(result)
}

func TestRouteRegistryLookupUsesPathParametersAndHEAD(t *testing.T) {
	server := newTestServer(t)
	for _, test := range []struct {
		method string
		path   string
		want   bool
	}{
		{method: http.MethodGet, path: "/api/v1/countries/US", want: true},
		{method: http.MethodHead, path: "/api/v1/countries/US", want: true},
		{method: http.MethodPost, path: "/api/v1/countries/US", want: false},
	} {
		_, got := server.routeRegistry.Lookup(test.method, test.path)
		if got != test.want {
			t.Errorf("Lookup(%q, %q) = %t, want %t", test.method, test.path, got, test.want)
		}
	}
}

func TestRouteRegistryWildcardLookup(t *testing.T) {
	registry := newRouteRegistry()
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if err := registry.Add(Route{Method: http.MethodGet, Path: "/static/*", Kind: "page", Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if _, ok := registry.Lookup(http.MethodGet, "/static/css/common.css"); !ok {
		t.Fatal("Lookup did not match a wildcard route")
	}
}

func TestRouteRegistryDefaultRouteMetadata(t *testing.T) {
	registry := newRouteRegistry()
	if err := registry.Add(Route{Method: http.MethodGet, Path: "/api/v1/count", Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}); err != nil {
		t.Fatal(err)
	}
	routes := registry.Routes()
	if len(routes) != 1 {
		t.Fatalf("registry has %d routes, want 1", len(routes))
	}
	route := routes[0]
	if route.Kind != "api" || route.OperationID == "" || route.Summary == "" || route.Auth != "none" || route.Primary != "" {
		t.Fatalf("default route metadata is incomplete: %#v", route)
	}
}

func TestRouteRegistryUsesDeclaredPrimaryField(t *testing.T) {
	server := newTestServer(t)
	route, ok := server.routeRegistry.Lookup(http.MethodGet, "/api/v1/count")
	if !ok {
		t.Fatal("count route is missing from registry")
	}
	if route.Primary != "count" {
		t.Fatalf("count route primary field = %q, want count", route.Primary)
	}
}

func TestRouteRegistryClassifiesAliasesAndInternalRoutes(t *testing.T) {
	for _, test := range []struct {
		path       string
		wantKind   string
		wantListed bool
		wantClass  string
	}{
		{path: "/healthz", wantKind: "page", wantListed: false},
		{path: "/api/healthz", wantKind: "api", wantListed: true},
		{path: "/metrics", wantKind: "page", wantListed: false},
		{path: "/api/metrics", wantKind: "internal", wantListed: false},
		{path: "/api/v1/server/metrics/prometheus", wantKind: "internal", wantListed: false},
		{path: "/debug/pprof", wantKind: "internal", wantListed: false, wantClass: ""},
		{path: "/api/v1/cli/binaries/{filename}", wantKind: "api", wantListed: true, wantClass: "download"},
		{path: "/api/v1/server/mcp", wantKind: "api", wantListed: true, wantClass: "stream"},
		{path: "/server/auth/oidc/{provider}/backchannel-logout", wantKind: "api", wantListed: true},
	} {
		kind := routeKind(test.path)
		if kind != test.wantKind {
			t.Errorf("routeKind(%q) = %q, want %q", test.path, kind, test.wantKind)
		}
		registry := newRouteRegistry()
		if err := registry.Add(Route{Method: http.MethodGet, Path: test.path, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}); err != nil {
			t.Fatalf("Add %s: %v", test.path, err)
		}
		route := registry.Routes()[0]
		if route.Kind != test.wantKind || route.Listed != test.wantListed || route.Class != test.wantClass {
			t.Errorf("route metadata for %q = kind %q listed %t class %q", test.path, route.Kind, route.Listed, route.Class)
		}
		if route.Internal != (route.Kind == "internal") {
			t.Errorf("route metadata for %q has mismatched internal flag", test.path)
		}
	}
}

func TestMCPToolsUseRouteRecordsWithoutListedOrClassGates(t *testing.T) {
	server := newTestServer(t)
	server.routeRegistry = newRouteRegistry()
	metadata := map[string]interface{}{
		"responses":  map[string]interface{}{"200": map[string]interface{}{"description": "ok", "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object"}}}}},
		"parameters": []interface{}{},
	}
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, route := range []Route{
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/operator/read", OperationID: "operatorRead", Summary: "Operator read", Auth: "operator", Listed: false, Class: "short", Metadata: metadata, Handler: handler},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/owner/read", OperationID: "ownerRead", Auth: "owner", Metadata: metadata, Handler: handler},
		{Method: http.MethodPost, Kind: "api", Path: "/api/v1/owner/write", OperationID: "ownerWrite", Auth: "token", Metadata: metadata, Handler: handler},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/internal/read", OperationID: "internalRead", Auth: "operator", Internal: true, Metadata: metadata, Handler: handler},
		{Method: http.MethodGet, Kind: "api", Path: "/api/v1/service/read", OperationID: "serviceRead", Auth: "service", Metadata: metadata, Handler: handler},
	} {
		if err := server.routeRegistry.Add(route); err != nil {
			t.Fatalf("Add %s: %v", route.Path, err)
		}
	}
	tools := server.mcpTools()
	operatorTools := filterMCPTools(tools, true, "global")
	if len(operatorTools) != 3 || operatorTools[0].Name != "operatorRead" || operatorTools[0].Path != "/api/v1/operator/read" {
		t.Fatalf("operator MCP tools = %#v, want owner and operator routes regardless of Listed/Class", operatorTools)
	}
	clientTools := filterMCPTools(tools, false, "read-write")
	if len(clientTools) != 2 || clientTools[0].Name != "ownerRead" || clientTools[1].Name != "ownerWrite" {
		t.Fatalf("client MCP tools = %#v, want owner routes and no operator route", clientTools)
	}
	readOnlyTools := filterMCPTools(tools, false, "read")
	if len(readOnlyTools) != 1 || readOnlyTools[0].Name != "ownerRead" {
		t.Fatalf("read-scope MCP tools = %#v, want only read routes", readOnlyTools)
	}
}
