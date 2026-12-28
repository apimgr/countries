package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/overlay"
)

func (s *Server) SetTorControlManager(manager *overlay.Manager) {
	s.overlayMu.Lock()
	s.torControlManager = manager
	s.overlayMu.Unlock()
}

func (s *Server) torControlBoundary(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/server/tor/") {
			next.ServeHTTP(w, r)
			return
		}
		if !torControlRouteMethod(r.URL.Path, r.Method) || !torControlPeer(r.RemoteAddr) || !s.validOperatorToken(bearerValue(r)) {
			torControlError(w, http.StatusNotFound, "NOT_FOUND", "Page not found")
			return
		}
		s.handleTorControl(w, r)
	})
}

func torControlRouteMethod(path, method string) bool {
	if path == "/server/tor/status" {
		return method == http.MethodGet
	}
	if path == "/server/tor/validate" || path == "/server/tor/restart" || path == "/server/tor/regenerate" || path == "/server/tor/vanity/start" || path == "/server/tor/vanity/stop" || path == "/server/tor/vanity/apply" || path == "/server/tor/import-keys" {
		return method == http.MethodPost
	}
	return false
}

func torControlPeer(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func internalLoopbackAddress(listener net.Listener) (string, bool) {
	tcp, ok := listener.Addr().(*net.TCPAddr)
	if !ok || tcp.IP == nil || tcp.IP.IsUnspecified() || tcp.IP.IsLoopback() {
		return "", false
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port)), true
}

type torConfirmRequest struct {
	Confirm bool `json:"confirm"`
}

type torVanityStartRequest struct {
	Prefix  string `json:"prefix"`
	Workers int    `json:"workers,omitempty"`
}

type torVanityApplyRequest struct {
	Address string `json:"address,omitempty"`
	Confirm bool   `json:"confirm"`
}

type torImportRequest struct {
	Path    string `json:"path"`
	Confirm bool   `json:"confirm"`
}

func (s *Server) internalListenerHandler(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/server/healthz" && !strings.HasPrefix(r.URL.Path, "/server/tor/") {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func (s *Server) handleTorControl(w http.ResponseWriter, r *http.Request) {
	s.overlayMu.RLock()
	manager := s.torControlManager
	s.overlayMu.RUnlock()
	if manager == nil {
		torControlError(w, http.StatusServiceUnavailable, "SERVER_ERROR", "Tor control is unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	switch r.URL.Path {
	case "/server/tor/status":
		data := manager.ControlStatus()
		data["version"] = s.version
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
	case "/server/tor/validate":
		valid, validationErrors, err := manager.ValidateTor(ctx)
		if err != nil {
			torControlError(w, http.StatusInternalServerError, "SERVER_ERROR", "Tor validation failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"valid": valid, "errors": validationErrors}})
	case "/server/tor/restart":
		address, err := manager.RestartAndWait(ctx)
		if err != nil {
			torControlError(w, http.StatusInternalServerError, "SERVER_ERROR", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"restarted": true, "onion_address": address}})
	case "/server/tor/regenerate":
		var body torConfirmRequest
		if !decodeTorRequest(w, r, &body) {
			return
		}
		if !body.Confirm {
			torControlError(w, http.StatusBadRequest, "VALIDATION_FAILED", "confirm must be true")
			return
		}
		previous, address, err := manager.RegenerateTor(ctx)
		if err != nil {
			torControlError(w, http.StatusInternalServerError, "SERVER_ERROR", "Tor address regeneration failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]string{"onion_address": address, "previous_address": previous}})
	case "/server/tor/vanity/start":
		var body torVanityStartRequest
		if !decodeTorRequest(w, r, &body) {
			return
		}
		state, err := manager.StartVanity(ctx, body.Prefix, body.Workers)
		if err != nil {
			torOperationError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "data": state})
	case "/server/tor/vanity/stop":
		state, err := manager.StopVanity(ctx)
		if err != nil {
			torOperationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": state})
	case "/server/tor/vanity/apply":
		var body torVanityApplyRequest
		if !decodeTorRequest(w, r, &body) {
			return
		}
		if !body.Confirm {
			torControlError(w, http.StatusBadRequest, "VALIDATION_FAILED", "confirm must be true")
			return
		}
		address, err := manager.ApplyVanity(ctx, body.Address)
		if err != nil {
			torOperationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]string{"onion_address": address}})
	case "/server/tor/import-keys":
		var body torImportRequest
		if !decodeTorRequest(w, r, &body) {
			return
		}
		if !body.Confirm || !filepath.IsAbs(body.Path) {
			torControlError(w, http.StatusBadRequest, "VALIDATION_FAILED", "confirm and an absolute path are required")
			return
		}
		address, err := manager.ImportTorKeys(ctx, body.Path)
		if err != nil {
			torOperationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]string{"onion_address": address}})
	}
}

func decodeTorRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	mediaType, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "application/json" {
		torControlError(w, http.StatusBadRequest, "BAD_REQUEST", "Content-Type must be application/json")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		torControlError(w, http.StatusBadRequest, "BAD_REQUEST", "Invalid request body")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		torControlError(w, http.StatusBadRequest, "BAD_REQUEST", "Request body must contain one JSON object")
		return false
	}
	return true
}

func torControlError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": code, "message": message})
}

func torOperationError(w http.ResponseWriter, err error) {
	var operation *overlay.ControlError
	if errors.As(err, &operation) {
		body := map[string]any{"ok": false, "error": operation.Code, "message": operation.Message}
		if operation.Details != nil {
			body["details"] = operation.Details
		}
		writeJSON(w, operation.Status, body)
		return
	}
	torControlError(w, http.StatusInternalServerError, "SERVER_ERROR", "Tor operation failed")
}
