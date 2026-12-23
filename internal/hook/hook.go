// Package hook is the local endpoint an agent's hook command calls. Each session has its
// own token, and one handler answers the calls. It knows nothing about any agent.
package hook

import (
	"context"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/platform"
)

// errNotBuilt is the answer of every method that has no body yet.
var errNotBuilt = errors.New("hook: not available yet")

// Handler answers one hook event of a session with the bytes the hook command prints.
type Handler interface {
	Hook(ctx context.Context, sessionID string, ev agent.HookEvent) ([]byte, error)
}

// Config is what a Server is built from.
type Config struct {
	Layout platform.Layout // Layout.Hook is the endpoint, Layout.Run holds the socket
	Logger *slog.Logger    // nil: logs nowhere
	Clock  clock.Clock     // nil: the real clock
}

// Server serves the hook endpoint.
type Server struct {
	cfg Config
}

// New returns a Server that does not listen yet.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	return &Server{cfg: cfg}
}

// Start listens on the endpoint. It is not available yet.
func (s *Server) Start() error { return errNotBuilt }

// Close stops the server. There is nothing to stop yet.
func (s *Server) Close() error { return nil }

// Issue returns a new token for a session. It is not available yet.
func (s *Server) Issue(sessionID string) (token string, err error) {
	return "", errNotBuilt
}

// Forget drops a session's token. No token is issued yet.
func (s *Server) Forget(sessionID string) {}

// SetHandler sets who answers the calls. No call is accepted yet.
func (s *Server) SetHandler(h Handler) {}
