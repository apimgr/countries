package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/common/api"
	appmode "github.com/apimgr/countries/src/mode"
	"github.com/go-chi/chi/v5"
)

var (
	templateMethodRE = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE)$`)
	projectMethodRE  = regexp.MustCompile(`^[A-Z]+$`)
)

func TestAPIRouteContractMatchesSpecAndRouter(t *testing.T) {
	server := newTestServer(t)
	templateInventory := readMethodedRouteInventory(t, filepath.Join("..", "..", "AI.md"))
	templateRoutes := apiContractSubset(templateInventory)
	if !server.config.Server.Healthz.Root.Enabled {
		delete(templateRoutes, "GET /healthz")
		delete(templateRoutes, "HEAD /healthz")
	}
	projectRoutes := readMethodedRouteInventorySection(t, filepath.Join("..", "..", "IDEA.md"), "### API routes", "### Page routes")
	if len(projectRoutes) == 0 {
		t.Fatal("IDEA.md has no ### API routes inventory")
	}
	contract := make(map[string]struct{}, len(templateRoutes)+len(projectRoutes))
	for route := range templateRoutes {
		contract[route] = struct{}{}
	}
	for route := range projectRoutes {
		contract[route] = struct{}{}
	}
	contract = normalizeRouteSet(contract)

	routerRoutes := make(map[string]struct{})
	if err := collectRegisteredRoutes(server.router, routerRoutes); err != nil {
		t.Fatalf("walk registered routes: %v", err)
	}
	routerRoutes = excludeInternalRouteSet(normalizeRouteSet(routerRoutes))
	spec, err := server.OpenAPISpec()
	if err != nil {
		t.Fatalf("build OpenAPI route list: %v", err)
	}
	specRoutes := excludeInternalRouteSet(normalizeRouteSet(openAPIRoutes(spec)))
	registryRoutes := make(map[string]struct{})
	for _, route := range server.routeRegistry.Routes() {
		if route.Kind == "api" && route.Method != "*" {
			registryRoutes[route.Method+" "+route.Path] = struct{}{}
		}
	}
	registryRoutes = normalizeRouteSet(registryRoutes)
	assertRouteSetsMatch(t, "AI.md + IDEA.md inventory", contract, "router", routerRoutes)
	assertRouteSetsMatch(t, "router", routerRoutes, "OpenAPI", specRoutes)
	assertRouteSetsMatch(t, "AI.md + IDEA.md inventory", contract, "OpenAPI", specRoutes)
	assertRouteSetsMatch(t, "router", routerRoutes, "route registry", registryRoutes)
	assertRouteSetsMatch(t, "route registry", registryRoutes, "OpenAPI", specRoutes)
	assertRoutePrefixesMounted(t, templateInventory, routerRoutes)
}

func TestGETAPIContractRoutesSupportHEAD(t *testing.T) {
	server := newTestServer(t)
	routes := apiContractSubset(readMethodedRouteInventory(t, filepath.Join("..", "..", "AI.md")))
	for route := range readMethodedRouteInventorySection(t, filepath.Join("..", "..", "IDEA.md"), "### API routes", "### Page routes") {
		routes[route] = struct{}{}
	}
	if !server.config.Server.Healthz.Root.Enabled {
		delete(routes, "GET /healthz")
		delete(routes, "HEAD /healthz")
	}
	routes = normalizeRouteSet(routes)
	paths := make([]string, 0, len(routes))
	for route := range routes {
		if strings.HasPrefix(route, "GET ") {
			path := strings.TrimPrefix(route, "GET ")
			path = strings.NewReplacer(
				"{code}", "US",
				"{filename}", "not-found",
				"{id}", "00000000-0000-7000-8000-000000000000",
				"{name}", "csp",
				"{tracking_id}", "not-found",
			).Replace(path)
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	for index, path := range paths {
		getRequest := httptest.NewRequest(http.MethodGet, path, nil)
		headRequest := httptest.NewRequest(http.MethodHead, path, nil)
		getRequest.Header.Set("Accept", "application/json")
		headRequest.Header.Set("Accept", "application/json")
		port := index%65535 + 1
		getRequest.RemoteAddr = "192.0.2." + strconv.Itoa(index%254+1) + ":" + strconv.Itoa(port)
		headRequest.RemoteAddr = getRequest.RemoteAddr

		getResponse := httptest.NewRecorder()
		headResponse := httptest.NewRecorder()
		server.router.ServeHTTP(getResponse, getRequest)
		server.router.ServeHTTP(headResponse, headRequest)
		if headResponse.Code != getResponse.Code {
			t.Errorf("HEAD %s status = %d, GET status = %d", path, headResponse.Code, getResponse.Code)
		}
		if headResponse.Body.Len() != 0 {
			t.Errorf("HEAD %s returned %d body bytes", path, headResponse.Body.Len())
		}
		for _, name := range []string{"Allow", "Cache-Control", "Content-Type", "ETag", "Location", "Retry-After", "WWW-Authenticate"} {
			if got, want := headResponse.Header().Get(name), getResponse.Header().Get(name); got != want {
				t.Errorf("HEAD %s %s = %q, GET value = %q", path, name, got, want)
			}
		}
		if headResponse.Header().Get("Set-Cookie") != "" {
			t.Errorf("HEAD %s set a cookie", path)
		}
	}
}

func TestMethodedPageInventoriesMatchRouter(t *testing.T) {
	server := newTestServer(t)
	template := readMethodedRouteInventory(t, filepath.Join("..", "..", "AI.md"))
	project := readMethodedRouteInventory(t, filepath.Join("..", "..", "IDEA.md"))
	expected := make(map[string]struct{})
	for route := range template {
		if isPageContractRoute(route) && optionalTemplateRouteEnabled(server, route) {
			expected[route] = struct{}{}
		}
	}
	for route := range project {
		if isPageContractRoute(route) && optionalTemplateRouteEnabled(server, route) {
			expected[route] = struct{}{}
		}
	}
	registered := make(map[string]struct{})
	if err := chi.Walk(server.router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == "*" || method == http.MethodHead || (strings.Contains(path, "*") && path != "/sitemap-*") || !isPageContractRoute(method+" "+path) {
			return nil
		}
		registered[method+" "+path] = struct{}{}
		return nil
	}); err != nil {
		t.Fatalf("walk registered page routes: %v", err)
	}
	registryPages := make(map[string]struct{})
	for _, route := range server.routeRegistry.Routes() {
		key := route.Method + " " + route.Path
		if route.Kind == "page" && route.Method != "*" && isPageContractRoute(key) {
			registryPages[key] = struct{}{}
		}
	}
	expected = normalizeRouteSet(expected)
	assertRouteSetsMatch(t, "AI.md + IDEA.md page inventory", expected, "router", normalizeRouteSet(registered))
	assertRouteSetsMatch(t, "router page routes", normalizeRouteSet(registered), "AI.md + IDEA.md page inventory", expected)
	assertRouteSetsMatch(t, "router page routes", normalizeRouteSet(registered), "route registry page routes", normalizeRouteSet(registryPages))
}

func readMethodedRouteInventory(t *testing.T, path string) map[string]struct{} {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read route inventory %s: %v", path, err)
	}
	return parseMethodedRouteInventory(t, path, string(contents), strings.HasSuffix(path, "AI.md"), 1)
}

func readMethodedRouteInventorySection(t *testing.T, path, startHeading, endHeading string) map[string]struct{} {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read route inventory %s: %v", path, err)
	}
	text := string(contents)
	start := strings.Index(text, startHeading+"\n")
	if start < 0 {
		t.Fatalf("route inventory %s is missing %q", path, startHeading)
	}
	start += len(startHeading) + 1
	end := strings.Index(text[start:], endHeading+"\n")
	if end < 0 {
		t.Fatalf("route inventory %s is missing %q after %q", path, endHeading, startHeading)
	}
	return parseMethodedRouteInventory(t, path, text[start:start+end], false, strings.Count(text[:start], "\n")+1)
}

func parseMethodedRouteInventory(t *testing.T, path, text string, template bool, firstLine int) map[string]struct{} {
	lines := strings.Split(text, "\n")
	routes := make(map[string]struct{})
	fenced := false
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		headers := markdownTableCells(line)
		if len(headers) == 0 {
			continue
		}
		pathColumn, methodColumn := -1, -1
		for column, name := range headers {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "endpoint", "path", "route", "api route":
				pathColumn = column
			case "method", "methods":
				methodColumn = column
			}
		}
		if pathColumn < 0 || methodColumn < 0 || index+1 >= len(lines) || !isMarkdownTableSeparator(lines[index+1]) {
			continue
		}
		for row := index + 2; row < len(lines); row++ {
			cells := markdownTableCells(lines[row])
			if len(cells) == 0 {
				break
			}
			if len(cells) != len(headers) {
				t.Fatalf("malformed route row in %s:%d: expected %d cells, got %d", path, firstLine+row, len(headers), len(cells))
			}
			pathCell := strings.TrimSpace(cells[pathColumn])
			if len(pathCell) < 3 || pathCell[0] != '`' || pathCell[len(pathCell)-1] != '`' || strings.Count(pathCell, "`") != 2 {
				t.Fatalf("malformed path cell in %s:%d: %q", path, firstLine+row, pathCell)
			}
			routePath := pathCell[1 : len(pathCell)-1]
			if !strings.HasPrefix(routePath, "/") && !strings.HasPrefix(routePath, "{base}") {
				t.Fatalf("malformed route path in %s:%d: %q", path, firstLine+row, routePath)
			}
			methodCell := strings.TrimSpace(cells[methodColumn])
			methods := strings.Split(strings.ReplaceAll(methodCell, ",", "/"), "/")
			if len(methods) == 0 {
				t.Fatalf("malformed method cell in %s:%d: %q", path, row+1, methodCell)
			}
			for _, method := range methods {
				method = strings.TrimSpace(method)
				if method == "" {
					t.Fatalf("malformed method cell in %s:%d: %q", path, firstLine+row, methodCell)
				}
				if method == "ALL" {
					if len(methods) != 1 || !strings.HasSuffix(routePath, "/*") {
						t.Fatalf("ALL is valid only for a prefix route in %s:%d", path, firstLine+row)
					}
					routes["ALL "+strings.ReplaceAll(routePath, "{api_version}", "v1")] = struct{}{}
					continue
				}
				if (template && !templateMethodRE.MatchString(method)) || (!template && !projectMethodRE.MatchString(method)) {
					t.Fatalf("malformed method in %s:%d: %q", path, firstLine+row, method)
				}
				for _, expanded := range expandOptionalRoutePath(routePath) {
					expanded = strings.ReplaceAll(expanded, "{api_version}", "v1")
					routes[method+" "+expanded] = struct{}{}
				}
			}
		}
		index++
	}
	return routes
}

