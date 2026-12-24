// Package landing holds the merge queue (F-19): it brings the work of a session onto the
// default branch of its project, one entry per project at a time, and serves landing.*.
package landing

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

// The states of a landing, as the landings table lists them.
const (
	StateQueued         = "queued"
	StateRebasing       = "rebasing"
	StateConflict       = "conflict"
	StateResolving      = "resolving"
	StateAwaitingReview = "awaiting_review"
	StateChecking       = "checking"
	StateChecksFailed   = "checks_failed"
	StatePushing        = "pushing"
	StatePROpen         = "pr_open"
	StateLanded         = "landed"
	StateCancelled      = "cancelled"
	StateNeedsAttention = "needs_attention"
)

// Landing is one session's work on its way to the default branch.
type Landing struct {
	ID, ProjectID, SessionID, Mode, State string
	// Position and PRNumber are 0 when the entry has none.
	Position, PRNumber, Attempts int
	Detail                       Detail
}

// Detail is what a landing's state says about itself. It is stored in the row and sent to
// clients as the landing's detail object.
type Detail struct {
	Files    []string `json:"files,omitempty"`
	ExitCode *int     `json:"exit_code,omitempty"`
	LogTail  string   `json:"log_tail,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Dirty    bool     `json:"dirty,omitempty"`
	Diff     string   `json:"diff,omitempty"`     // the agent's resolution, while it awaits review
	DiffCut  bool     `json:"diff_cut,omitempty"` // true when Diff was cut to fit
	Commit   string   `json:"commit,omitempty"`   // the branch's commit before the rebase
	Update   bool     `json:"update,omitempty"`   // a branch update holds the slot
	Remote   string   `json:"remote,omitempty"`   // the remote branch's commit at the fetch
}

// Mode lands an entry in one way; "queue" and "pr" register one.
type Mode interface {
	Land(ctx context.Context, l Landing) (next string, d Detail, err error)
}

// Updater is a Mode that can also bring the branch of an open entry up to date.
type Updater interface {
	Mode
	// Onto fetches what the branch of l is to be rebased onto. It returns that commit, and
	// the commit the remote has for the branch.
	Onto(ctx context.Context, l Landing) (onto, remote string, err error)
	// Publish replaces the remote's branch with the rebased one, only while the remote still
	// has l.Detail.Remote.
	Publish(ctx context.Context, l Landing) error
}

// step is what the worker does after one step of an entry.
type step int

const (
	next step = iota + 1 // go on with the following step
	wait                 // leave the entry until something else happens
	stop                 // the entry is done with its turn
)

var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Sessions is what the service needs of the session service: *session.Service implements it.
type Sessions interface {
	Get(ctx context.Context, id string) (session.Session, error)
	Prompt(ctx context.Context, id, text, byDevice string) (int64, error)
	Resume(ctx context.Context, id string) (session.State, error)
	OnState(fn func(ctx context.Context, was session.State, now session.Session))
	OnEvent(fn func(ctx context.Context, s session.Session, seq int64, ev agent.Event))
}

// MemberEnv gives the environment of a member's processes: *agentauth.Service implements it.
type MemberEnv interface {
	MemberEnv(ctx context.Context, memberID string) (agent.Env, error)
}

// Config configures the service. DB and Notifier are required.
type Config struct {
	DB       *sql.DB
	Clock    clock.Clock   // nil: the real clock
	IDs      *id.Generator // nil: a generator on Clock
	Logger   *slog.Logger  // nil: logs nowhere
	Notifier rpc.Notifier
	Features *feature.Set // nil: every switch is off

	Audit    audit.Recorder
	Sessions Sessions
	Git      *gitops.Service
	Env      MemberEnv
	Masker   *redact.Masker // nil: a masker of its own

	DataDir string
}

// Service is the landing service.
type Service struct {
	cfg Config

	// Each of these is declared in the file that uses it.
	storeState
	workerState
	rebaseState
	resolveState
	checkState
	mergeState
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Notifier == nil {
		return nil, errors.New("landing: DB and Notifier are required")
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
