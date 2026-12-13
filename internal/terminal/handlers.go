package terminal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

const serverError = -32000

// grantTTL is how long an attachment granted by terminal.attach waits for its channel.
// An attachment nobody binds holds a goroutine and queued output, so expired ones are
// closed whenever the service is next used.
const grantTTL = 30 * time.Second

// Wire errors. Messages are fixed text: they never quote params, output or environment.
var (
	errDenied       = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this terminal."}
	errInvalid      = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The terminal request is not valid."}
	errExhausted    = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This server is running the most terminals it can."}
	errNotFound     = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This terminal or root does not exist."}
	errNoShell      = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This shell is not installed on the server."}
	errNotAttached  = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Attach to this terminal first."}
	errNoConnection = errors.New("terminal: the request has no connection")
)

// wireError maps a manager sentinel to its wire error; anything else stays internal.
func wireError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrPermissionDenied):
		return errDenied
	case errors.Is(err, ErrInvalidArgument):
		return errInvalid
	case errors.Is(err, ErrResourceExhausted):
		return errExhausted
	case errors.Is(err, ErrNotFound):
		return errNotFound
	case errors.Is(err, ErrFailedPrecondition):
		return errNoShell
	}
	return err
}

// ServiceConfig builds the terminal RPC service.
//
// Conn names the connection of a handler or channel context with a comparable value
// (nil when ctx carries none); Grant records one single-use channel grant of kind and ref
// on that connection (conn.Grant in the daemon). DB gives the working directory of
// terminal.open: projects.path for the root "main", sessions.workdir for a session root.
type ServiceConfig struct {
	Manager *Manager
	DB      *sql.DB
	Conn    func(ctx context.Context) any
	Grant   func(ctx context.Context, kind, ref string) error
}

// Service serves terminal.list, terminal.open, terminal.attach, terminal.resize and
// terminal.close and binds the terminal channels the app opens after terminal.attach.
type Service struct {
	cfg ServiceConfig

	mu    sync.Mutex
	links map[linkKey]*link // the attachment of each connection and terminal
}

// linkKey is one connection's attachment to one terminal.
type linkKey struct {
	conn any
	ref  string
}

// link is an attachment made by terminal.attach: granted until a channel binds it.
type link struct {
	a     *Attachment
	at    time.Time
	bound bool
}

// NewService returns the service.
func NewService(cfg ServiceConfig) *Service {
	return &Service{cfg: cfg, links: map[linkKey]*link{}}
}

// Register registers the five terminal methods on r, through rpc.Router.Register only.
func (s *Service) Register(r *rpc.Router) {
	r.Register("terminal.list", s.list, rpc.ListFilter)
	r.Register("terminal.open", s.open)
	r.Register("terminal.attach", s.attach)
	r.Register("terminal.resize", s.resize)
	r.Register("terminal.close", s.close)
}

func callerOf(req *rpc.Request) (Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok {
		return Caller{}, errDenied
	}
	return Caller{MemberID: c.MemberID(), Role: c.Role(), HasProjectAccess: c.HasProjectAccess}, nil
}

// decode reads the params (already validated against the schema by the router).
func decode[T any](req *rpc.Request) (T, Caller, error) {
	var p T
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return p, Caller{}, errInvalid
	}
	c, err := callerOf(req)
	return p, c, err
}

type wireTerminal struct {
	ID        string  `json:"id"`
	Kind      Kind    `json:"kind"`
	Title     string  `json:"title"`
	State     State   `json:"state"`
	MemberID  string  `json:"member_id"`
	ProjectID *string `json:"project_id"`
	Shell     *string `json:"shell"`
	Cols      int     `json:"cols"`
	Rows      int     `json:"rows"`
	ExitCode  *int    `json:"exit_code"`
	CreatedAt int64   `json:"created_at"`
	ExitedAt  *int64  `json:"exited_at"`
}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Service) list(ctx context.Context, req *rpc.Request) (any, error) {
	p, c, err := decode[struct {
		ProjectID *string `json:"project_id"`
	}](req)
	if err != nil {
		return nil, err
	}
	project := ""
	if p.ProjectID != nil {
		project = *p.ProjectID
	}
	infos, err := s.cfg.Manager.List(ctx, c, project)
	if err != nil {
		return nil, wireError(err)
	}
	out := make([]wireTerminal, 0, len(infos))
	for _, i := range infos {
		w := wireTerminal{
			ID: i.ID, Kind: i.Kind, Title: i.Title, State: i.State, MemberID: i.MemberID,
			ProjectID: orNull(i.ProjectID), Shell: orNull(i.Shell), Cols: i.Cols, Rows: i.Rows,
			ExitCode: i.ExitCode, CreatedAt: i.CreatedAt.UnixMilli(),
		}
		if !i.ExitedAt.IsZero() {
			ms := i.ExitedAt.UnixMilli()
			w.ExitedAt = &ms
		}
		out = append(out, w)
	}
	return map[string]any{"terminals": out}, nil
}

