// Package approval holds an agent's permission requests until the session's member answers
// them (F-15), and serves approval.decide. No path here allows without a stored decision.
package approval

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

// behaviorTerminal is the decision that leaves the question to the agent's own prompt.
const behaviorTerminal = "terminal"

var errUnavailable = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Config configures the service. DB, Notifier and Audit are required.
type Config struct {
	DB       *sql.DB
	Clock    clock.Clock   // nil: the real clock
	IDs      *id.Generator // nil: a generator on Clock
	Logger   *slog.Logger  // nil: logs nowhere
	Notifier rpc.Notifier
	Features *feature.Set // nil: every switch is off
	Audit    audit.Recorder
	Masker   *redact.Masker // nil: a masker of its own
}

// Service is the approval service.
type Service struct {
	cfg Config
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Notifier == nil || cfg.Audit == nil {
		return nil, errors.New("approval: DB, Notifier and Audit are required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.IDs == nil {
		cfg.IDs = id.NewGenerator(cfg.Clock.Now)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Masker == nil {
		cfg.Masker = redact.New()
	}
	return &Service{cfg: cfg}, nil
}

// Register registers approval.decide on r behind the sessions switch, and the approval_id
// scope resolver: an approval belongs to the project and the session that asked for it.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("approval_id", s.resolve)
	r.Register("approval.decide", s.cfg.Features.Wrap(feature.Sessions, s.handleDecide))
}

func (s *Service) resolve(ctx context.Context, approvalID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT s.project_id, s.id FROM approvals a
		JOIN sessions s ON s.id = a.session_id WHERE a.id = ?`, approvalID).Scan(&t.ProjectID, &t.SessionID)
	return t, err
}

func (s *Service) handleDecide(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// Ask holds req of the session sess until it is answered. Holding is not available yet, so
// the agent is told to ask in its terminal.
func (s *Service) Ask(ctx context.Context, sess session.Session, req agent.ApprovalRequest) (agent.Decision, error) {
	return agent.Decision{Behavior: behaviorTerminal}, errUnavailable
}

// Withdraw ends the pending requests of a session. No request is held yet, so there is none
// to end.
func (s *Service) Withdraw(ctx context.Context, sessionID, reason string) {}

// Close releases every waiting request. None waits yet.
func (s *Service) Close() error { return nil }
