package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/countries/src/database"
)

const (
	requestHeaderTimeout  = 10 * time.Second
	transferStallTimeout  = 60 * time.Second
	maxTransfersPerClient = 8
)

type httpListenerSpec struct {
	listener net.Listener
	handler  http.Handler
}

type httpServerGeneration struct {
	servers []*http.Server
}

type singleConnListener struct {
	conn     net.Conn
	addr     net.Addr
	accepted chan struct{}
	once     sync.Once
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	accepted := false
	l.once.Do(func() {
		accepted = true
		close(l.accepted)
	})
	if accepted {
		return l.conn, nil
	}
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error   { return nil }
func (l *singleConnListener) Addr() net.Addr { return l.addr }

func (s *Server) newHTTPServer(handler http.Handler) *http.Server {
	idleTimeout, err := time.ParseDuration(s.config.Limit.IdleTimeout)
	if err != nil || idleTimeout <= 0 {
		idleTimeout = 120 * time.Second
	}
	return &http.Server{Handler: handler, ReadHeaderTimeout: requestHeaderTimeout, IdleTimeout: idleTimeout}
}

func (s *Server) installHTTPServerGeneration(specs []httpListenerSpec, servers []*http.Server) {
	s.httpServerMu.Lock()
	s.httpListenerSpecs = append([]httpListenerSpec(nil), specs...)
	s.httpServers = &httpServerGeneration{servers: append([]*http.Server(nil), servers...)}
	s.httpServerMu.Unlock()
}

func (s *Server) currentHTTPServer(index int) *http.Server {
	s.httpServerMu.Lock()
	defer s.httpServerMu.Unlock()
	if s.httpServers == nil || index < 0 || index >= len(s.httpServers.servers) {
		return nil
	}
	return s.httpServers.servers[index]
}

func (s *Server) currentHTTPServers() []*http.Server {
	s.httpServerMu.Lock()
	defer s.httpServerMu.Unlock()
	if s.httpServers == nil {
		return nil
	}
	return append([]*http.Server(nil), s.httpServers.servers...)
}

func (s *Server) clearHTTPServerGeneration() {
	s.httpServerMu.Lock()
	s.httpListenerSpecs = nil
	s.httpServers = nil
	s.httpServerMu.Unlock()
}

func (s *Server) replaceHTTPServerGeneration() {
	s.httpServerMu.Lock()
	if len(s.httpListenerSpecs) == 0 {
		s.httpServerMu.Unlock()
		return
	}
	servers := make([]*http.Server, 0, len(s.httpListenerSpecs))
	for _, spec := range s.httpListenerSpecs {
		servers = append(servers, s.newHTTPServer(spec.handler))
	}
	previous := s.httpServers
	s.httpServers = &httpServerGeneration{servers: servers}
	s.httpServerMu.Unlock()
	go previous.shutdown()
}

func (g *httpServerGeneration) shutdown() {
	if g == nil {
		return
	}
	for _, server := range g.servers {
		_ = server.Shutdown(context.Background())
	}
}

func (s *Server) serveAcceptedConnection(server *http.Server, conn net.Conn, addr net.Addr) {
	listener := &singleConnListener{conn: conn, addr: addr, accepted: make(chan struct{})}
	_ = server.Serve(listener)
	select {
	case <-listener.accepted:
	default:
		_ = conn.Close()
	}
}

func (s *Server) serveListener(ctx context.Context, index int, listener net.Listener, errChan chan<- error) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case errChan <- err:
			case <-ctx.Done():
			}
			return
		}
		server := s.currentHTTPServer(index)
		if server == nil {
			_ = conn.Close()
			continue
		}
		go s.serveAcceptedConnection(server, conn, listener.Addr())
	}
}

func (s *Server) requestLimitsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit, ok := parseLogSize(s.config.Limit.MaxBodySize)
		if !ok || limit <= 0 {
			limit = 10 * 1024 * 1024
		}
		maxActive := s.config.Limit.MaxActiveRequests
		if maxActive < 1 {
			maxActive = 32
		}
		s.activeRequestMu.Lock()
		if s.activeRequests >= maxActive {
			s.activeRequestMu.Unlock()
			w.Header().Set("Retry-After", "1")
			s.errorResponse(w, r, "Server is busy; retry shortly", http.StatusServiceUnavailable)
			return
		}
		s.activeRequests++
		s.activeRequestMu.Unlock()
		defer func() {
			s.activeRequestMu.Lock()
			s.activeRequests--
			s.activeRequestMu.Unlock()
		}()
		if r.ContentLength > limit {
			s.errorResponse(w, r, "Request body exceeds the configured limit", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestDeadlineMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCLIBinaryDownloadPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		readTimeout, readErr := time.ParseDuration(s.config.Limit.ReadTimeout)
		writeTimeout, writeErr := time.ParseDuration(s.config.Limit.WriteTimeout)
		controller := http.NewResponseController(w)
		if readErr == nil && readTimeout > 0 {
			_ = controller.SetReadDeadline(time.Now().Add(readTimeout))
		}
		if writeErr == nil && writeTimeout > 0 {
			_ = controller.SetWriteDeadline(time.Now().Add(writeTimeout))
		}
		next.ServeHTTP(w, r)
	})
}

func isCLIBinaryDownloadPath(path string) bool {
	return strings.HasSuffix(path, "/cli/binaries/") || strings.Contains(path, "/cli/binaries/")
}

func (s *Server) downloadTransferMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowlisted(r.Context()) {
			key := s.transferClientKey(r)
			s.transferMu.Lock()
			if s.transfersByClient == nil {
				s.transfersByClient = make(map[string]int)
			}
			if s.transfersByClient[key] >= maxTransfersPerClient {
				s.transferMu.Unlock()
				w.Header().Set("Retry-After", "1")
				s.errorResponse(w, r, "Too many concurrent transfers; retry shortly", http.StatusTooManyRequests)
				return
			}
			s.transfersByClient[key]++
			s.transferMu.Unlock()
			defer func() {
				s.transferMu.Lock()
				s.transfersByClient[key]--
				if s.transfersByClient[key] == 0 {
					delete(s.transfersByClient, key)
				}
				s.transferMu.Unlock()
			}()
		}
		next.ServeHTTP(&stallDeadlineWriter{ResponseWriter: w, timeout: transferStallTimeout}, r)
	})
}

func (s *Server) transferClientKey(r *http.Request) string {
	token := bearerValue(r)
	if token != "" {
		if s.validOperatorToken(token) {
			digest := sha256.Sum256([]byte(token))
			return "operator:" + hex.EncodeToString(digest[:])
		}
		if identity, err := database.CheckOwnerToken(r.Context(), s.db, token, time.Now()); err == nil {
			return "owner:" + identity.OwnerID
		}
	}
	return "ip:" + requestClientIP(r.RemoteAddr)
}

type stallDeadlineWriter struct {
	http.ResponseWriter
	timeout time.Duration
}

func (w *stallDeadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *stallDeadlineWriter) Write(data []byte) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(w.timeout))
	return w.ResponseWriter.Write(data)
}
