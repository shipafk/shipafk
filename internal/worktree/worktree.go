// Package worktree gives a session its own folder and branch (F-17), prepares it and
// watches for files that two sessions both change. Only internal/git starts git.
package worktree

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
)

const serverError = -32000

var errUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Project is what a worktree needs to know of its project.
type Project struct {
	ID            string
	Dir           string // the main checkout
	DefaultBranch string
	Settings      project.Settings // setup, shell and worktree_include
}

// Tree is the worktree of one session, in the folder worktrees/<project_id>/<slug>.
type Tree struct {
	Dir, Branch, BaseBranch, BaseCommit string
}

// Config configures the service. Git and DataDir are required.
type Config struct {
	DB      *sql.DB     // the projects
	Git     *git.Runner // with hooks off
	Clock   clock.Clock // nil: the real clock
	Logger  *slog.Logger
	DataDir string // the worktrees are below it
}

// Service creates, prepares and removes worktrees.
type Service struct {
	cfg Config
	log *slog.Logger
}

// New returns the service. It does not start git.
func New(cfg Config) (*Service, error) {
	if cfg.Git == nil || cfg.DataDir == "" {
		return nil, errors.New("worktree: Git and DataDir are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: cfg.Logger}, nil
}

// Create adds a worktree with a new branch for a session, starting at base; "" is the
// default branch.
func (s *Service) Create(ctx context.Context, p Project, sessionID, name, base string) (Tree, error) {
	return Tree{}, errUnavailable
}

// Changed returns the files changed since the merge base, uncommitted ones included.
func (s *Service) Changed(ctx context.Context, t Tree) ([]string, error) {
	return nil, errUnavailable
}

// Unlanded returns the subjects of the commits that are not on the default branch.
func (s *Service) Unlanded(ctx context.Context, p Project, t Tree) ([]string, error) {
	return nil, errUnavailable
}

// Remove removes a worktree. Without force, work that has not landed refuses it.
func (s *Service) Remove(ctx context.Context, p Project, t Tree, force bool) error {
	return errUnavailable
}
