// Package env shows and changes the env files of a project's main checkout. A value leaves
// this package only through a reveal and as input of the masker; it is never logged and
// never put in an error or an audit entry.
package env

import (
	"database/sql"
	"errors"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
	"github.com/shipafk/shipafk/internal/worktree"
)

// errNotBuilt is the answer of everything that has no body.
var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Config is what the service works with.
type Config struct {
	DB       *sql.DB // projects, sessions and env_history
	Clock    clock.Clock
	IDs      *id.Generator
	Logger   *slog.Logger // nil: log nowhere
	Features *feature.Set
	Vault    *vault.Vault // seals the earlier versions
	Audit    audit.Recorder
	Git      *gitops.Service // says whether git tracks a file
	// Worktrees returns the worktree service, nil when there is none. It starts after this
	// service, so it is looked up when it is needed.
	Worktrees func() *worktree.Service
	// Project returns the folder of a project's main checkout, where the project file is.
	Project gitops.ProjectLookup
}

// Service serves env.* and names the values the masker hides.
type Service struct {
	cfg Config
	log *slog.Logger

	locks *sync.Map // one change of a file at a time (write.go)
	cache *sync.Map // the values of a project's env files (read.go)
}

// New returns the service. It reads no file.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Features == nil || cfg.Vault == nil ||
		cfg.Audit == nil || cfg.Git == nil || cfg.Worktrees == nil || cfg.Project == nil {
		return nil, errors.New("env: DB, Clock, IDs, Features, Vault, Audit, Git, Worktrees and Project are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: log, locks: &sync.Map{}, cache: &sync.Map{}}, nil
}
