package server

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

type headRouter struct {
	chi.Router
}

func withHeadRoutes(router chi.Router) chi.Router {
	return headRouter{Router: router}
}

func (router headRouter) Get(pattern string, handler http.HandlerFunc) {
	router.Router.Get(pattern, handler)
	router.Router.Head(pattern, handler)
}

func (router headRouter) Route(pattern string, fn func(chi.Router)) chi.Router {
	return withHeadRoutes(router.Router.Route(pattern, func(child chi.Router) {
		fn(withHeadRoutes(child))
	}))
}

func (router headRouter) Group(fn func(chi.Router)) chi.Router {
	return withHeadRoutes(router.Router.Group(func(child chi.Router) {
		fn(withHeadRoutes(child))
	}))
}

func (router headRouter) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return withHeadRoutes(router.Router.With(middlewares...))
}

func headResponseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		writer := &headResponseWriter{ResponseWriter: w}
		next.ServeHTTP(writer, r)
		writer.finish()
	})
}

type headResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	statusCode  int
	bodyLength  int
}

func (w *headResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = status
}

func (w *headResponseWriter) Write(body []byte) (int, error) {
	if len(body) > 0 && w.Header().Get("Content-Type") == "" {
		probe := body
		if len(probe) > 512 {
			probe = probe[:512]
		}
		w.Header().Set("Content-Type", http.DetectContentType(probe))
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	w.bodyLength += len(body)
	return len(body), nil
}

func (w *headResponseWriter) finish() {
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
	}
	w.Header().Del("Set-Cookie")
	w.Header().Del("Clear-Site-Data")
	statusCanHaveBody := w.statusCode >= 200 && w.statusCode != http.StatusNoContent && w.statusCode != http.StatusNotModified
	if statusCanHaveBody && w.Header().Get("Content-Length") == "" && w.Header().Get("Transfer-Encoding") == "" {
		w.Header().Set("Content-Length", strconv.Itoa(w.bodyLength))
	}
	w.ResponseWriter.WriteHeader(w.statusCode)
}

func (w *headResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
