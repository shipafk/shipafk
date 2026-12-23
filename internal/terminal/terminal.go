// Package terminal is the agent-neutral terminal manager of F-09: persistent PTYs that
// keep running while nobody is attached, a bounded raw scrollback replayed on attach,
// several devices per terminal with the last typer controlling the size, limits, exit
// state and the shell-id resolver. It starts processes through a Spawner (a PTY on unix,
// a ConPTY on Windows, an in-memory fake in tests) and knows nothing about any agent.
//
// Terminal output and the member environment may hold secrets: nothing in this package
// logs them or puts them in an error.
package terminal

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Sentinel errors. The RPC layer (S49) maps each to the wire code in its name.
var (
	ErrInvalidArgument    = errors.New("terminal: invalid_argument")
	ErrResourceExhausted  = errors.New("terminal: resource_exhausted")
	ErrPermissionDenied   = errors.New("terminal: permission_denied")
	ErrNotFound           = errors.New("terminal: not_found")
	ErrFailedPrecondition = errors.New("terminal: failed_precondition") // the shell is not installed
)

// Kind is terminals.kind.
type Kind string

// The five terminal kinds; all of them count toward the running limit.
const (
	KindShell   Kind = "shell"
	KindAgent   Kind = "agent"
	KindLogin   Kind = "login"
	KindAction  Kind = "action"
	KindService Kind = "service"
)

// State is terminals.state.
type State string

// The two states.
const (
	StateRunning State = "running"
	StateExited  State = "exited"
)

// ExitStatus is how a process ended. Signal is the terminating signal number, 0 if the
// process exited by itself. The terminal's exit_code is Code, or 128+Signal when Signal > 0.
type ExitStatus struct {
	Code   int
	Signal int
}

// Process is one child on a PTY (unix, S46) or ConPTY (Windows, S48).
//
// Read returns the child's output and an error (io.EOF or any other) once the output is
// over; Wait returns when the child has ended; Close releases the PTY and is called by
// the manager once after the child ended; it must also make a Read that is blocked return.
// Signal takes syscall.Signal values and os.Kill.
type Process interface {
	Pid() int
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	Signal(sig os.Signal) error
	Wait() (ExitStatus, error)
	Close() error
}

// Resolved is a shell id turned into something to launch. ID is the id reported in
// terminals.shell ("zsh", "pwsh", "wsl:Ubuntu"), also when pwsh runs powershell.exe.
type Resolved struct {
	ID   string
	Path string
	Args []string
}

// SpawnSpec is what the manager asks a Spawner to start. Shell is set for kind shell;
// Argv holds the command of every other kind. Env is the extra environment from the
// EnvProvider, followed by OpenRequest.Env: the spawner adds TERM, COLORTERM and the
// filtered daemon environment.
type SpawnSpec struct {
	Kind       Kind
	Shell      Resolved
	Argv       []string
	Cwd        string
	Env        []string
	Cols, Rows int
}

// Spawner starts processes (S46 unix, S48 Windows, FakeSpawner in tests). The context only
// bounds the start: the process outlives it, so a spawner must not tie the child to it.
type Spawner interface {
	Start(ctx context.Context, spec SpawnSpec) (Process, error)
}

// EnvProvider supplies the per-member environment (S54): secrets, tool config dirs.
type EnvProvider interface {
	Env(ctx context.Context, memberID string, kind Kind) ([]string, error)
}

// Lookups are the injectable host queries of ResolveShell. A nil member means the real
// one (os.Getenv, exec.LookPath, a stat that reports regular files).
type Lookups struct {
	Getenv     func(key string) string
	LookPath   func(file string) (string, error)
	FileExists func(path string) bool
}

// ResolveShell is the pure shell-id resolver for one OS (goos is a runtime.GOOS value;
// everything but "windows" is unix). An empty shell is the default: on unix the base name
// of $SHELL (absolute path), else "/bin/sh" with id "sh"; on Windows a Windows id.
// Unix accepts "bash" and "zsh"; Windows accepts "pwsh" (falls back to powershell.exe),
// "cmd", "git-bash" and "wsl:<distro>" (distro made of letters, digits, '-', '_', '.').
// An id the OS does not know returns ErrInvalidArgument; a known id whose program is not
// installed returns ErrFailedPrecondition.
func ResolveShell(goos, shell string, lk Lookups) (Resolved, error) {
	lk = realLookups(lk)
	if goos == "windows" {
		return resolveWindows(shell, lk)
	}
	return resolveUnix(shell, lk)
}

// Caller is the identity behind a call. The manager applies TERMINAL-ACCESS from it; the
// RPC permission check itself is S49. HasProjectAccess is consulted for members and
// viewers only (nil means no project access); Owner and Admin see every project.
type Caller struct {
	MemberID         string
	Role             rpc.Role
	HasProjectAccess func(projectID string) bool
}

// Info is one terminals row as terminal.list shows it. ProjectID and Shell are "" when
// null; ExitCode is nil while running or when unknown; ExitedAt is the zero time while running.
type Info struct {
	ID        string
	Kind      Kind
	Title     string
	State     State
	MemberID  string
	ProjectID string
	Shell     string
	Cwd       string
	Cols      int
	Rows      int
	ExitCode  *int
	CreatedAt time.Time
	ExitedAt  time.Time
}

// OpenRequest starts a terminal. Shell "" is the default shell (kind shell only); Argv is
// the command of every other kind; ProjectID "" is a terminal without a project (login).
type OpenRequest struct {
	Kind       Kind
	ProjectID  string
	Title      string
	Shell      string
	Argv       []string
	Cwd        string
	Cols, Rows int
	// Env is extra "KEY=value" entries for this terminal only, added after the
	// EnvProvider's, so a later entry of the same name wins. It is never set from a client
	// request, never logged or stored.
	Env []string
}

// AttachRequest attaches a device. Replay asks for the scrollback first.
type AttachRequest struct {
	Cols, Rows int
	Replay     bool
}

// Attachment is one device on one terminal. Replay is the scrollback at the moment of the
// attach (empty without Replay); Output carries every byte after it exactly once and in
// order, and is closed when the terminal ends (after the last byte), when the attachment
// is closed, or when the device fell too far behind (it must then re-attach with replay).
// A read-only attachment (ReadOnly) gets ErrPermissionDenied from Write.
//
// The slices received from Output are shared between attachments: do not modify them.
type Attachment struct {
	Replay   []byte
	Output   <-chan []byte
	ReadOnly bool

	s *sub
}

// Config builds a Manager. Zero values: Logger discards, IDs from Clock, GOOS is
// runtime.GOOS, Lookups are real, MaxRunning is 50, MaxPerMember is no limit, CloseGrace
// is a few seconds of Clock time between the first signal and os.Kill.
type Config struct {
	DB           *sql.DB
	Clock        clock.Clock
	Logger       *slog.Logger
	IDs          *id.Generator
	Spawner      Spawner
	Env          EnvProvider // nil: no extra environment
	GOOS         string
	Lookups      Lookups
	MaxRunning   int
	MaxPerMember int
	CloseGrace   time.Duration
}
