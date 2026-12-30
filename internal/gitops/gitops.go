// Package gitops serves git.* and member.profile.* (F-18): the everyday git actions on a
// project's main checkout or a session's worktree, with the calling member's own identity
// and sign-in. Only internal/git starts git. No path in this package can force-push.
package gitops

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

const serverError = -32000

// rootMain is the root that names the project's main checkout.
const rootMain = "main"

var (
	errNotFound    = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This checkout does not exist."}
	errUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}
)

// Root is one checkout of a project.
type Root struct {
	ProjectID, Dir string
	Main           bool // Dir is the main checkout
}

// ProjectLookup returns the folder of a project's main checkout. An unknown project is an
// error that wraps sql.ErrNoRows.
type ProjectLookup func(ctx context.Context, projectID string) (string, error)

// EnvProvider returns the variables of the member's GitHub integration, and none when the
// member has not connected GitHub.
type EnvProvider func(ctx context.Context, memberID string) (map[string]string, error)

// Config configures the service. Every field but Logger, Trash and Changes is required.
type Config struct {
	DB       *sql.DB
	Git      git.Options // the base of every runner of this package
	Clock    clock.Clock
	IDs      *id.Generator
	Jobs     *job.Registry // fetch, pull and push
	Logger   *slog.Logger
	Project  ProjectLookup
	Env      EnvProvider
	Notifier rpc.Notifier // member.updated

	// Trash moves one untracked entry of a checkout to the trash, as fs.delete does. While
	// it is nil, discarding an untracked file answers unavailable.
	Trash func(ctx context.Context, req *rpc.Request, projectID, root, path string) error
	// Changes says which two commits git.changes compares for a root, and in which folder: the
	// second holds the files as they are now. While it is nil, git.changes answers unavailable.
	Changes func(ctx context.Context, projectID, root string, since *int64) (dir, from, to string, err error)
}

// Service serves git.* and member.profile.*.
type Service struct {
	cfg Config
	log *slog.Logger
	git *git.Runner // no member's sign-in: for work that stays on the server

	mu      sync.Mutex
	locks   map[string]*sync.Mutex  // by project id
	runners map[string]memberRunner // by member id
}

// New returns the service. It does not start git.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Jobs == nil ||
		cfg.Project == nil || cfg.Env == nil || cfg.Notifier == nil {
		return nil, errors.New("gitops: DB, Clock, IDs, Jobs, Project, Env and Notifier are required")
	}
	runner, err := git.New(cfg.Git)
	if err != nil {
		return nil, err
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: log, git: runner,
		locks: map[string]*sync.Mutex{}, runners: map[string]memberRunner{}}, nil
}

// Register registers the git.* and member.profile.* methods on r, each behind the git
// switch. The project_id scope resolver is the one the project and terminal modules set.
func (s *Service) Register(r *rpc.Router, features *feature.Set) {
	for name, h := range map[string]rpc.Handler{
		"git.status":         s.status,
		"git.diff":           s.diff,
		"git.changes":        s.changes,
		"git.changes.diff":   s.changesDiff,
		"git.stage":          s.stage,
		"git.unstage":        s.unstage,
		"git.discard":        s.discard,
		"git.commit":         s.commit,
		"git.log":            s.history,
		"git.branches":       s.branches,
		"git.branch.create":  s.branchCreate,
		"git.checkout":       s.checkout,
		"git.fetch":          s.fetch,
		"git.pull":           s.pull,
		"git.push":           s.push,
		"member.profile.get": s.profileGet,
		"member.profile.set": s.profileSet,
	} {
		r.Register(name, features.Wrap(feature.Git, h))
	}
}

// Resolve returns the checkout that root names in a project: "main", or the id of a session
// of that project, ended ones included, while its folder exists. Anything else is
// not_found.
func (s *Service) Resolve(ctx context.Context, projectID, root string) (Root, error) {
	main, err := s.cfg.Project(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, errNotFound
	}
	if err != nil {
		return Root{}, err
	}
	if root == rootMain {
		return Root{ProjectID: projectID, Dir: main, Main: true}, nil
	}
	var dir string
	var isolated bool
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT workdir, isolated FROM sessions WHERE id = ? AND project_id = ?`,
		root, projectID).Scan(&dir, &isolated)
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, errNotFound
	}
	if err != nil {
		return Root{}, err
	}
	// An empty workdir fails here as a missing folder.
	// The daemon made the worktree of an isolated session as a real folder, so a link in
	// its place is not followed.
	stat := os.Stat
	if isolated {
		stat = os.Lstat
	}
	info, err := stat(dir)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return Root{}, errNotFound
	}
	if err != nil {
		return Root{}, err
	}
	// A session that is not isolated works in the main checkout.
	return Root{ProjectID: projectID, Dir: dir, Main: !isolated}, nil
}

// Lock waits until the caller is the only writer of the project and returns the function
// that gives the lock back. Calling that function again does nothing.
func (s *Service) Lock(projectID string) (unlock func()) {
	s.mu.Lock()
	l := s.locks[projectID]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[projectID] = l
	}
	s.mu.Unlock()
	l.Lock()
	return sync.OnceFunc(l.Unlock)
}
