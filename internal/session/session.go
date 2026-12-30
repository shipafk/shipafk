// Package session runs the agent sessions of a server (F-13): their rows and events, their
// states, their processes and the session.* methods.
package session

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

// State is where a session is in its life.
type State string

// The states of a session.
const (
	StateStarting         State = "starting"
	StateWorking          State = "working"
	StateAwaitingApproval State = "awaiting_approval"
	StateAwaitingInput    State = "awaiting_input"
	StateParked           State = "parked"
	StateEnded            State = "ended"
	StateFailed           State = "failed"
)

// Session is one agent session. EndedAt is zero while the session has not ended.
type Session struct {
	ID, ProjectID, MemberID, Agent, Name, Workdir, Branch, BaseBranch, BaseCommit, PermissionMode, Model, TerminalID, EndReason string

	Effort     string // how much the agent thinks; "" for its own default
	ForkedFrom string // the session this one is a copy of
	// NextSettings holds the settings that wait for the end of the turn, as JSON; "" for none.
	NextSettings string

	State                         State
	Isolated                      bool
	LastSeq                       int64
	CreatedAt, UpdatedAt, EndedAt time.Time
}

const serverError = -32000

var errUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}

// The limits a zero Limits stands for.
const (
	defaultMaxSessions   = 20
	defaultMinFreeMemory = 1 << 30
)

// Limits bounds how many sessions run. A zero field means the default.
type Limits struct {
	MaxSessions   int    // sessions that are not ended, failed or parked
	MinFreeMemory uint64 // bytes of available memory a new session needs
}

// Auth is what the service needs of the sign-in service: *agentauth.Service implements it.
type Auth interface {
	Ready(ctx context.Context, memberID string) error
	MemberEnv(ctx context.Context, memberID string) (agent.Env, error)
}

// Hooks is what the service needs of the hook server: *hook.Server implements it.
type Hooks interface {
	Issue(sessionID string) (string, error)
	Forget(sessionID string)
	SetHandler(h hook.Handler)
}

// Worktrees is what the service needs of the worktree service: *worktree.Service
// implements it.
type Worktrees interface {
	Create(ctx context.Context, p worktree.Project, sessionID, name, base string) (worktree.Tree, error)
	Prepare(ctx context.Context, p worktree.Project, t worktree.Tree, env []string) (string, error)
	Changed(ctx context.Context, t worktree.Tree) ([]string, error)
	Unlanded(ctx context.Context, p worktree.Project, t worktree.Tree) ([]string, error)
	Remove(ctx context.Context, p worktree.Project, t worktree.Tree, force bool) error
	Overlaps(sessionID string) []worktree.Overlap

	Base(ctx context.Context, t worktree.Tree) (string, error)
	Snapshot(ctx context.Context, dir string) (string, error)
	KeepSnapshot(ctx context.Context, dir string, seq int64, commit string) error
	SnapshotOf(ctx context.Context, dir string, seq int64) (string, error)
	CanRestore(ctx context.Context, dir, now, to string) error
	Restore(ctx context.Context, dir, now, to string) (int, error)
	CreateFrom(ctx context.Context, p worktree.Project, sessionID, name string, from worktree.Tree, snapshot string) (worktree.Tree, error)
}

// Approvals is what the service needs of the approval service: *approval.Service
// implements it.
type Approvals interface {
	Ask(ctx context.Context, sess Session, req agent.ApprovalRequest) (agent.Decision, error)
	Withdraw(ctx context.Context, sessionID, reason string)
}

// Pusher is what the service needs of the push sender: *push.Notifier implements it.
type Pusher interface {
	Notify(ctx context.Context, deviceIDs []string, category string, c push.Content) error
	Withdraw(ctx context.Context, deviceID, collapse string) error
}

// Config configures the service. DB and Notifier are required.
type Config struct {
	DB       *sql.DB
	Clock    clock.Clock   // nil: the real clock
	IDs      *id.Generator // nil: a generator on Clock
	Logger   *slog.Logger  // nil: logs nowhere
	Notifier rpc.Notifier
	Features *feature.Set // nil: every switch is off

	Terminals *terminal.Manager
	Agents    func(id string) (agent.AgentAdapter, bool) // nil: the adapter registry
	Auth      Auth
	Hooks     Hooks
	Worktrees Worktrees
	// Settings reads the project file of a checkout; nil: project.LoadSettings.
	Settings func(dir string, log *slog.Logger) project.Settings

	Masker    *redact.Masker // nil: a masker of its own
	Approvals Approvals
	Push      Pusher
	// Grant announces a channel kind and ref on the caller's connection.
	Grant func(ctx context.Context, kind, ref string) error

	DataDir string
	Limits  Limits
	// Memory returns the available memory in bytes; nil: the system's own reading.
	Memory func() (uint64, error)
}

// Service is the session service.
type Service struct {
	cfg Config
	log *slog.Logger

	// ctx ends when Close starts. Every goroutine of the service is counted in wg and
	// ends with ctx.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Each of these is declared in the file that uses it.
	storeState
	machineState
	runState
	parkState
	attachState
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Notifier == nil {
		return nil, errors.New("session: DB and Notifier are required")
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
	if cfg.Agents == nil {
		cfg.Agents = agent.Lookup
	}
	if cfg.Settings == nil {
		cfg.Settings = project.LoadSettings
	}
	if cfg.Limits.MaxSessions == 0 {
		cfg.Limits.MaxSessions = defaultMaxSessions
	}
	if cfg.Limits.MinFreeMemory == 0 {
		cfg.Limits.MinFreeMemory = defaultMinFreeMemory
	}
	if cfg.Masker == nil {
		cfg.Masker = redact.New()
	}
	s := &Service{cfg: cfg, log: cfg.Logger}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.startNotices()
	return s, nil
}

// Close stops the goroutines of the service and waits for them.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	return nil
}
