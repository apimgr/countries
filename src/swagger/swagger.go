// Package swagger defines the generated OpenAPI document for the public REST API.
//
//go:generate go run ./cmd/spec-gen --output openapi.json
package swagger

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/apimgr/countries/src/common/api"
	"github.com/go-chi/chi/v5"
)

//go:embed openapi.json
var snapshotFS embed.FS

var routePlaceholderPattern = regexp.MustCompile(`\{([^{}]+)\}`)

func operationCatalog() (string, map[string]interface{}, map[string]interface{}) {
	country := map[string]interface{}{
		"type":     "object",
		"required": []string{"name", "cca2", "cca3", "ccn3", "capital", "region", "subregion", "currencies", "languages", "area", "flag", "flag_svg_url", "latlng", "borders", "timezones", "tld"},
		"properties": map[string]interface{}{
			"name":            map[string]interface{}{"type": "object", "required": []string{"common", "official"}, "properties": map[string]interface{}{"common": map[string]interface{}{"type": "string"}, "official": map[string]interface{}{"type": "string"}}},
			"cca2":            map[string]interface{}{"type": "string", "minLength": 2, "maxLength": 2},
			"cca3":            map[string]interface{}{"type": "string", "minLength": 3, "maxLength": 3},
			"ccn3":            map[string]interface{}{"type": "string", "minLength": 3, "maxLength": 3},
			"capital":         map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
			"region":          map[string]interface{}{"type": "string"},
			"subregion":       map[string]interface{}{"type": "string"},
			"currencies":      map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"$ref": "#/components/schemas/Currency"}},
			"languages":       map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
			"population":      map[string]interface{}{"type": []string{"integer", "null"}, "format": "int64", "minimum": 0},
			"population_year": map[string]interface{}{"type": "integer", "format": "int32", "minimum": 2019, "maximum": 2024},
			"area":            map[string]interface{}{"type": "number", "minimum": 0},
			"flag":            map[string]interface{}{"type": "string"},
			"flag_svg_url":    map[string]interface{}{"type": "string", "format": "uri"},
			"timezones":       map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
			"latlng":          map[string]interface{}{"type": "array", "minItems": 2, "maxItems": 2, "items": map[string]interface{}{"type": "number"}},
			"borders":         map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string", "minLength": 3, "maxLength": 3}},
			"tld":             map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
		},
	}
	jsonResponse := func(description string) map[string]interface{} {
		return map[string]interface{}{"description": description, "content": map[string]interface{}{
			"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object"}},
			"text/plain":       map[string]interface{}{"schema": map[string]interface{}{"type": "string"}},
		}}
	}
	jsonRef := func(name string) map[string]interface{} {
		return map[string]interface{}{"$ref": "#/components/schemas/" + name}
	}
	jsonArray := func(item interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "array", "items": item}
	}
	jsonEnvelopeResponse := func(description string, data interface{}, extra map[string]interface{}) map[string]interface{} {
		properties := map[string]interface{}{"ok": map[string]interface{}{"type": "boolean", "const": true}, "data": data}
		required := []string{"ok", "data"}
		extraNames := make([]string, 0, len(extra))
		for name := range extra {
			extraNames = append(extraNames, name)
		}
		sort.Strings(extraNames)
		for _, name := range extraNames {
			properties[name] = extra[name]
			required = append(required, name)
		}
		return map[string]interface{}{"description": description, "content": map[string]interface{}{
			"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": required, "properties": properties}},
			"text/plain":       map[string]interface{}{"schema": map[string]interface{}{"type": "string"}},
		}}
	}
	directJSONResponse := func(description string, data interface{}) map[string]interface{} {
		return map[string]interface{}{"description": description, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": data}, "text/plain": map[string]interface{}{"schema": map[string]interface{}{"type": "string"}}}}
	}
	objectSchema := func(required []string, properties map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "object", "required": required, "properties": properties}
	}
	stringSchema := map[string]interface{}{"type": "string"}
	booleanSchema := map[string]interface{}{"type": "boolean"}
	stringArray := jsonArray(stringSchema)
	infoSectionSchema := objectSchema([]string{"id", "title", "text"}, map[string]interface{}{
		"id": stringSchema, "title": stringSchema, "title_key": stringSchema, "text": stringSchema, "text_key": stringSchema, "bullets": stringArray, "bullet_keys": stringArray,
	})
	infoPageSchema := objectSchema([]string{"path", "title"}, map[string]interface{}{"path": stringSchema, "title": stringSchema})
	countryDistanceSchema := map[string]interface{}{"allOf": []interface{}{jsonRef("Country"), objectSchema([]string{"distance"}, map[string]interface{}{"distance": map[string]interface{}{"type": "number"}})}}
	paginationSchema := objectSchema([]string{"page", "limit", "total", "pages"}, map[string]interface{}{
		"page": map[string]interface{}{"type": "integer", "format": "int32"}, "limit": map[string]interface{}{"type": "integer", "format": "int32"}, "total": map[string]interface{}{"type": "integer", "format": "int32"}, "pages": map[string]interface{}{"type": "integer", "format": "int32"},
	})
	statsSchema := objectSchema([]string{"total_countries", "version", "data_source"}, map[string]interface{}{
		"total_countries": map[string]interface{}{"type": "integer", "format": "int32"}, "version": stringSchema, "data_source": stringSchema,
	})
	countSchema := objectSchema([]string{"count"}, map[string]interface{}{"count": map[string]interface{}{"type": "integer", "format": "int32"}})
	publicInfoSchema := objectSchema(nil, map[string]interface{}{
		"title": stringSchema, "description": stringSchema, "content": stringSchema, "format": stringSchema, "policy": stringSchema,
		"name": stringSchema, "email": stringSchema, "privacy_url": stringSchema, "sections": jsonArray(jsonRef("PublicInfoSection")),
		"pages": jsonArray(jsonRef("PublicInfoPage")), "entries": jsonArray(jsonRef("SecurityThanksEntry")),
		"contacts": jsonArray(jsonRef("SecurityContact")), "expires": stringSchema, "pgp": jsonRef("PGPInfo"),
		"policy_url": stringSchema, "thanks_url": stringSchema, "report_url": stringSchema,
	})
	discoverySchema := objectSchema([]string{"name", "version", "api", "urls", "cli_versions"}, map[string]interface{}{
		"name": stringSchema, "version": stringSchema, "api": jsonRef("DiscoveryAPI"), "urls": stringArray,
		"cli_versions": map[string]interface{}{"type": "object", "additionalProperties": jsonRef("CLIVersion")}, "cli_min_version": map[string]interface{}{"type": []string{"string", "null"}},
		"onion": map[string]interface{}{"type": []string{"string", "null"}}, "i2p": map[string]interface{}{"type": []string{"string", "null"}},
	})
	homepageSchema := objectSchema([]string{"title", "description", "actions", "stats", "sections"}, map[string]interface{}{
		"title": stringSchema, "description": stringSchema, "badge": map[string]interface{}{"oneOf": []interface{}{jsonRef("HomepageBadge"), map[string]interface{}{"type": "null"}}},
		"lead_component": map[string]interface{}{"type": []string{"string", "null"}}, "actions": jsonArray(jsonRef("HomepageAction")),
		"stats": jsonArray(jsonRef("HomepageStat")), "sections": jsonArray(jsonRef("HomepageSection")),
	})
	healthSchema := objectSchema([]string{"project", "status", "version", "go_version", "build", "uptime", "mode", "timestamp", "features", "checks", "stats", "db_type", "db_locality"}, map[string]interface{}{
		"project": jsonRef("HealthProject"), "status": stringSchema, "pending_restart": booleanSchema, "restart_reason": stringArray, "degraded_reasons": stringArray,
		"version": stringSchema, "go_version": stringSchema, "build": jsonRef("HealthBuild"), "uptime": stringSchema, "mode": stringSchema,
		"timestamp": map[string]interface{}{"type": "string", "format": "date-time"}, "features": jsonRef("HealthFeatures"),
		"checks": jsonRef("HealthChecks"), "stats": jsonRef("HealthStats"),
		"db_type": stringSchema, "db_locality": stringSchema, "maintenance": jsonRef("HealthMaintenance"),
	})
	privacySchema := objectSchema([]string{"summary", "cookies", "data", "tracking", "retention", "third_party", "ccpa", "content"}, map[string]interface{}{
		"summary":     objectSchema([]string{"data_stored_on_server", "data_sold", "user_control"}, map[string]interface{}{"data_stored_on_server": booleanSchema, "data_sold": booleanSchema, "user_control": booleanSchema}),
		"cookies":     objectSchema([]string{"essential", "preferences", "analytics"}, map[string]interface{}{"essential": jsonRef("PrivacyCookie"), "preferences": jsonRef("PrivacyCookie"), "analytics": jsonRef("PrivacyCookie")}),
		"data":        objectSchema([]string{"sold", "stored_on_server", "sharing"}, map[string]interface{}{"sold": booleanSchema, "stored_on_server": booleanSchema, "sharing": jsonArray(jsonRef("PrivacySharing"))}),
		"tracking":    objectSchema([]string{"enabled", "type", "type_name"}, map[string]interface{}{"enabled": booleanSchema, "type": stringSchema, "type_name": stringSchema}),
		"retention":   jsonRef("PrivacyRetention"),
		"third_party": objectSchema([]string{"services"}, map[string]interface{}{"services": jsonArray(jsonRef("PrivacyThirdPartyService"))}),
		"ccpa":        objectSchema([]string{"applicable", "opt_out_url", "user_opted_out"}, map[string]interface{}{"applicable": booleanSchema, "opt_out_url": stringSchema, "user_opted_out": booleanSchema}),
		"content":     objectSchema([]string{"consent_message", "data_collection", "data_usage", "data_security"}, map[string]interface{}{"consent_message": stringSchema, "data_collection": stringSchema, "data_usage": stringSchema, "data_security": stringSchema}),
	})
	components := map[string]interface{}{
		"Country":                  country,
		"Currency":                 objectSchema([]string{"name", "symbol"}, map[string]interface{}{"name": stringSchema, "symbol": stringSchema}),
		"CountryDistance":          countryDistanceSchema,
		"Pagination":               paginationSchema,
		"Stats":                    statsSchema,
		"Count":                    countSchema,
		"PublicInfo":               publicInfoSchema,
		"PublicInfoSection":        infoSectionSchema,
		"PublicInfoPage":           infoPageSchema,
		"SecurityThanksEntry":      objectSchema([]string{"credit", "date", "severity"}, map[string]interface{}{"credit": stringSchema, "date": stringSchema, "severity": stringSchema}),
		"SecurityContact":          objectSchema([]string{"type", "value"}, map[string]interface{}{"type": stringSchema, "value": stringSchema}),
		"PGPInfo":                  objectSchema([]string{"available", "url", "fingerprint"}, map[string]interface{}{"available": booleanSchema, "url": map[string]interface{}{"type": []string{"string", "null"}}, "fingerprint": map[string]interface{}{"type": []string{"string", "null"}}}),
		"Discovery":                discoverySchema,
		"DiscoveryAPI":             objectSchema([]string{"current_version"}, map[string]interface{}{"current_version": stringSchema}),
		"CLIVersion":               objectSchema([]string{"version", "sha256"}, map[string]interface{}{"version": stringSchema, "sha256": stringSchema}),
		"Homepage":                 homepageSchema,
		"HomepageBadge":            objectSchema([]string{"label", "status"}, map[string]interface{}{"label": stringSchema, "status": stringSchema}),
		"HomepageAction":           objectSchema([]string{"id", "label", "url", "primary"}, map[string]interface{}{"id": stringSchema, "label": stringSchema, "url": stringSchema, "primary": booleanSchema}),
		"HomepageStat":             objectSchema([]string{"id", "label", "value"}, map[string]interface{}{"id": stringSchema, "label": stringSchema, "value": stringSchema}),
		"HomepageSection":          objectSchema([]string{"id", "title", "description"}, map[string]interface{}{"id": stringSchema, "title": stringSchema, "description": stringSchema, "items": jsonArray(jsonRef("HomepageItem")), "commands": jsonArray(jsonRef("HomepageCommand")), "component": stringSchema}),
		"HomepageItem":             objectSchema([]string{"id", "label", "description"}, map[string]interface{}{"id": stringSchema, "label": stringSchema, "url": map[string]interface{}{"type": []string{"string", "null"}}, "description": stringSchema}),
		"HomepageCommand":          objectSchema([]string{"id", "lang", "command"}, map[string]interface{}{"id": stringSchema, "lang": stringSchema, "command": stringSchema}),
		"Health":                   healthSchema,
		"HealthChecks":             map[string]interface{}{"type": "object", "required": []string{"database", "cache", "disk", "scheduler", "tor", "i2p"}, "properties": map[string]interface{}{"database": stringSchema, "cache": stringSchema, "disk": stringSchema, "scheduler": stringSchema, "tor": stringSchema, "i2p": stringSchema}, "additionalProperties": stringSchema},
		"HealthStats":              map[string]interface{}{"type": "object", "required": []string{"requests_total", "requests_24h", "active_connections"}, "properties": map[string]interface{}{"requests_total": map[string]interface{}{"type": "integer", "format": "int64"}, "requests_24h": map[string]interface{}{"type": "integer", "format": "int64"}, "active_connections": map[string]interface{}{"type": "integer", "format": "int64"}}, "additionalProperties": map[string]interface{}{"type": "integer", "format": "int64"}},
		"HealthProject":            objectSchema([]string{"name", "tagline", "description"}, map[string]interface{}{"name": stringSchema, "tagline": stringSchema, "description": stringSchema}),
		"HealthBuild":              objectSchema([]string{"commit", "date"}, map[string]interface{}{"commit": stringSchema, "date": stringSchema}),
		"HealthFeatures":           objectSchema([]string{"database", "tor", "i2p", "geoip", "cache"}, map[string]interface{}{"database": jsonRef("HealthDatabase"), "tor": jsonRef("HealthOverlay"), "i2p": jsonRef("HealthI2P"), "geoip": booleanSchema, "cache": jsonRef("HealthCache")}),
		"HealthDatabase":           objectSchema([]string{"fallback"}, map[string]interface{}{"fallback": booleanSchema}),
		"HealthCache":              objectSchema([]string{"fallback"}, map[string]interface{}{"fallback": booleanSchema}),
		"HealthOverlay":            objectSchema([]string{"enabled", "running", "state", "status", "hostname"}, map[string]interface{}{"enabled": booleanSchema, "running": booleanSchema, "state": stringSchema, "status": stringSchema, "hostname": stringSchema}),
		"HealthI2P":                objectSchema([]string{"enabled", "running", "status", "state", "hostname", "provider"}, map[string]interface{}{"enabled": booleanSchema, "running": booleanSchema, "status": stringSchema, "state": stringSchema, "hostname": stringSchema, "provider": stringSchema}),
		"HealthMaintenance":        objectSchema([]string{"reason", "message", "since", "self_healing"}, map[string]interface{}{"reason": stringSchema, "message": stringSchema, "since": map[string]interface{}{"type": "string", "format": "date-time"}, "self_healing": jsonRef("HealthSelfHealing")}),
		"HealthSelfHealing":        objectSchema([]string{"enabled", "exhausted", "attempts", "last_attempt", "next_attempt"}, map[string]interface{}{"enabled": booleanSchema, "exhausted": booleanSchema, "attempts": map[string]interface{}{"type": "integer", "format": "int32"}, "last_attempt": map[string]interface{}{"type": []string{"string", "null"}, "format": "date-time"}, "next_attempt": map[string]interface{}{"type": []string{"string", "null"}, "format": "date-time"}}),
		"Privacy":                  privacySchema,
		"PrivacyCookie":            objectSchema([]string{"enabled", "description"}, map[string]interface{}{"enabled": booleanSchema, "description": stringSchema}),
		"PrivacySharing":           objectSchema([]string{"condition", "when", "data"}, map[string]interface{}{"condition": stringSchema, "when": stringSchema, "data": stringSchema}),
		"PrivacyRetention":         objectSchema([]string{"period", "export_available", "deletion_available"}, map[string]interface{}{"period": stringSchema, "export_available": booleanSchema, "deletion_available": booleanSchema}),
		"PrivacyThirdPartyService": objectSchema([]string{"name", "purpose", "data_sent", "policy_url"}, map[string]interface{}{"name": stringSchema, "purpose": stringSchema, "data_sent": stringSchema, "policy_url": stringSchema}),
		"Error":                    objectSchema([]string{"ok", "error", "message"}, map[string]interface{}{"ok": map[string]interface{}{"type": "boolean", "const": false}, "error": map[string]interface{}{"type": "string", "pattern": "^[A-Z][A-Z0-9_]*$"}, "message": stringSchema, "details": map[string]interface{}{"type": "object", "additionalProperties": true}}),
	}
	countryResponse := func(description string) map[string]interface{} {
		return jsonEnvelopeResponse(description, jsonRef("Country"), nil)
	}
	simpleGet := func(summary string) map[string]interface{} {
		return map[string]interface{}{"get": map[string]interface{}{"summary": summary, "responses": map[string]interface{}{"200": jsonResponse(summary)}}}
	}
	infoGet := func(summary string) map[string]interface{} {
		return map[string]interface{}{"get": map[string]interface{}{"summary": summary, "responses": map[string]interface{}{"200": jsonEnvelopeResponse(summary, jsonRef("PublicInfo"), nil)}}}
	}
	basePath := api.APIBasePath()
	annotations := map[string]interface{}{
		basePath:               map[string]interface{}{"get": map[string]interface{}{"summary": "Discover API and CLI versions", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("API and CLI discovery metadata", jsonRef("Discovery"), nil)}}},
		basePath + "/homepage": map[string]interface{}{"get": map[string]interface{}{"summary": "Read localized homepage content", "parameters": []interface{}{map[string]interface{}{"name": "lang", "in": "query", "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Localized homepage content", jsonRef("Homepage"), nil)}}},
		basePath + "/countries": map[string]interface{}{"get": map[string]interface{}{"summary": "List and filter countries", "parameters": []interface{}{
			map[string]interface{}{"name": "page", "in": "query", "schema": map[string]interface{}{"type": "integer", "minimum": 1, "default": 1}},
			map[string]interface{}{"name": "limit", "in": "query", "schema": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 1000, "default": 250}},
			map[string]interface{}{"name": "q", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "code", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "region", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "currency", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "language", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
		}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Paginated country records", jsonArray(jsonRef("Country")), map[string]interface{}{"pagination": jsonRef("Pagination")}), "400": jsonResponse("Invalid filters or pagination")}}},
		basePath + "/countries/{code}": map[string]interface{}{"get": map[string]interface{}{"summary": "Read a country by ISO alpha-2, alpha-3, or numeric code", "parameters": []interface{}{map[string]interface{}{"name": "code", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string", "pattern": "^([A-Za-z]{2}|[A-Za-z]{3}|[0-9]{3})$"}}}, "responses": map[string]interface{}{"200": countryResponse("Country record"), "404": jsonResponse("Country code not found")}}},
		basePath + "/countries/search": map[string]interface{}{"get": map[string]interface{}{"summary": "Search countries by any supported field", "parameters": []interface{}{
			map[string]interface{}{"name": "q", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "code", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "region", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "currency", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
			map[string]interface{}{"name": "language", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 256}},
		}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Matching countries", jsonArray(jsonRef("Country")), map[string]interface{}{"pagination": jsonRef("Pagination")}), "400": jsonResponse("At least one valid filter is required")}}},
		basePath + "/coordinates": map[string]interface{}{
			"get":  map[string]interface{}{"summary": "Find nearest country", "parameters": []interface{}{map[string]interface{}{"name": "lat", "in": "query", "required": true, "schema": map[string]interface{}{"type": "number", "minimum": -90, "maximum": 90}}, map[string]interface{}{"name": "lon", "in": "query", "required": true, "schema": map[string]interface{}{"type": "number", "minimum": -180, "maximum": 180}}}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Nearest country and distance", jsonRef("CountryDistance"), nil), "400": jsonResponse("Invalid coordinates")}},
			"post": map[string]interface{}{"summary": "Find nearest country from JSON coordinates", "requestBody": map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": []string{"lat", "lon"}, "properties": map[string]interface{}{"lat": map[string]interface{}{"type": "number", "minimum": -90, "maximum": 90}, "lon": map[string]interface{}{"type": "number", "minimum": -180, "maximum": 180}}}}}}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Nearest country and distance", jsonRef("CountryDistance"), nil), "400": jsonResponse("Invalid coordinates")}},
		},
		basePath + "/nearby":                 map[string]interface{}{"get": map[string]interface{}{"summary": "Find country centroids within a radius", "parameters": []interface{}{map[string]interface{}{"name": "lat", "in": "query", "required": true, "schema": map[string]interface{}{"type": "number", "minimum": -90, "maximum": 90}}, map[string]interface{}{"name": "lon", "in": "query", "required": true, "schema": map[string]interface{}{"type": "number", "minimum": -180, "maximum": 180}}, map[string]interface{}{"name": "radius", "in": "query", "required": false, "schema": map[string]interface{}{"type": "number", "minimum": 0, "maximum": 20038, "default": 500}}}, "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Nearby countries", jsonArray(jsonRef("CountryDistance")), map[string]interface{}{"count": map[string]interface{}{"type": "integer", "format": "int32"}}), "400": jsonResponse("Invalid coordinates or radius")}}},
		basePath + "/stats":                  map[string]interface{}{"get": map[string]interface{}{"summary": "Read dataset statistics", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Dataset statistics", jsonRef("Stats"), nil)}}},
		basePath + "/server/healthz":         map[string]interface{}{"get": map[string]interface{}{"summary": "Read service health", "responses": map[string]interface{}{"200": directJSONResponse("Service health", jsonRef("Health")), "503": directJSONResponse("Service is unhealthy", jsonRef("Health"))}}},
		basePath + "/server/healthz.txt":     map[string]interface{}{"get": map[string]interface{}{"summary": "Read plain-text service health", "responses": map[string]interface{}{"200": map[string]interface{}{"description": "Flattened service health", "content": map[string]interface{}{"text/plain": map[string]interface{}{"schema": map[string]interface{}{"type": "string"}}}}, "503": map[string]interface{}{"description": "Service is unhealthy", "content": map[string]interface{}{"text/plain": map[string]interface{}{"schema": map[string]interface{}{"type": "string"}}}}}}},
		basePath + "/server/about":           infoGet("Read service information"),
		basePath + "/server/help":            infoGet("Read API usage help"),
		basePath + "/server/help/mcp":        infoGet("Read MCP connection help"),
		basePath + "/server/mcp":             map[string]interface{}{"post": map[string]interface{}{"summary": "Call the Model Context Protocol endpoint", "responses": map[string]interface{}{"200": jsonResponse("MCP JSON-RPC response"), "400": jsonResponse("Invalid protocol version or headers"), "401": jsonResponse("Bearer token required"), "403": jsonResponse("Origin rejected"), "404": jsonResponse("MCP method not found"), "405": jsonResponse("POST required")}}},
		basePath + "/server/privacy":         map[string]interface{}{"get": map[string]interface{}{"summary": "Read the privacy notice", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Privacy notice and cookie-dependent opt-out state", jsonRef("Privacy"), nil)}}},
		basePath + "/server/terms":           infoGet("Read the service terms"),
		basePath + "/server/security":        infoGet("Read security reporting information"),
		basePath + "/server/security/policy": map[string]interface{}{"get": map[string]interface{}{"summary": "Read security policy", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Security policy", objectSchema([]string{"policy"}, map[string]interface{}{"policy": stringSchema}), nil)}}},
		basePath + "/server/security/thanks": map[string]interface{}{"get": map[string]interface{}{"summary": "Read security acknowledgments", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Security acknowledgments", objectSchema([]string{"entries"}, map[string]interface{}{"entries": jsonArray(jsonRef("SecurityThanksEntry"))}), nil)}}},
		basePath + "/server/contact": map[string]interface{}{
			"get":  map[string]interface{}{"summary": "Read the public report form descriptor", "parameters": []interface{}{map[string]interface{}{"name": "security_id", "in": "query", "schema": map[string]interface{}{"type": "string", "maxLength": 64}}}, "responses": map[string]interface{}{"200": jsonResponse("Contact/report fields, CAPTCHA challenge and single-use form token"), "404": jsonResponse("Report form is disabled")}},
			"post": map[string]interface{}{"summary": "Submit or confirm a contact/security report", "requestBody": map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": []string{"type", "form_token"}, "properties": map[string]interface{}{"type": map[string]interface{}{"type": "string", "enum": []string{"abuse", "dmca", "privacy", "security"}}, "form_token": map[string]interface{}{"type": "string"}, "step": map[string]interface{}{"type": "string", "enum": []string{"submit", "confirm", "edit"}}, "review_token": map[string]interface{}{"type": "string"}, "confirmed": map[string]interface{}{"type": "boolean"}, "captcha_id": map[string]interface{}{"type": "string"}, "captcha_answer": map[string]interface{}{"type": "string"}, "captcha_response": map[string]interface{}{"type": "string"}, "name": map[string]interface{}{"type": "string", "maxLength": 100}, "email": map[string]interface{}{"type": "string", "format": "email", "maxLength": 254}, "subject": map[string]interface{}{"type": "string", "maxLength": 200}, "message": map[string]interface{}{"type": "string", "maxLength": 5000}}}}}}, "responses": map[string]interface{}{"200": jsonResponse("Review or accepted report result"), "400": jsonResponse("Invalid form or CAPTCHA proof"), "404": jsonResponse("Report form is disabled"), "429": jsonResponse("Report rate limit exceeded")}},
		},
		basePath + "/server/dpo":                     map[string]interface{}{"get": map[string]interface{}{"summary": "Read data protection contact information", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Data protection contact information", objectSchema([]string{"name", "email", "privacy_url"}, map[string]interface{}{"name": stringSchema, "email": stringSchema, "privacy_url": stringSchema}), nil)}}},
		basePath + "/server/preferences":             map[string]interface{}{"get": map[string]interface{}{"summary": "Read browser preferences", "responses": map[string]interface{}{"200": jsonResponse("Effective theme, language, and guest preferences")}}, "post": map[string]interface{}{"summary": "Save browser preferences", "responses": map[string]interface{}{"200": jsonResponse("Applied preferences"), "400": jsonResponse("No supplied preference value was valid")}}},
		basePath + "/server/preferences/sync/import": map[string]interface{}{"get": map[string]interface{}{"summary": "Import guest preferences from a share link", "responses": map[string]interface{}{"200": jsonResponse("Applied and ignored preference names")}}},
		basePath + "/server/preferences/sync": map[string]interface{}{
			"get":  map[string]interface{}{"summary": "Export guest preferences", "responses": map[string]interface{}{"200": jsonResponse("Current preference state, share URL, and short code")}},
			"post": map[string]interface{}{"summary": "Import guest preferences from a code", "requestBody": map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"code": map[string]interface{}{"type": "string", "maxLength": 2048}, "theme": map[string]interface{}{"type": "string", "enum": []string{"dark", "light", "auto"}}, "lang": map[string]interface{}{"type": "string"}}}}, "application/x-www-form-urlencoded": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"code": map[string]interface{}{"type": "string", "maxLength": 2048}, "theme": map[string]interface{}{"type": "string", "enum": []string{"dark", "light", "auto"}}, "lang": map[string]interface{}{"type": "string"}}}}}}, "responses": map[string]interface{}{"200": jsonResponse("Applied preferences"), "400": jsonResponse("No supported preference value was supplied")}},
		},
		basePath + "/server/preferences/tokens": map[string]interface{}{
			"get":  map[string]interface{}{"summary": "List masked owner tokens", "responses": map[string]interface{}{"200": jsonResponse("Primary and linked token metadata, including scopes"), "401": jsonResponse("Primary owner bearer token required"), "403": jsonResponse("Global token-management scope required")}},
			"post": map[string]interface{}{"summary": "Create a linked owner token", "requestBody": linkedTokenRequestBody(true), "responses": map[string]interface{}{"201": jsonResponse("Created linked token and raw linked_token value"), "400": jsonResponse("Invalid token request"), "401": jsonResponse("Primary owner bearer token required"), "403": jsonResponse("Global token-management scope required"), "409": jsonResponse("Token name already exists or linked-token limit reached")}},
		},
		basePath + "/server/preferences/tokens/primary": map[string]interface{}{
			"post":   map[string]interface{}{"summary": "Issue the primary owner token", "responses": map[string]interface{}{"201": jsonResponse("Issued primary token in owner_token")}},
			"delete": map[string]interface{}{"summary": "Revoke the primary owner token and delete the owner, linked tokens, and resources", "requestBody": map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": []string{"confirm"}, "properties": map[string]interface{}{"confirm": map[string]interface{}{"type": "string", "minLength": 4, "maxLength": 4, "description": "The last four characters of the primary token"}}}}}}, "responses": map[string]interface{}{"200": jsonResponse("Revoked primary owner and deleted its tokens and resources"), "400": jsonResponse("Confirmation must match the last four characters of the primary token"), "401": jsonResponse("Primary owner bearer token required"), "403": jsonResponse("Primary owner token required; linked tokens cannot manage tokens")}},
		},
		basePath + "/server/preferences/tokens/primary/reveal": map[string]interface{}{"post": map[string]interface{}{"summary": "Reveal the primary owner token", "responses": map[string]interface{}{"200": jsonResponse("Primary token"), "401": jsonResponse("Primary owner bearer token required")}}},
		basePath + "/server/preferences/tokens/primary/rotate": map[string]interface{}{"post": map[string]interface{}{"summary": "Rotate the primary owner token", "responses": map[string]interface{}{"200": jsonResponse("Rotated primary token"), "401": jsonResponse("Primary owner bearer token required")}}},
		basePath + "/server/preferences/tokens/{id}": map[string]interface{}{
			"patch":  map[string]interface{}{"summary": "Update a linked token", "parameters": []interface{}{map[string]interface{}{"name": "id", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}, "requestBody": linkedTokenRequestBody(false), "responses": map[string]interface{}{"200": jsonResponse("Updated token metadata"), "400": jsonResponse("Invalid token request"), "401": jsonResponse("Primary owner bearer token required"), "403": jsonResponse("Global token-management scope required"), "404": jsonResponse("Token not found"), "409": jsonResponse("Token name already exists")}},
			"delete": map[string]interface{}{"summary": "Revoke a linked token", "parameters": []interface{}{map[string]interface{}{"name": "id", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonResponse("Revoked token"), "401": jsonResponse("Primary owner bearer token required"), "404": jsonResponse("Token not found")}},
		},
		basePath + "/server/preferences/tokens/{id}/reveal": map[string]interface{}{"post": map[string]interface{}{"summary": "Reveal a linked token", "parameters": []interface{}{map[string]interface{}{"name": "id", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonResponse("Linked token"), "401": jsonResponse("Primary owner bearer token required"), "404": jsonResponse("Token not found")}}},
		basePath + "/server/preferences/tokens/{id}/rotate": map[string]interface{}{"post": map[string]interface{}{"summary": "Rotate a linked token", "parameters": []interface{}{map[string]interface{}{"name": "id", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonResponse("Rotated linked token"), "401": jsonResponse("Primary owner bearer token required"), "404": jsonResponse("Token not found")}}},
		basePath + "/server/swagger":                        simpleGet("Read the OpenAPI document"),
		basePath + "/count":                                 map[string]interface{}{"get": map[string]interface{}{"summary": "Read the country count", "x-primary": "count", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("Country count", jsonRef("Count"), nil)}}},
		basePath + "/server/reports/{name}":                 map[string]interface{}{"post": map[string]interface{}{"summary": "Submit a browser security report", "parameters": []interface{}{map[string]interface{}{"name": "name", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string", "enum": []string{"default", "csp", "nel"}}}}, "requestBody": map[string]interface{}{"required": true, "content": map[string]interface{}{"application/csp-report": map[string]interface{}{"schema": map[string]interface{}{"type": "object"}}, "application/reports+json": map[string]interface{}{"schema": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "object"}}}}}, "responses": map[string]interface{}{"204": map[string]interface{}{"description": "Report accepted"}, "413": jsonResponse("Report body is too large"), "415": jsonResponse("Unsupported report media type")}}},
		basePath + "/cli/binaries/{filename}":               map[string]interface{}{"get": map[string]interface{}{"summary": "Download a verified static CLI binary", "parameters": []interface{}{map[string]interface{}{"name": "filename", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": map[string]interface{}{"description": "Verified CLI executable", "content": map[string]interface{}{"application/octet-stream": map[string]interface{}{"schema": map[string]interface{}{"type": "string", "format": "binary"}}}}, "401": jsonResponse("Operator token required when downloads are private"), "404": jsonResponse("CLI binary not found")}}},
		basePath + "/server/graphql":                        map[string]interface{}{"get": map[string]interface{}{"summary": "Execute a read-only GraphQL query", "parameters": []interface{}{map[string]interface{}{"name": "query", "in": "query", "required": true, "schema": map[string]interface{}{"type": "string"}}, map[string]interface{}{"name": "variables", "in": "query", "required": false, "schema": map[string]interface{}{"type": "string"}}, map[string]interface{}{"name": "operationName", "in": "query", "required": false, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonResponse("GraphQL result"), "400": jsonResponse("Invalid GraphQL request")}}, "post": map[string]interface{}{"summary": "Execute a read-only GraphQL query", "responses": map[string]interface{}{"200": jsonResponse("GraphQL result"), "400": jsonResponse("Invalid GraphQL request")}}},
		basePath + "/server/auth/check":                     map[string]interface{}{"get": map[string]interface{}{"summary": "Check owner token validity and scopes", "responses": map[string]interface{}{"200": jsonResponse("Owner token validity and scopes"), "401": jsonResponse("Owner bearer token required")}}},
		"/api/healthz":                                      map[string]interface{}{"get": map[string]interface{}{"summary": "Health check compatibility alias", "deprecated": true, "responses": map[string]interface{}{"200": directJSONResponse("Service health", jsonRef("Health")), "503": directJSONResponse("Service is unhealthy", jsonRef("Health"))}}},
		"/api/swagger":                                      map[string]interface{}{"get": map[string]interface{}{"summary": "OpenAPI discovery alias", "deprecated": true, "responses": map[string]interface{}{"200": jsonResponse("OpenAPI document")}}},
		"/api/graphql":                                      map[string]interface{}{"get": map[string]interface{}{"summary": "GraphQL discovery alias", "deprecated": true, "parameters": []interface{}{map[string]interface{}{"name": "query", "in": "query", "required": true, "schema": map[string]interface{}{"type": "string"}}, map[string]interface{}{"name": "variables", "in": "query", "required": false, "schema": map[string]interface{}{"type": "string"}}, map[string]interface{}{"name": "operationName", "in": "query", "required": false, "schema": map[string]interface{}{"type": "string"}}}, "responses": map[string]interface{}{"200": jsonResponse("GraphQL result"), "400": jsonResponse("Invalid GraphQL request")}}, "post": map[string]interface{}{"summary": "GraphQL discovery alias", "deprecated": true, "responses": map[string]interface{}{"200": jsonResponse("GraphQL result")}}},
		"/api/mcp":                                          map[string]interface{}{"post": map[string]interface{}{"summary": "MCP discovery alias", "deprecated": true, "responses": map[string]interface{}{"200": jsonResponse("MCP response")}}},
		"/mcp":                                              map[string]interface{}{"post": map[string]interface{}{"summary": "MCP root alias", "deprecated": true, "responses": map[string]interface{}{"200": jsonResponse("MCP response")}}},
		"/api/autodiscover":                                 map[string]interface{}{"get": map[string]interface{}{"summary": "Discover API and CLI versions", "responses": map[string]interface{}{"200": jsonEnvelopeResponse("API and CLI discovery metadata", jsonRef("Discovery"), nil)}}},
	}
	return basePath, annotations, components
}

// Spec serializes route records into an OpenAPI document.
func Spec(version string, router chi.Routes, registries ...[]RouteRecord) (map[string]interface{}, error) {
	basePath, annotations, components := operationCatalog()
	var routes []RouteRecord
	if len(registries) > 0 {
		routes = registries[0]
	} else {
		var err error
		routes, err = routeDefinitionsFromCatalog(basePath, annotations)
		if err != nil {
			return nil, err
		}
		if router != nil {
			routes = mountedRouteRecords(router, routes)
		}
	}
	var paths map[string]interface{}
	var err error
	paths, err = generatedPathsFromRecords(routes)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"openapi": "3.1.0",
		"info":    map[string]interface{}{"title": "Countries API", "version": version, "description": "Country data REST API and server operations. JSON is the default; API GET routes also support plain text using Accept: text/plain or a .txt suffix."},
		"servers": []interface{}{map[string]interface{}{"url": "/"}},
		"paths":   paths,
		"components": map[string]interface{}{
			"securitySchemes": map[string]interface{}{"BearerAuth": map[string]interface{}{"type": "http", "scheme": "bearer", "description": "Use the owner bearer token or operator bearer token required by the operation."}},
			"schemas":         components,
		},
	}, nil
}

// RouteRecord is the router-independent subset used to generate the OpenAPI
// route list from the server's authoritative route registry.
type RouteRecord struct {
	Method      string
	Path        string
	PathParams  any
	OperationID string
	Summary     string
	Auth        string
	Listed      bool
	Internal    bool
	Request     any
	Response    any
	Primary     string
	Message     string
	Binary      string
	Class       string
	Metadata    map[string]interface{}
}

// RouteDefinitions returns the reusable operation metadata records consumed by
// the server registry and by OpenAPI generation.
func RouteDefinitions() ([]RouteRecord, error) {
	basePath, annotations, _ := operationCatalog()
	return routeDefinitionsFromCatalog(basePath, annotations)
}

func routeDefinitionsFromCatalog(basePath string, annotations map[string]interface{}) ([]RouteRecord, error) {
	paths := normalizeCatalogOperations(basePath, annotations)
	pathNames := make([]string, 0, len(paths))
	for path := range paths {
		pathNames = append(pathNames, path)
	}
	sort.Strings(pathNames)
	records := make([]RouteRecord, 0)
	for _, path := range pathNames {
		item, _ := paths[path].(map[string]interface{})
		methods := make([]string, 0, len(item))
		for method := range item {
			if isOpenAPIMethod(method) {
				methods = append(methods, method)
			}
		}
		sort.Strings(methods)
		for _, method := range methods {
			operation, _ := item[method].(map[string]interface{})
			if operation == nil {
				continue
			}
			metadata := cloneOperationMap(operation)
			record := RouteRecord{Method: strings.ToUpper(method), Path: path, Listed: operation["x-listed"] != false, Metadata: metadata}
			record.Primary, _ = operation["x-primary"].(string)
			delete(metadata, "x-primary")
			record.OperationID, _ = operation["operationId"].(string)
			record.Summary, _ = operation["summary"].(string)
			body := operation["requestBody"]
			record.Request = body
			record.Response = operation["responses"]
			record.Auth = catalogAuthentication(method, path)
			if parameters, ok := operation["parameters"].([]interface{}); ok {
				pathParams := make(map[string]interface{})
				queryParams := make([]interface{}, 0, len(parameters))
				for _, raw := range parameters {
					parameter, _ := raw.(map[string]interface{})
					if parameter["in"] == "query" {
						queryParams = append(queryParams, parameter)
						continue
					}
					if parameter["in"] != "path" {
						continue
					}
					name, _ := parameter["name"].(string)
					if name != "" {
						if parameter["required"] != true {
							return nil, fmt.Errorf("route %s %s path parameter %q is optional", record.Method, record.Path, name)
						}
						pathParams[name] = parameter
					}
				}
				if len(pathParams) > 0 {
					record.PathParams = pathParams
				}
				if len(queryParams) > 0 || body != nil {
					record.Request = map[string]interface{}{"query": queryParams, "body": body}
				}
			}
			placeholderNames := routePlaceholderPattern.FindAllStringSubmatch(path, -1)
			pathParams, _ := record.PathParams.(map[string]interface{})
			if len(placeholderNames) != len(pathParams) {
				return nil, fmt.Errorf("route %s %s has %d path placeholders and %d PathParams", record.Method, path, len(placeholderNames), len(pathParams))
			}
			for _, placeholder := range placeholderNames {
				if _, ok := pathParams[placeholder[1]]; !ok {
					return nil, fmt.Errorf("route %s %s is missing PathParams field %q", record.Method, path, placeholder[1])
				}
			}
			if responses, ok := operation["responses"].(map[string]interface{}); ok {
				for _, raw := range responses {
					response, _ := raw.(map[string]interface{})
					content, _ := response["content"].(map[string]interface{})
					if len(content) == 1 {
						for mediaType := range content {
							if !strings.Contains(mediaType, "json") && !strings.Contains(mediaType, "text/plain") {
								record.Binary = mediaType
							}
						}
					}
				}
			}
			records = append(records, record)
		}
	}
	return records, nil
}

func cloneOperationMap(source map[string]interface{}) map[string]interface{} {
	clone := make(map[string]interface{}, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func normalizeCatalogOperations(basePath string, annotations map[string]interface{}) map[string]interface{} {
	paths := make(map[string]interface{}, len(annotations))
	usedOperationIDs := make(map[string]bool)
	pathNames := make([]string, 0, len(annotations))
	for path := range annotations {
		pathNames = append(pathNames, path)
	}
	sort.Strings(pathNames)
	for _, path := range pathNames {
		item, _ := annotations[path].(map[string]interface{})
		copyItem := make(map[string]interface{}, len(item))
		methods := make([]string, 0, len(item))
		for method := range item {
			if isOpenAPIMethod(method) {
				methods = append(methods, method)
			}
		}
		sort.Strings(methods)
		for _, method := range methods {
			operation, _ := item[method].(map[string]interface{})
			operation = cloneOperationMap(operation)
			if responses, ok := operation["responses"].(map[string]interface{}); ok {
				for status, rawResponse := range responses {
					code, err := strconv.Atoi(status)
					response, valid := rawResponse.(map[string]interface{})
					content, hasContent := response["content"].(map[string]interface{})
					if err != nil || code < 400 || !valid || !hasContent {
						continue
					}
					if jsonContent, ok := content["application/json"].(map[string]interface{}); ok {
						if (path == basePath+"/server/healthz" || path == "/api/healthz") && status == "503" {
							continue
						}
						jsonContent["schema"] = map[string]interface{}{"$ref": "#/components/schemas/Error"}
					}
				}
			}
			operationID, _ := operation["operationId"].(string)
			if operationID == "" {
				operationID = makeOperationID(method, path)
			}
			if usedOperationIDs[operationID] {
				operationID = makeOperationID(method, path) + "At" + strings.NewReplacer("/", "", "{", "", "}", "", ".", "Text").Replace(path)
			}
			for usedOperationIDs[operationID] {
				operationID += "Route"
			}
			usedOperationIDs[operationID] = true
			operation["operationId"] = operationID
			if catalogAuthentication(method, path) != "none" {
				operation["security"] = []interface{}{map[string]interface{}{"BearerAuth": []string{}}}
			}
			auth := catalogAuthentication(method, path)
			if auth == "operator" || auth == "service" {
				operation["x-listed"] = false
			} else {
				delete(operation, "x-listed")
			}
			copyItem[method] = operation
		}
		paths[path] = copyItem
	}
	return paths
}

func mountedRouteRecords(router chi.Routes, definitions []RouteRecord) []RouteRecord {
	mounted := make(map[string]struct{})
	_ = chi.Walk(router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method != http.MethodHead {
			mounted[strings.ToUpper(method)+" "+path] = struct{}{}
		}
		return nil
	})
	routes := make([]RouteRecord, 0, len(definitions))
	for _, definition := range definitions {
		if _, ok := mounted[definition.Method+" "+definition.Path]; ok {
			routes = append(routes, definition)
		}
	}
	return routes
}

func catalogAuthentication(method, path string) string {
	path = strings.TrimSuffix(path, ".txt")
	switch {
	case strings.Contains(path, "/metrics"):
		return "service"
	case strings.HasPrefix(path, "/debug/") || strings.Contains(path, "/server/network/tor") || strings.Contains(path, "/server/network/i2p"):
		return "operator"
	case path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp"):
		return "token"
	case strings.Contains(path, "/server/preferences/"):
		if strings.HasSuffix(path, "/server/preferences/tokens/primary") && method == "post" {
			return "none"
		}
		return "owner"
	case strings.HasSuffix(path, "/server/auth/check"):
		return "owner"
	case requiresBearer(method, path):
		return "token"
	default:
		return "none"
	}
}

func generatedPathsFromRecords(routes []RouteRecord) (map[string]interface{}, error) {
	paths := make(map[string]interface{})
	for _, route := range routes {
		if route.Internal || !isDocumentedAPIPath(route.Path) || route.Path == api.APIBasePath()+"/" {
			continue
		}
		path := strings.ReplaceAll(route.Path, "*", "{path}")
		method := strings.ToLower(route.Method)
		if method == "*" {
			continue
		}
		if isOpenAPIMethod(method) {
			if route.Metadata == nil {
				return nil, fmt.Errorf("route %s %s has no attached operation metadata", route.Method, route.Path)
			}
			item, _ := paths[path].(map[string]interface{})
			if item == nil {
				item = make(map[string]interface{})
				paths[path] = item
			}
			item[method] = cloneOperationMap(route.Metadata)
			applyRouteRecord(paths, route, path, method)
		}
	}
	for path, rawItem := range paths {
		item, _ := rawItem.(map[string]interface{})
		if operation, ok := item["get"]; ok && shouldGenerateTextVariant(path) {
			textPath := path + ".txt"
			if _, exists := paths[textPath]; !exists {
				paths[textPath] = map[string]interface{}{"get": cloneOperation(operation, "Plain-text response")}
			}
		}
	}
	return paths, nil
}

func applyRouteRecord(paths map[string]interface{}, route RouteRecord, path, method string) {
	item, _ := paths[path].(map[string]interface{})
	operation, _ := item[method].(map[string]interface{})
	if operation == nil {
		return
	}
	if route.OperationID != "" {
		operation["operationId"] = route.OperationID
	}
	if route.Summary != "" {
		operation["summary"] = route.Summary
	}
	if route.Request != nil {
		if request, ok := route.Request.(map[string]interface{}); ok {
			if body, exists := request["body"]; exists {
				if body == nil {
					delete(operation, "requestBody")
				} else {
					operation["requestBody"] = body
				}
			} else if _, isCompositeRequest := request["query"]; isCompositeRequest {
				delete(operation, "requestBody")
			} else {
				operation["requestBody"] = request
			}
		} else {
			operation["requestBody"] = route.Request
		}
	}
	if route.Response != nil {
		operation["responses"] = route.Response
	}
	if route.Auth == "none" {
		delete(operation, "security")
	} else {
		operation["security"] = []interface{}{map[string]interface{}{"BearerAuth": []string{}}}
	}
	if !route.Listed {
		operation["x-listed"] = false
	} else {
		delete(operation, "x-listed")
	}
}

// SupersetSpec returns every documented public API route for the build snapshot.
func SupersetSpec(version string) (map[string]interface{}, error) {
	return Spec(version, nil)
}

// ServedSpec filters the embedded route superset to mounted, listed operations.
func ServedSpec(version, origin string, router chi.Routes) (map[string]interface{}, error) {
	return ServedSpecWithMountCondition(version, origin, router, nil)
}

// ServedSpecWithMountCondition filters optional operations against the current
// configuration in addition to checking the registered router.
func ServedSpecWithMountCondition(version, origin string, router chi.Routes, conditionEnabled func(string) bool) (map[string]interface{}, error) {
	contents, err := snapshotFS.ReadFile("openapi.json")
	if err != nil {
		return nil, fmt.Errorf("read embedded OpenAPI snapshot: %w", err)
	}
	return ServedSpecFromSnapshotWithMountCondition(contents, version, origin, router, conditionEnabled)
}

// ServedSpecForLanguage returns the mounted OpenAPI document in the requested language.
func ServedSpecForLanguage(version, origin string, router chi.Routes, conditionEnabled func(string) bool, lang string) (map[string]interface{}, error) {
	specification, err := ServedSpecWithMountCondition(version, origin, router, conditionEnabled)
	if err != nil {
		return nil, err
	}
	return LocalizeSpec(specification, lang), nil
}

// ServedSpecFromSnapshot filters one OpenAPI superset snapshot for a request.
func ServedSpecFromSnapshot(contents []byte, version, origin string, router chi.Routes) (map[string]interface{}, error) {
	return ServedSpecFromSnapshotWithMountCondition(contents, version, origin, router, nil)
}

// ServedSpecFromSnapshotWithMountCondition filters one OpenAPI superset
// snapshot using registered routes and current feature settings.
func ServedSpecFromSnapshotWithMountCondition(contents []byte, version, origin string, router chi.Routes, conditionEnabled func(string) bool) (map[string]interface{}, error) {
	var specification map[string]interface{}
	if err := json.Unmarshal(contents, &specification); err != nil {
		return nil, fmt.Errorf("decode embedded OpenAPI snapshot: %w", err)
	}
	info, _ := specification["info"].(map[string]interface{})
	if info == nil {
		return nil, fmt.Errorf("embedded OpenAPI snapshot has no info object")
	}
	info["version"] = version
	if origin != "" {
		specification["servers"] = []interface{}{map[string]interface{}{"url": strings.TrimRight(origin, "/")}}
	} else {
		delete(specification, "servers")
	}
	mounted, err := mountedOperations(router)
	if err != nil {
		return nil, err
	}
	paths, _ := specification["paths"].(map[string]interface{})
	for path, rawItem := range paths {
		item, _ := rawItem.(map[string]interface{})
		for method, rawOperation := range item {
			operation, _ := rawOperation.(map[string]interface{})
			if operation == nil {
				delete(item, method)
				continue
			}
			condition, hasCondition := operation["x-mounted-when"].(string)
			conditionActive := !hasCondition || conditionEnabled == nil || conditionEnabled(condition)
			if operation["x-listed"] == false || !mounted[path][method] || !conditionActive {
				delete(item, method)
				continue
			}
		}
		if len(item) == 0 {
			delete(paths, path)
		}
	}
	return specification, nil
}

func mountedOperations(router chi.Routes) (map[string]map[string]bool, error) {
	paths, err := generatedPaths([]chi.Routes{router}, map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	mounted := make(map[string]map[string]bool, len(paths))
	for path, rawItem := range paths {
		item, _ := rawItem.(map[string]interface{})
		methods := make(map[string]bool, len(item))
		for method := range item {
			methods[method] = true
		}
		mounted[path] = methods
	}
	return mounted, nil
}

func generatedPaths(routers []chi.Routes, annotations map[string]interface{}) (map[string]interface{}, error) {
	paths := make(map[string]interface{})
	if len(routers) == 1 && routers[0] == nil {
		for path, rawItem := range annotations {
			item, ok := rawItem.(map[string]interface{})
			if !ok || strings.HasPrefix(path, "/debug/") || strings.Contains(path, "/metrics") || path == "/metrics" || strings.HasPrefix(path, "/metrics/") {
				continue
			}
			operations := make(map[string]interface{})
			for method, operation := range item {
				if isOpenAPIMethod(method) {
					operations[method] = operation
				}
			}
			if len(operations) != 0 {
				paths[path] = operations
			}
		}
		for path, rawItem := range paths {
			item, _ := rawItem.(map[string]interface{})
			if operation, ok := item["get"]; ok && shouldGenerateTextVariant(path) {
				if _, exists := paths[path+".txt"]; !exists {
					paths[path+".txt"] = map[string]interface{}{"get": cloneOperation(operation, "Plain-text response")}
				}
			}
		}
		return paths, nil
	}
	for _, router := range routers {
		for _, mounted := range router.Routes() {
			if mounted.Pattern != api.APIBasePath()+"/*" || mounted.SubRoutes == nil {
				continue
			}
			for _, child := range mounted.SubRoutes.Routes() {
				if child.Pattern == "/" && child.Handlers[http.MethodGet] != nil {
					addGeneratedOperation(paths, annotations, api.APIBasePath(), "get")
				}
			}
		}
		if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if !isDocumentedAPIPath(route) || route == api.APIBasePath()+"/" {
				return nil
			}
			route = strings.ReplaceAll(route, "*", "{path}")
			method = strings.ToLower(method)
			if method == "*" {
				if documented, ok := annotations[route].(map[string]interface{}); ok {
					for documentedMethod := range documented {
						if isOpenAPIMethod(documentedMethod) {
							addGeneratedOperation(paths, annotations, route, documentedMethod)
						}
					}
					return nil
				}
				addGeneratedOperation(paths, annotations, route, "get")
				return nil
			}
			if documented, ok := annotations[route].(map[string]interface{}); ok {
				if _, exists := documented[method]; !exists {
					return nil
				}
			}
			if isOpenAPIMethod(method) {
				addGeneratedOperation(paths, annotations, route, method)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for path, rawItem := range paths {
		item, _ := rawItem.(map[string]interface{})
		if operation, ok := item["get"]; ok && shouldGenerateTextVariant(path) {
			textPath := path + ".txt"
			if _, exists := paths[textPath]; !exists {
				paths[textPath] = map[string]interface{}{"get": cloneOperation(operation, "Plain-text response")}
			}
		}
	}
	return paths, nil
}

func isDocumentedAPIPath(route string) bool {
	return strings.HasPrefix(route, "/api/") || route == "/mcp"
}

func shouldGenerateTextVariant(path string) bool {
	return strings.HasPrefix(path, "/api/") && path != api.APIBasePath() && path != "/api/healthz" &&
		!strings.Contains(path, "/metrics") && !strings.Contains(path, "/cli/binaries/") && !strings.HasSuffix(path, ".txt")
}

func addGeneratedOperation(paths, annotations map[string]interface{}, path, method string) {
	item, _ := paths[path].(map[string]interface{})
	if item == nil {
		item = make(map[string]interface{})
		paths[path] = item
	}
	if _, exists := item[method]; exists {
		return
	}
	if annotated, ok := annotations[path].(map[string]interface{}); ok {
		if operation, exists := annotated[method]; exists {
			item[method] = operation
			return
		}
	}
	errorResponse := func(description string) map[string]interface{} {
		return map[string]interface{}{
			"description": description,
			"content": map[string]interface{}{
				"application/json": map[string]interface{}{
					"schema": map[string]interface{}{"$ref": "#/components/schemas/Error"},
				},
			},
		}
	}
	operation := map[string]interface{}{
		"summary": "API operation",
		"responses": map[string]interface{}{
			"200": map[string]interface{}{
				"description": "API response",
				"content": map[string]interface{}{
					"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object"}},
					"text/plain":       map[string]interface{}{"schema": map[string]interface{}{"type": "string"}},
				},
			},
			"401": errorResponse("Authentication required"),
			"404": errorResponse("Resource not found"),
			"500": errorResponse("Internal error"),
		},
		"operationId": makeOperationID(method, path),
	}
	if strings.Contains(path, "{path}") {
		operation["parameters"] = []interface{}{map[string]interface{}{"name": "path", "in": "path", "required": true, "schema": map[string]interface{}{"type": "string"}}}
	}
	item[method] = operation
}

func cloneOperation(operation interface{}, summary string) map[string]interface{} {
	cloned := make(map[string]interface{})
	if source, ok := operation.(map[string]interface{}); ok {
		cloned = cloneOperationMap(source)
		if operationID, exists := source["operationId"]; exists {
			cloned["operationId"] = fmt.Sprint(operationID) + "Text"
		}
	}
	cloned["summary"] = summary
	cloned["responses"] = map[string]interface{}{"200": map[string]interface{}{"description": summary, "content": map[string]interface{}{"text/plain": map[string]interface{}{"schema": map[string]interface{}{"type": "string"}}}}}
	return cloned
}

func isOpenAPIMethod(method string) bool {
	switch method {
	case "get", "post", "put", "patch", "delete", "head", "options", "trace":
		return true
	default:
		return false
	}
}

func requiresBearer(method, path string) bool {
	path = strings.TrimSuffix(path, ".txt")
	if strings.HasSuffix(path, "/server/preferences/tokens/primary") {
		return method != "post"
	}
	if strings.Contains(path, "/server/preferences/tokens/primary") {
		return true
	}
	if strings.Contains(path, "/server/preferences/tokens/{id}") || strings.HasSuffix(path, "/server/preferences/tokens") || strings.Contains(path, "/server/mcp") || strings.HasSuffix(path, "/server/auth/check") || path == "/api/mcp" || path == "/mcp" {
		return true
	}
	return strings.Contains(path, "/metrics") || strings.Contains(path, "/debug/")
}

func linkedTokenRequestBody(create bool) map[string]interface{} {
	properties := map[string]interface{}{
		"name":       map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 64},
		"scope":      map[string]interface{}{"type": "string", "enum": []string{"read", "read-write"}, "default": "read-write"},
		"expires":    map[string]interface{}{"type": "string", "enum": []string{"never", "7d", "30d", "90d", "1y"}, "default": "never"},
		"expires_on": map[string]interface{}{"type": "string", "format": "date", "description": "UTC date, valid through that date"},
	}
	if !create {
		delete(properties, "scope")
	}
	required := []string(nil)
	if create {
		required = []string{"name"}
	}
	return map[string]interface{}{"required": create, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": required, "properties": properties, "additionalProperties": false}}}}
}

func makeOperationID(method, path string) string {
	textResponse := strings.HasSuffix(path, ".txt")
	path = strings.TrimSuffix(path, ".txt")
	parts := strings.FieldsFunc(strings.ToLower(path), func(r rune) bool {
		return r == '/' || r == '{' || r == '}' || r == '-' || r == '.'
	})
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "api" || part == "v1" || part == "server" {
			continue
		}
		filtered = append(filtered, part)
	}
	for index := 1; index < len(filtered); index++ {
		filtered[index] = strings.ToUpper(filtered[index][:1]) + filtered[index][1:]
	}
	if len(filtered) > 0 {
		filtered[0] = strings.ToUpper(filtered[0][:1]) + filtered[0][1:]
	}
	operationID := strings.ToLower(method) + strings.Join(filtered, "")
	if textResponse {
		operationID += "Text"
	}
	return operationID
}