func assertRoutePrefixesMounted(t *testing.T, contract, router map[string]struct{}) {
	t.Helper()
	for route := range contract {
		if !strings.HasPrefix(route, "ALL ") {
			continue
		}
		prefix := strings.TrimSuffix(strings.TrimPrefix(route, "ALL "), "*")
		count := 0
		for registered := range router {
			separator := strings.IndexByte(registered, ' ')
			if separator > 0 && strings.HasPrefix(registered[separator+1:], prefix) {
				count++
			}
		}
		if count == 0 {
			t.Errorf("route prefix %s has no registered routes", route)
		}
	}
}

func expandOptionalRoutePath(path string) []string {
	open := strings.Index(path, "[")
	if open < 0 {
		return []string{path}
	}
	close := strings.Index(path[open+1:], "]")
	if close < 0 {
		return []string{path}
	}
	close += open + 1
	without := path[:open] + path[close+1:]
	with := path[:open] + path[open+1:close] + path[close+1:]
	result := expandOptionalRoutePath(without)
	return append(result, expandOptionalRoutePath(with)...)
}

func apiContractSubset(all map[string]struct{}) map[string]struct{} {
	result := make(map[string]struct{})
	for route := range all {
		if strings.HasPrefix(route, "ALL ") {
			continue
		}
		var path string
		if strings.HasPrefix(route, "GET ") {
			path = strings.TrimPrefix(route, "GET ")
		} else {
			separator := strings.IndexByte(route, ' ')
			if separator < 0 {
				continue
			}
			path = route[separator+1:]
		}
		if strings.HasPrefix(path, "/api/") || path == "/mcp" {
			if isInternalContractRoute(path) {
				continue
			}
			result[route] = struct{}{}
		}
	}
	return result
}