// open starts a shell terminal in the project's main checkout or a session's worktree; the
// router has already checked the project access and that a session root is of the project.
func (s *Service) open(ctx context.Context, req *rpc.Request) (any, error) {
	p, c, err := decode[struct {
		ProjectID  string  `json:"project_id"`
		Root       string  `json:"root"`
		Shell      *string `json:"shell"`
		Cols, Rows int
	}](req)
	if err != nil {
		return nil, err
	}
	var cwd string
	if p.Root == "main" {
		err = s.cfg.DB.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, p.ProjectID).Scan(&cwd)
	} else {
		err = s.cfg.DB.QueryRowContext(ctx, `SELECT workdir FROM sessions WHERE id = ? AND project_id = ?`,
			p.Root, p.ProjectID).Scan(&cwd)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("terminal: look up the root: %w", err)
	}
	shell := ""
	if p.Shell != nil {
		shell = *p.Shell
	}
	m := s.cfg.Manager
	res, err := ResolveShell(m.goos, shell, m.lk) // the title is the shell id, as in SPEC 6.2
	if err != nil {
		return nil, wireError(err)
	}
	info, err := m.Open(ctx, c, OpenRequest{
		Kind: KindShell, ProjectID: p.ProjectID, Title: res.ID, Shell: shell, Cwd: cwd, Cols: p.Cols, Rows: p.Rows,
	})
	if err != nil {
		return nil, wireError(err)
	}
	return map[string]string{"terminal_id": info.ID}, nil
}

// attach attaches this connection to a terminal and grants it one terminal channel.
func (s *Service) attach(ctx context.Context, req *rpc.Request) (any, error) {
	p, c, err := decode[struct {
		TerminalID string `json:"terminal_id"`
		Cols, Rows int
		Replay     bool
	}](req)
	if err != nil {
		return nil, err
	}
	conn := s.cfg.Conn(ctx)
	if conn == nil {
		return nil, errNoConnection
	}
	a, err := s.cfg.Manager.Attach(ctx, c, p.TerminalID, AttachRequest{Cols: p.Cols, Rows: p.Rows, Replay: p.Replay})
	if err != nil {
		return nil, wireError(err)
	}
	key := linkKey{conn, p.TerminalID}
	s.mu.Lock()
	s.sweepLocked()
	if old := s.links[key]; old != nil && !old.bound {
		old.a.Close() // a newer attach of the same connection replaces an unused grant
	}
	s.links[key] = &link{a: a, at: s.cfg.Manager.clk.Now()}
	s.mu.Unlock()
	if err := s.cfg.Grant(ctx, "terminal", p.TerminalID); err != nil {
		s.drop(key, a)
		return nil, fmt.Errorf("terminal: grant the channel: %w", err)
	}
	return map[string]int{"replay_bytes": len(a.Replay)}, nil
}

// sweepLocked closes attachments whose grant expired unused.
func (s *Service) sweepLocked() {
	now := s.cfg.Manager.clk.Now()
	for k, l := range s.links {
		if !l.bound && now.Sub(l.at) >= grantTTL {
			l.a.Close()
			delete(s.links, k)
		}
	}
}

// drop removes key if it still holds a and closes a.
func (s *Service) drop(key linkKey, a *Attachment) {
	s.mu.Lock()
	if l := s.links[key]; l != nil && l.a == a {
		delete(s.links, key)
	}
	s.mu.Unlock()
	a.Close()
}

// resize records this connection's size; the PTY takes it while this device typed last.
func (s *Service) resize(ctx context.Context, req *rpc.Request) (any, error) {
	p, c, err := decode[struct {
		TerminalID string `json:"terminal_id"`
		Cols, Rows int
	}](req)
	if err != nil {
		return nil, err
	}
	if !validSize(p.Cols, p.Rows) {
		return nil, errInvalid
	}
	var a *Attachment
	if conn := s.cfg.Conn(ctx); conn != nil {
		s.mu.Lock()
		if l := s.links[linkKey{conn, p.TerminalID}]; l != nil {
			a = l.a
		}
		s.mu.Unlock()
	}
	if a == nil {
		i, err := s.cfg.Manager.info(ctx, p.TerminalID)
		if err != nil {
			return nil, wireError(err)
		}
		if view, _ := access(c, i); !view {
			return nil, errDenied
		}
		return nil, errNotAttached
	}
	if err := a.Resize(p.Cols, p.Rows); err != nil {
		return nil, wireError(err)
	}
	return struct{}{}, nil
}

// close ends a terminal: its member's own, or any for Owner and Admin; idempotent once exited.
func (s *Service) close(ctx context.Context, req *rpc.Request) (any, error) {
	p, c, err := decode[struct {
		TerminalID string `json:"terminal_id"`
	}](req)
	if err != nil {
		return nil, err
	}
	if err := s.cfg.Manager.Close(ctx, c, p.TerminalID); err != nil {
		return nil, wireError(err)
	}
	s.mu.Lock()
	for k, l := range s.links {
		if k.ref == p.TerminalID && !l.bound {
			l.a.Close()
			delete(s.links, k)
		}
	}
	s.mu.Unlock()
	return struct{}{}, nil
}
