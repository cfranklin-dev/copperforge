package sandbox

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
)

// Backend does a runner's work. Docker implements it. Since issue #128 the
// runner only builds the coppersmith node agent (issue #126); List,
// Remove and ReapTunnels remove the sandboxes and tunnels earlier versions
// left behind.
type Backend interface {
	List(ctx context.Context) ([]Info, error)
	Remove(ctx context.Context, id string) error
	ReapTunnels(ctx context.Context) (int, error)
	BuildAgent(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error)
}

// ErrorHeader marks a reply the runner wrote itself, with the error code:
// "busy", "invalid".
const ErrorHeader = "X-Runner-Error"

// ServerOptions configures a runner.
type ServerOptions struct {
	Token     string
	MaxBuilds int // concurrent agent builds
	Log       *slog.Logger
}

// Server is the runner's HTTP API. Every route except /healthz needs the
// token in TokenHeader.
type Server struct {
	b    Backend
	opts ServerOptions
	mux  *http.ServeMux

	mu      sync.Mutex
	running int // builds in progress
}

// NewServer returns a runner API over b.
func NewServer(b Backend, opts ServerOptions) (*Server, error) {
	if len(opts.Token) < MinTokenLen {
		return nil, fmt.Errorf("the runner token must be at least %d characters", MinTokenLen)
	}
	if opts.MaxBuilds < 1 {
		opts.MaxBuilds = 2
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{b: b, opts: opts, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	s.mux.HandleFunc("POST /v1/builds/coppersmith", s.auth(s.handleBuildAgent))
	return s, nil
}

// Handler returns the API handler.
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	want := []byte(s.opts.Token)
	return func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get(TokenHeader))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeError(w, http.StatusUnauthorized, "", "missing or wrong runner token")
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	if code == "" {
		code = "error"
	}
	w.Header().Set(ErrorHeader, code)
	writeJSON(w, status, apiError{Error: msg, Code: code})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrBusy):
		writeError(w, http.StatusServiceUnavailable, "busy", err.Error())
	case r.Context().Err() != nil:
		// The caller went away; nobody reads the reply.
	default:
		s.opts.Log.Warn("runner request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusBadGateway, "", err.Error())
	}
}

// acquire takes a build slot.
func (s *Server) acquire() (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running >= s.opts.MaxBuilds {
		return nil, ErrBusy
	}
	s.running++
	return func() {
		s.mu.Lock()
		s.running--
		s.mu.Unlock()
	}, nil
}

func short(id string) string { return id[:min(12, len(id))] }

// RemoveLeftovers removes every container of this runner instance:
// sandboxes and Cloudflare tunnels from before issue #128 (dev sandboxes
// were never idle-stopped, so their published ports and tunnels would stay
// live) and builds a crash interrupted. Run it once at start.
func (s *Server) RemoveLeftovers(ctx context.Context) int {
	n := 0
	list, err := s.b.List(ctx)
	if err != nil {
		s.opts.Log.Warn("list leftover sandboxes", "err", err)
	}
	for _, info := range list {
		if err := s.b.Remove(ctx, info.ID); err != nil && !errors.Is(err, ErrNotFound) {
			s.opts.Log.Warn("remove leftover sandbox", "id", short(info.ID), "err", err)
			continue
		}
		n++
	}
	// Remove takes a sandbox's tunnels with it; this catches orphans.
	t, err := s.b.ReapTunnels(ctx)
	if err != nil {
		s.opts.Log.Warn("remove leftover tunnels", "err", err)
	}
	return n + t
}