func excludeInternalRouteSet(routes map[string]struct{}) map[string]struct{} {
	result := make(map[string]struct{}, len(routes))
	for route := range routes {
		separator := strings.IndexByte(route, ' ')
		if separator >= 0 && isInternalContractRoute(route[separator+1:]) {
			continue
		}
		result[route] = struct{}{}
	}
	return result
}

func isInternalContractRoute(route string) bool {
	return route == "/metrics" || strings.HasPrefix(route, "/metrics/") || strings.Contains(route, "/metrics") || strings.HasPrefix(route, "/debug/") || strings.HasPrefix(route, "/server/tor/")
}

func isPageContractRoute(route string) bool {
	separator := strings.IndexByte(route, ' ')
	if separator < 0 {
		return false
	}
	path := route[separator+1:]
	return !strings.HasPrefix(path, "/api/") && path != "/mcp" && !isInternalContractRoute(path)
}

func optionalTemplateRouteEnabled(server *Server, route string) bool {
	separator := strings.IndexByte(route, ' ')
	path := route[separator+1:]
	if strings.HasPrefix(path, "/debug/") && !appmode.DebugEnabled() {
		return false
	}
	if strings.Contains(path, "/metrics") && !server.config.Server.Metrics.Enabled {
		return false
	}
	if path == "/metrics" && !server.config.Server.Metrics.Root.Enabled {
		return false
	}
	if path == "/healthz" && !server.config.Server.Healthz.Root.Enabled {
		return false
	}
	return true
}

