// Package github shows the pull requests and workflow runs of a project through the GitHub
// command line with the member's own sign-in, lands by pull request (F-20) and serves
// github.pr.* and github.runs.*.
package github

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Project is what the service needs to know of a project, as the server stores it.
type Project struct {
	ID            string
	Dir           string // the main checkout
	RemoteURL     string // empty without a remote
	DefaultBranch string
	Landing       string // the landing mode
	Archived      bool
}

// ProjectLookup reads one project.
type ProjectLookup func(ctx context.Context, projectID string) (Project, error)

// Sessions reads sessions: *session.Service implements it.
type Sessions interface {
	Get(ctx context.Context, id string) (session.Session, error)
}

// Config configures the service. Projects, Env and Notifier are required.
type Config struct {
	DB       *sql.DB
	Git      *gitops.Service
	Landing  *landing.Service
	Sessions Sessions
	Projects ProjectLookup
	// Env is the GitHub environment of a member, and nothing for a member who has not
	// connected GitHub.
	Env      gitops.EnvProvider
	Clock    clock.Clock  // nil: the real clock
	Logger   *slog.Logger // nil: logs nowhere
	Notifier rpc.Notifier
	Features *feature.Set   // nil: every switch is off
	Masker   *redact.Masker // nil: a masker of its own
	Devices  func() int     // how many devices are connected; nil: none
}

// Service is the GitHub service.
type Service struct {
	cfg Config
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.Projects == nil || cfg.Env == nil || cfg.Notifier == nil {
		return nil, errors.New("github: Projects, Env and Notifier are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Masker == nil {
		cfg.Masker = redact.New()
	}
	return &Service{cfg: cfg}, nil
}
