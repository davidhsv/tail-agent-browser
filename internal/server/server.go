package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/browser"
	"github.com/davidhsv/tail-agent-browser/internal/guide"
	"github.com/davidhsv/tail-agent-browser/internal/security"
	"github.com/davidhsv/tail-agent-browser/internal/supervise"
)

const maxJSONBodyBytes = 1 << 20 // 1 MiB

// Options configures a Server instance.
type Options struct {
	Browser      browser.Browser
	Auth         *security.Authenticator
	Allowlist    *security.Allowlist
	Confirmer    security.Confirmer
	Logger       supervise.Logger
	GuideParams  guide.Params
	OnDetach     func()
	Persistent   bool
	Mode         string
	TunnelHealth func() string
}

// Server exposes the authenticated HTTP browser control API.
type Server struct {
	browser      browser.Browser
	auth         *security.Authenticator
	allowlist    *security.Allowlist
	confirmer    security.Confirmer
	logger       supervise.Logger
	onDetach     func()
	persistent   bool
	mode         string
	tunnelHealth func() string

	guideMu     sync.RWMutex
	guideParams guide.Params

	cmdMu      sync.Mutex
	detached   atomic.Bool
	currentURL string

	detachOnce sync.Once

	srvMu   sync.Mutex
	httpSrv *http.Server
	errCh   chan error

	handler http.Handler
}

// New creates a new Server with the provided options.
func New(opts Options) *Server {
	mode := strings.TrimSpace(opts.Mode)
	if mode == "" {
		mode = strings.TrimSpace(opts.GuideParams.Mode)
	}
	s := &Server{
		browser:      opts.Browser,
		auth:         opts.Auth,
		allowlist:    opts.Allowlist,
		confirmer:    opts.Confirmer,
		logger:       opts.Logger,
		guideParams:  opts.GuideParams,
		onDetach:     opts.OnDetach,
		persistent:   opts.Persistent,
		mode:         mode,
		tunnelHealth: opts.TunnelHealth,
		errCh:        make(chan error, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /guide", s.handleGuide)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /state", s.handleState)
	mux.HandleFunc("POST /open", s.handleOpen)
	mux.HandleFunc("POST /click", s.handleClick)
	mux.HandleFunc("POST /fill", s.handleFill)
	mux.HandleFunc("POST /press", s.handlePress)
	mux.HandleFunc("POST /select", s.handleSelect)
	mux.HandleFunc("POST /wait", s.handleWait)
	mux.HandleFunc("POST /dialog", s.handleDialog)
	mux.HandleFunc("GET /screenshot", s.handleScreenshot)
	mux.HandleFunc("GET /debug/console", s.handleDebugConsole)
	mux.HandleFunc("GET /debug/network", s.handleDebugNetwork)
	mux.HandleFunc("POST /detach", s.handleDetach)

	var h http.Handler = mux
	if s.auth != nil {
		h = s.auth.Middleware(h)
	}
	h = s.superviseMiddleware(h)
	s.handler = h

	return s
}

// SetGuideParams updates the parameters used to render GET /guide.
// It is safe for concurrent use.
func (s *Server) SetGuideParams(p guide.Params) {
	s.guideMu.Lock()
	s.guideParams = p
	s.guideMu.Unlock()
}

func (s *Server) getGuideParams() guide.Params {
	s.guideMu.RLock()
	p := s.guideParams
	s.guideMu.RUnlock()
	return p
}

// Handler returns the root http.Handler with authentication and supervision middleware applied.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Start binds a TCP listener on addr, starts serving HTTP requests in the background,
// and returns the actual bound address (e.g. "127.0.0.1:54321").
func (s *Server) Start(addr string) (string, error) {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()

	if s.httpSrv != nil {
		return "", errors.New("server already started")
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", addr, err)
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.httpSrv = httpSrv

	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case s.errCh <- err:
			default:
			}
		}
	}()

	return ln.Addr().String(), nil
}

// Shutdown gracefully shuts down the running HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.srvMu.Lock()
	httpSrv := s.httpSrv
	s.srvMu.Unlock()

	if httpSrv == nil {
		return nil
	}
	return httpSrv.Shutdown(ctx)
}

// Err returns a channel that receives unexpected errors from http.Server.Serve.
func (s *Server) Err() <-chan error {
	return s.errCh
}

func (s *Server) isDetached() bool {
	return s.detached.Load()
}

func (s *Server) triggerDetach() {
	s.detachOnce.Do(func() {
		if s.onDetach != nil {
			go s.onDetach()
		}
	})
}

type actionLogMetaKey struct{}

type actionLogMeta struct {
	mu     sync.Mutex
	detail string
	errMsg string
}

func (m *actionLogMeta) setDetail(detail string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.detail = detail
	m.mu.Unlock()
}

func (m *actionLogMeta) setErr(errMsg string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.errMsg = errMsg
	m.mu.Unlock()
}

func (m *actionLogMeta) snapshot() (detail, errMsg string) {
	if m == nil {
		return "", ""
	}
	m.mu.Lock()
	detail = m.detail
	errMsg = m.errMsg
	m.mu.Unlock()
	return detail, errMsg
}

func setLogDetail(r *http.Request, detail string) {
	if meta, ok := r.Context().Value(actionLogMetaKey{}).(*actionLogMeta); ok {
		meta.setDetail(detail)
	}
}

func setLogErr(r *http.Request, errMsg string) {
	if meta, ok := r.Context().Value(actionLogMetaKey{}).(*actionLogMeta); ok {
		meta.setErr(errMsg)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.wroteHeader {
		return
	}
	sr.status = code
	sr.wroteHeader = true
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	return sr.ResponseWriter.Write(p)
}

func (sr *statusRecorder) Flush() {
	if flusher, ok := sr.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (s *Server) superviseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		meta := &actionLogMeta{}
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}

		req := r.WithContext(context.WithValue(r.Context(), actionLogMetaKey{}, meta))
		next.ServeHTTP(rec, req)

		if s.logger == nil {
			return
		}

		detail, errMsg := meta.snapshot()
		if errMsg == "" {
			switch rec.status {
			case http.StatusUnauthorized:
				errMsg = "unauthorized"
			case http.StatusTooManyRequests:
				errMsg = "too many failed authentication attempts"
			}
		}

		s.logger.LogAction(supervise.Event{
			Timestamp: start,
			Method:    r.Method,
			Path:      r.URL.Path,
			Detail:    detail,
			Status:    rec.status,
			Latency:   time.Since(start),
			Err:       errMsg,
		})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to encode JSON response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	setLogErr(r, msg)
	writeJSON(w, status, map[string]string{"error": msg})
}
