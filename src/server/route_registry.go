package server

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/apimgr/countries/src/swagger"
	"github.com/go-chi/chi/v5"
)

var routeParameterRE = regexp.MustCompile(`\{([^{}]+)\}`)

// Route is the shared record for a mounted HTTP endpoint and its API metadata.
type Route struct {
	Method      string
	Kind        string
	Path        string
	PathParams  any
	OperationID string
	Summary     string
	Auth        string
	Listed      bool
	Internal    bool
	DebugOnly   bool
	Request     any
	Response    any
	Primary     string
	Message     string
	Binary      string
	Class       string
	Handler     http.HandlerFunc
	Metadata    map[string]interface{}
}

// RouteRegistry owns route records and rejects duplicate or contradictory entries.
type RouteRegistry struct {
	mu     sync.RWMutex
	routes map[string]Route
}

func newRouteRegistry() *RouteRegistry {
	return &RouteRegistry{routes: make(map[string]Route)}
}

// Add records a route before its router mount is performed.
func (registry *RouteRegistry) Add(route Route) error {
	route.Method = strings.ToUpper(strings.TrimSpace(route.Method))
	route.Path = normalizeRegisteredRoutePath(route.Path)
	if route.Method == "" || route.Path == "" || route.Handler == nil {
		return fmt.Errorf("route requires method, path, and handler")
	}
	expectedKind := routeKind(route.Path)
	if route.Kind == "" {
		route.Kind = expectedKind
	} else if route.Kind != expectedKind {
		return fmt.Errorf("route %s %s has kind %q, want %q", route.Method, route.Path, route.Kind, expectedKind)
	}
	if route.Kind == "internal" {
		route.Internal = true
	} else if route.Internal && route.Kind != "api" {
		return fmt.Errorf("route %s %s has contradictory kind/internal values", route.Method, route.Path)
	}
	if route.PathParams == nil {
		params := make(map[string]string)
		for _, match := range routeParameterRE.FindAllStringSubmatch(route.Path, -1) {
			params[match[1]] = "string"
		}
		if len(params) > 0 {
			route.PathParams = params
		}
	}
	if route.OperationID == "" {
		route.OperationID = routeOperationID(route.Method, route.Path)
	}
	if route.Summary == "" {
		route.Summary = routeSummary(route.Method, route.Path)
	}
	if route.Class == "" {
		switch {
		case strings.Contains(route.Path, "/cli/binaries/"):
			route.Class = "download"
		case route.Path == "/mcp" || strings.HasSuffix(route.Path, "/server/mcp"):
			route.Class = "stream"
		}
	}
	if route.Message == "" {
		route.Message = apiDefaultMessage(route.Method)
	}
	if route.Binary == "" && strings.Contains(route.Path, "/cli/binaries/") {
		route.Binary = "application/octet-stream"
	}
	if strings.HasPrefix(route.Path, "/debug/") {
		route.DebugOnly = true
	}
	if route.Auth == "" {
		route.Auth = routeAuthentication(route.Path)
	}
	if route.Kind == "api" && !route.Listed && route.Metadata == nil && route.Auth != "operator" && route.Auth != "service" {
		route.Listed = true
	}
	key := route.Method + " " + route.Path
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, ok := registry.routes[key]; ok {
		return fmt.Errorf("route %s is already registered", key)
	}
	registry.routes[key] = route
	return nil
}

// Routes returns a stable snapshot of the records currently in the registry.
func (registry *RouteRegistry) Routes() []Route {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	routes := make([]Route, 0, len(registry.routes))
	for _, route := range registry.routes {
		routes = append(routes, route)
	}
	sort.Slice(routes, func(left, right int) bool {
		if routes[left].Path == routes[right].Path {
			return routes[left].Method < routes[right].Method
		}
		return routes[left].Path < routes[right].Path
	})
	return routes
}

func (registry *RouteRegistry) Lookup(method, path string) (Route, bool) {
	method = strings.ToUpper(method)
	for _, route := range registry.Routes() {
		if route.Method != method && !(method == http.MethodHead && route.Method == http.MethodGet) {
			continue
		}
		if registeredRouteMatches(route.Path, path) {
			return route, true
		}
	}
	return Route{}, false
}

func routeFor(registry *RouteRegistry, method, path string) Route {
	if registry == nil {
		return Route{}
	}
	route, _ := registry.Lookup(method, path)
	return route
}

