package graphql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/countries"
	graphqlgo "github.com/graph-gophers/graphql-go"
)

const maxRequestBytes = 1 << 20

type request struct {
	Query         string                 `json:"query"`
	OperationName string                 `json:"operationName"`
	Variables     map[string]interface{} `json:"variables"`
}

type Handler struct {
	schemas  map[string]*graphqlgo.Schema
	resolver *queryResolver
}

// APIReader supplies the public health payload for the health query field.
type APIReader func(context.Context, *http.Request, string) (json.RawMessage, error)

// APIError carries a REST error code and status through GraphQL resolver execution.
type APIError struct {
	Code    string `json:"code"`
	Status  int    `json:"status"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	data, _ := json.Marshal(e)
	return "REST_API_ERROR:" + base64.RawURLEncoding.EncodeToString(data)
}

func parseAPIError(message string) (*APIError, bool) {
	const prefix = "REST_API_ERROR:"
	if !strings.HasPrefix(message, prefix) {
		return nil, false
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(message, prefix))
	if err != nil {
		return nil, false
	}
	var value APIError
	if err := json.Unmarshal(data, &value); err != nil || value.Code == "" || value.Status < 100 || value.Status > 599 {
		return nil, false
	}
	return &value, true
}

type requestContextKey struct{}

func NewHandler(service *countries.Service, version string, routeSets ...[]RouteMetadata) (*Handler, error) {
	resolver := &queryResolver{service: service, version: version}
	var routes []RouteMetadata
	if len(routeSets) > 0 {
		routes = routeSets[0]
	}
	schemas := make(map[string]*graphqlgo.Schema, len(i18n.Languages()))
	for _, lang := range i18n.Languages() {
		sdl, err := SchemaSDLForRoutes(lang, routes)
		if err != nil {
			return nil, err
		}
		schema, err := graphqlgo.ParseSchema(sdl, resolver, graphqlgo.UseStringDescriptions())
		if err != nil {
			return nil, err
		}
		schemas[lang] = schema
	}
	return &Handler{schemas: schemas, resolver: resolver}, nil
}

// SetAPIReader wires the health query to the server's mounted API router.
func (h *Handler) SetAPIReader(reader APIReader) {
	h.resolver.reader = reader
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.ServeHTTPForLanguage(w, r, "en")
}

// ServeHTTPForLanguage executes a request against the schema localized for lang.
func (h *Handler) ServeHTTPForLanguage(w http.ResponseWriter, r *http.Request, lang string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method != http.MethodPost && r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead+", "+http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed")
		return
	}
	var input request
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		query := r.URL.Query()
		input.Query = query.Get("query")
		input.OperationName = query.Get("operationName")
		if rawVariables := query.Get("variables"); rawVariables != "" {
			if err := json.Unmarshal([]byte(rawVariables), &input.Variables); err != nil {
				writeError(w, http.StatusBadRequest, "BAD_REQUEST", "Invalid GraphQL variables")
				return
			}
		}
	} else {
		if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			writeError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json")
			return
		}
		defer func() {
			if err := r.Body.Close(); err != nil {
				log.Printf("close GraphQL request body: %v", err)
			}
		}()
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err := decoder.Decode(&input); err != nil {
			var maxBytesError *http.MaxBytesError
			if errors.As(err, &maxBytesError) {
				writeError(w, http.StatusRequestEntityTooLarge, "CONTENT_TOO_LARGE", "Request body exceeds the maximum allowed size")
				return
			}
			status := http.StatusBadRequest
			if err == io.EOF {
				writeError(w, status, "BAD_REQUEST", "A GraphQL request body is required")
				return
			}
			writeError(w, status, "BAD_REQUEST", "Invalid GraphQL request body")
			return
		}
		var extra interface{}
		if err := decoder.Decode(&extra); err != io.EOF {
			writeError(w, http.StatusBadRequest, "BAD_REQUEST", "Invalid GraphQL request body")
			return
		}
	}
	if strings.TrimSpace(input.Query) == "" {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			writeGraphQLQueryRequired(w)
			return
		}
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "A GraphQL query is required")
		return
	}
	if len(input.Query) > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "CONTENT_TOO_LARGE", "GraphQL query exceeds the request limit")
		return
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && len(r.URL.RawQuery) > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "CONTENT_TOO_LARGE", "GraphQL query exceeds the request limit")
		return
	}
	if graphqlQueryIsPublic(input.Query) {
		w.Header().Set("Cache-Control", "public, max-age=30")
	}
	ctx := context.WithValue(r.Context(), requestContextKey{}, r)
	schema := h.schemas[lang]
	if schema == nil {
		schema = h.schemas["en"]
	}
	result := schema.Exec(ctx, input.Query, input.OperationName, input.Variables)
	if len(result.Errors) > 0 {
		if len(result.Data) == 0 {
			result.Data = json.RawMessage("null")
		}
		for _, queryError := range result.Errors {
			if queryError.Extensions == nil {
				queryError.Extensions = make(map[string]interface{})
			}
			if apiError, ok := parseAPIError(queryError.Message); ok {
				queryError.Message = apiError.Message
				queryError.Extensions["code"] = apiError.Code
				queryError.Extensions["status"] = apiError.Status
				continue
			}
			if _, exists := queryError.Extensions["code"]; !exists {
				queryError.Extensions["code"] = "GRAPHQL_EXECUTION_ERROR"
			}
			if _, exists := queryError.Extensions["status"]; !exists {
				queryError.Extensions["status"] = http.StatusInternalServerError
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func graphqlQueryIsPublic(query string) bool {
	privateFields := map[string]struct{}{"health": {}, "get": {}, "autodiscover": {}, "homepage": {}, "about": {}, "help": {}, "helpMcp": {}, "terms": {}, "security": {}, "securityPolicy": {}, "securityThanks": {}, "dpo": {}}
	for index := 0; index < len(query); {
		current := query[index]
		if current == '#' {
			for index < len(query) && query[index] != '\n' {
				index++
			}
			continue
		}
		if current == '"' {
			index++
			for index < len(query) {
				if query[index] == '\\' {
					index += 2
					continue
				}
				if query[index] == '"' {
					index++
					break
				}
				index++
			}
			continue
		}
		if current == '_' || current >= 'A' && current <= 'Z' || current >= 'a' && current <= 'z' {
			start := index
			for index < len(query) {
				char := query[index]
				if char != '_' && !(char >= 'A' && char <= 'Z') && !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') {
					break
				}
				index++
			}
			if _, private := privateFields[query[start:index]]; private {
				return false
			}
			continue
		}
		index++
	}
	return true
}

func writeGraphQLQueryRequired(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/graphql-response+json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	body := `{"errors":[{"message":"Missing required query parameter: query","extensions":{"code":"VALIDATION_FAILED","status":422}}]}` + "\n"
	if _, err := io.WriteString(w, body); err != nil {
		log.Printf("write GraphQL missing-query response: %v", err)
	}
}

func requestFromContext(ctx context.Context) *http.Request {
	request, _ := ctx.Value(requestContextKey{}).(*http.Request)
	return request
}

func writeJSON(w http.ResponseWriter, status int, value interface{}) {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		log.Printf("marshal GraphQL JSON response: %v", err)
		http.Error(w, "Unable to encode GraphQL response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(append(body, '\n')); err != nil {
		log.Printf("write GraphQL JSON response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]interface{}{
		"ok": false, "error": code, "message": message,
	})
}