func normalizeRouteSet(routes map[string]struct{}) map[string]struct{} {
	result := make(map[string]struct{}, len(routes))
	parameters := regexp.MustCompile(`\{[^}]+\}`)
	for route := range routes {
		route = strings.Replace(route, "/sitemap-{n}.xml", "/sitemap-*", 1)
		separator := strings.IndexByte(route, ' ')
		if separator >= 0 {
			path := route[separator+1:]
			if strings.HasPrefix(path, "/api/") && strings.HasSuffix(path, ".txt") && !strings.HasSuffix(path, "/server/healthz.txt") {
				route = route[:separator+1] + strings.TrimSuffix(path, ".txt")
			}
		}
		route = parameters.ReplaceAllString(route, "{}")
		result[route] = struct{}{}
	}
	return result
}

func markdownTableCells(line string) []string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
		return nil
	}
	cells := strings.Split(line[1:len(line)-1], "|")
	for index := range cells {
		cells[index] = strings.TrimSpace(cells[index])
	}
	return cells
}

func isMarkdownTableSeparator(line string) bool {
	cells := markdownTableCells(line)
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if strings.Trim(cell, ":- ") != "" || !strings.Contains(cell, "-") {
			return false
		}
	}
	return true
}

func collectRegisteredRoutes(routes chi.Routes, result map[string]struct{}) error {
	if err := chi.Walk(routes, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodHead || path == api.APIBasePath()+"/" || (!strings.HasPrefix(path, "/api/") && path != "/mcp") || !projectMethodRE.MatchString(method) {
			return nil
		}
		result[method+" "+path] = struct{}{}
		return nil
	}); err != nil {
		return err
	}
	if routes.Match(chi.NewRouteContext(), http.MethodGet, api.APIBasePath()) {
		result[http.MethodGet+" "+api.APIBasePath()] = struct{}{}
	}
	for _, route := range routes.Routes() {
		if route.Pattern != api.APIBasePath()+"/*" || route.SubRoutes == nil {
			continue
		}
		for _, child := range route.SubRoutes.Routes() {
			if child.Pattern == "/" && child.Handlers[http.MethodGet] != nil {
				result[http.MethodGet+" "+api.APIBasePath()] = struct{}{}
			}
		}
	}
	return nil
}

func openAPIRoutes(spec map[string]interface{}) map[string]struct{} {
	result := make(map[string]struct{})
	paths, _ := spec["paths"].(map[string]interface{})
	for path, rawItem := range paths {
		if !strings.HasPrefix(path, "/api/") && path != "/mcp" {
			continue
		}
		item, _ := rawItem.(map[string]interface{})
		for method := range item {
			upper := strings.ToUpper(method)
			if projectMethodRE.MatchString(upper) {
				result[upper+" "+path] = struct{}{}
				if upper == http.MethodGet {
					result[http.MethodHead+" "+path] = struct{}{}
				}
			}
		}
	}
	return result
}

func assertRouteSetsMatch(t *testing.T, leftName string, left map[string]struct{}, rightName string, right map[string]struct{}) {
	t.Helper()
	var missing []string
	for route := range left {
		if _, exists := right[route]; !exists {
			missing = append(missing, route)
		}
	}
	if len(missing) == 0 {
		return
	}
	sort.Strings(missing)
	t.Errorf("%s routes missing from %s: %s", leftName, rightName, strings.Join(missing, ", "))
}