func (registry *RouteRegistry) ApplyRouteDefinitions(definitions []swagger.RouteRecord) {
	byKey := make(map[string]swagger.RouteRecord, len(definitions))
	for _, definition := range definitions {
		byKey[definition.Method+" "+definition.Path] = definition
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for key, route := range registry.routes {
		definition, ok := byKey[key]
		if !ok || route.Kind != "api" {
			continue
		}
		if definition.OperationID != "" {
			route.OperationID = definition.OperationID
		}
		if definition.Summary != "" {
			route.Summary = definition.Summary
		}
		route.Primary = definition.Primary
		route.Auth = definition.Auth
		route.Listed = definition.Listed
		if definition.PathParams != nil {
			route.PathParams = definition.PathParams
		}
		if definition.Request != nil {
			route.Request = definition.Request
		}
		if definition.Response != nil {
			route.Response = definition.Response
		}
		if definition.Binary != "" {
			route.Binary = definition.Binary
		}
		route.Metadata = definition.Metadata
		registry.routes[key] = route
	}
}

func (registry *RouteRegistry) Validate() error {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	operationIDs := make(map[string]string)
	for key, route := range registry.routes {
		if route.Internal != (route.Kind == "internal") {
			return fmt.Errorf("route %s has contradictory kind/internal metadata", key)
		}
		if route.Kind != "api" {
			continue
		}
		if route.OperationID == "" || route.Summary == "" || route.Response == nil {
			return fmt.Errorf("API route %s is missing operationId, summary, or response metadata", key)
		}
		if previous, exists := operationIDs[route.OperationID]; exists {
			return fmt.Errorf("API operationId %q is shared by %s and %s", route.OperationID, previous, key)
		}
		operationIDs[route.OperationID] = key
		if !route.Listed && route.Auth != "operator" && route.Auth != "service" && route.Auth != "signed" {
			return fmt.Errorf("API route %s is unlisted without operator or service auth", key)
		}
		placeholders := routeParameterRE.FindAllStringSubmatch(route.Path, -1)
		if len(placeholders) > 0 {
			params, ok := route.PathParams.(map[string]interface{})
			if !ok || len(params) != len(placeholders) {
				return fmt.Errorf("API route %s has incomplete PathParams metadata", key)
			}
			for _, placeholder := range placeholders {
				if _, ok := params[placeholder[1]]; !ok {
					return fmt.Errorf("API route %s is missing PathParams field %q", key, placeholder[1])
				}
			}
		}
	}
	return nil
}

func registeredRouteMatches(pattern, path string) bool {
	if pattern == path {
		return true
	}
	patternParts := strings.Split(strings.Trim(pattern, "/"), "/")
	pathParts := strings.Split(strings.Trim(path, "/"), "/")
	for index, part := range patternParts {
		if part == "*" {
			return index < len(pathParts)
		}
		if index >= len(pathParts) {
			return false
		}
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			continue
		}
		if part != pathParts[index] {
			return false
		}
	}
	return len(patternParts) == len(pathParts)
}

func routeKind(path string) string {
	if path == "/server/auth/oidc/{provider}/backchannel-logout" {
		return "api"
	}
	if path == "/mcp" || strings.HasPrefix(path, "/api/") {
		if strings.Contains(path, "/metrics") || strings.HasPrefix(path, "/api/metrics") {
			return "internal"
		}
		return "api"
	}
	if strings.HasPrefix(path, "/debug/") || strings.HasPrefix(path, "/server/cli/") {
		return "internal"
	}
	return "page"
}

func routeOperationID(method, path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '-' || r == '_' || r == '{' || r == '}' })
	if len(parts) > 0 && strings.HasPrefix(parts[0], "api") {
		parts = parts[1:]
	}
	if len(parts) > 0 && strings.HasPrefix(parts[0], "v") && len(parts[0]) > 1 {
		parts = parts[1:]
	}
	verb := "get"
	switch strings.ToUpper(method) {
	case http.MethodPost:
		verb = "create"
	case http.MethodPut, http.MethodPatch:
		verb = "update"
	case http.MethodDelete:
		verb = "delete"
	}
	var builder strings.Builder
	builder.WriteString(verb)
	for _, part := range parts {
		if part == "" || part == "server" || part == "api" {
			continue
		}
		builder.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return builder.String()
}

func routeSummary(method, path string) string {
	return strings.TrimSpace(strings.ToUpper(method) + " " + path)
}

func routeAuthentication(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, "/backchannel-logout"):
		return "signed"
	case strings.Contains(lower, "/metrics"):
		return "service"
	case strings.HasPrefix(lower, "/debug/"):
		return "operator"
	case strings.Contains(lower, "/preferences/token"), strings.Contains(lower, "/preferences/tokens"), strings.Contains(lower, "/preferences/sync"):
		return "owner"
	case strings.Contains(lower, "/server/cli/"):
		return "operator"
	default:
		return "none"
	}
}

func normalizeRegisteredRoutePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return path
}

type registryRouter struct {
	chi.Router
	registry *RouteRegistry
	prefix   string
}

func (router registryRouter) joined(path string) string {
	if path == "/" || path == "" {
		if router.prefix == "" {
			return "/"
		}
		return router.prefix
	}
	if router.prefix == "" {
		return normalizeRegisteredRoutePath(path)
	}
	return strings.TrimRight(router.prefix, "/") + "/" + strings.TrimLeft(path, "/")
}

func (router registryRouter) add(method, path string, handler http.HandlerFunc, mount func()) {
	fullPath := router.joined(path)
	kind := routeKind(fullPath)
	route := Route{Method: method, Kind: kind, Path: fullPath, Listed: kind == "api", Internal: kind == "internal", Handler: handler}
	if err := router.registry.Add(route); err != nil {
		panic(err)
	}
	mount()
}

func (router registryRouter) Use(middlewares ...func(http.Handler) http.Handler) {
	router.Router.Use(middlewares...)
}

func (router registryRouter) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return registryRouter{Router: router.Router.With(middlewares...), registry: router.registry, prefix: router.prefix}
}

func (router registryRouter) Group(fn func(chi.Router)) chi.Router {
	return router.Router.Group(func(child chi.Router) {
		fn(registryRouter{Router: child, registry: router.registry, prefix: router.prefix})
	})
}

func (router registryRouter) Route(pattern string, fn func(chi.Router)) chi.Router {
	return router.Router.Route(pattern, func(child chi.Router) {
		fn(registryRouter{Router: child, registry: router.registry, prefix: router.joined(pattern)})
	})
}

func (router registryRouter) Mount(pattern string, handler http.Handler) {
	if child, ok := handler.(chi.Routes); ok {
		_ = chi.Walk(child, func(method, path string, mounted http.Handler, _ ...func(http.Handler) http.Handler) error {
			if method == http.MethodHead {
				return nil
			}
			handlerFunc := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mounted.ServeHTTP(w, r) })
			fullPath := router.joined(strings.TrimRight(pattern, "/") + strings.TrimPrefix(path, "/"))
			kind := routeKind(fullPath)
			route := Route{Method: method, Kind: kind, Path: fullPath, Listed: kind == "api", Internal: kind == "internal", Handler: handlerFunc}
			if err := router.registry.Add(route); err != nil {
				return err
			}
			return nil
		})
	}
	router.Router.Mount(pattern, handler)
}

func (router registryRouter) Handle(pattern string, handler http.Handler) {
	handlerFunc := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) })
	router.add("*", pattern, handlerFunc, func() { router.Router.Handle(pattern, handler) })
}

func (router registryRouter) HandleFunc(pattern string, handler http.HandlerFunc) {
	router.add("*", pattern, handler, func() { router.Router.HandleFunc(pattern, handler) })
}

func (router registryRouter) Method(method, pattern string, handler http.Handler) {
	handlerFunc := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) })
	router.add(method, pattern, handlerFunc, func() { router.Router.Method(method, pattern, handler) })
}

func (router registryRouter) MethodFunc(method, pattern string, handler http.HandlerFunc) {
	router.add(method, pattern, handler, func() { router.Router.MethodFunc(method, pattern, handler) })
}

func (router registryRouter) Connect(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodConnect, pattern, handler)
}

func (router registryRouter) Delete(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodDelete, pattern, handler)
}

func (router registryRouter) Get(pattern string, handler http.HandlerFunc) {
	router.add(http.MethodGet, pattern, handler, func() { router.Router.Get(pattern, handler) })
}

func (router registryRouter) Head(pattern string, handler http.HandlerFunc) {
	router.Router.Head(pattern, handler)
}

func (router registryRouter) Options(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodOptions, pattern, handler)
}

func (router registryRouter) Patch(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodPatch, pattern, handler)
}

func (router registryRouter) Post(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodPost, pattern, handler)
}

func (router registryRouter) Put(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodPut, pattern, handler)
}

func (router registryRouter) Trace(pattern string, handler http.HandlerFunc) {
	router.MethodFunc(http.MethodTrace, pattern, handler)
}

func (router registryRouter) NotFound(handler http.HandlerFunc) {
	router.Router.NotFound(handler)
}

func (router registryRouter) MethodNotAllowed(handler http.HandlerFunc) {
	router.Router.MethodNotAllowed(handler)
}

func (router registryRouter) Routes() []chi.Route {
	return router.Router.Routes()
}
