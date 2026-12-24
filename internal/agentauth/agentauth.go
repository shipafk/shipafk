// Package agentauth serves a member's sign-in to an agent: the agent.auth.* methods and
// the environment the member's agent processes run in. It speaks only to the adapter
// interface of internal/agent.
//
// Every answer about a member (agent.auth.status, Ready, the expiry check and the
// integration row) comes from the one function probe, so they cannot disagree.
package agentauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

const (
	// serverError is the JSON-RPC code of a refused call.
	serverError = -32000
	// expiryNotice is how long before a sign-in expires the member is told.
	expiryNotice = 3 * 24 * time.Hour
	// expiryEvery is how often the sign-ins are checked for their expiry.
	expiryEvery = 24 * time.Hour
	// checkTimeout bounds the work that follows a login terminal or checks one member.
	checkTimeout = 30 * time.Second
	// loginCols and loginRows are the size of a login terminal until the app resizes it.
	loginCols, loginRows = 80, 24
)

var (
	errInvalidParams = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The request is not valid."}
	errDenied        = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errMissing       = &rpc.Error{Code: serverError, DataCode: "agent_missing", Message: "The agent is not installed on this server, or its version is too old."}
	errNotSignedIn   = &rpc.Error{Code: serverError, DataCode: "agent_not_signed_in", Message: "You are not signed in to the agent."}
	errUnchecked     = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "The sign-in state could not be checked. Try again."}
	errNoTerminals   = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Terminals are not available on this server."}
	errExhausted     = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This server is running the most terminals it can."}
)

// Integrations is what the service needs of the integration service:
// *integration.Service implements it.
type Integrations interface {
	Manifests() []integration.Manifest
	Refresh(ctx context.Context, integrationID string, scope integration.Scope, scopeID string) error
	MarkNotice(ctx context.Context, adapterID, memberID, date string) (bool, error)
}

// Config is what a Service is built from.
type Config struct {
	Adapter  agent.AgentAdapter
	Features *feature.Set // nil: every switch is off
	Logger   *slog.Logger // nil: logs nowhere
	Clock    clock.Clock  // nil: the real clock
	DB       *sql.DB      // members and their roles
	DataDir  string
	Required string // the oldest version of the agent that works

	// ConfigVar points the agent at a configuration folder, and ConfigFolder is the name of
	// that folder inside a member's directory. Either empty: nothing is added.
	ConfigVar, ConfigFolder string

	// Env is the environment the integrations give a member; nil: none.
	Env func(ctx context.Context, memberID string) ([]string, error)
	// Terminals opens the login terminals and reports their end; nil: no sign-in.
	Terminals integration.Terminals
	// Integrations keeps the integration row of a member up to date; nil: none.
	Integrations Integrations
	// Notify tells a member that their sign-in expires; nil: no expiry check runs.
	Notify func(ctx context.Context, memberID string, expires time.Time) error
	// Audit records a sign-in, with the audit switch on; nil: there is no recorder.
	Audit audit.Recorder
}

// Service is the sign-in service.
type Service struct {
	cfg Config

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	logins map[string]login // member id to its running login terminal
}

// login is a running login terminal and the device that opened it.
type login struct{ terminal, device string }

// New returns a Service. With the agent switch on it watches the end of the terminals of
// cfg.Terminals; Close stops what it started.
func New(cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	s := &Service{cfg: cfg, logins: map[string]login{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if s.on() && cfg.Terminals != nil {
		cfg.Terminals.OnExit(s.terminalExited)
	}
	return s
}

func (s *Service) on() bool { return s.cfg.Features.On(feature.Agent) }

// Close cancels the checks in flight and waits for them.
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	return nil
}

// Register adds the agent.auth.* methods to r, behind the agent switch.
func (s *Service) Register(r *rpc.Router) {
	r.Register("agent.auth.status", s.cfg.Features.Wrap(feature.Agent, s.status))
	r.Register("agent.auth.login.start", s.cfg.Features.Wrap(feature.Agent, s.loginStart))
}

// ConfigEnv is what keeps a member's agent apart from the others, and only that: nothing
// for the owner, who uses the system user's own folder, and the member's own configuration
// folder, created owner-only, for everyone else. A role that cannot be read is an error, so
// nobody ever falls back to the owner's folder. With the switch off it is empty.
func (s *Service) ConfigEnv(ctx context.Context, memberID string) ([]string, error) {
	if !s.on() || s.cfg.ConfigVar == "" || s.cfg.ConfigFolder == "" {
		return nil, nil
	}
	if s.cfg.DB == nil {
		return nil, errors.New("agentauth: no database to read the role from")
	}
	var role string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ?`, memberID).Scan(&role); err != nil {
		return nil, fmt.Errorf("agentauth: reading the member's role: %w", err)
	}
	if role == rpc.RoleOwner.String() {
		return nil, nil
	}
	home, err := integration.MemberDir(s.cfg.DataDir, memberID)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, s.cfg.ConfigFolder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("agentauth: creating the configuration folder: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("agentauth: securing the configuration folder: %w", err)
	}
	return []string{s.cfg.ConfigVar + "=" + dir}, nil
}

// MemberEnv is the environment of one member's agent processes: what the integrations give
// the member, plus ConfigEnv, with every name once.
func (s *Service) MemberEnv(ctx context.Context, memberID string) (agent.Env, error) {
	var base []string
	if s.cfg.Env != nil {
		var err error
		if base, err = s.cfg.Env(ctx, memberID); err != nil {
			return nil, err
		}
	}
	add, err := s.ConfigEnv(ctx, memberID)
	if err != nil {
		return nil, err
	}
	byName := map[string]string{}
	for _, kv := range append(slices.Clone(base), add...) {
		name, _, _ := strings.Cut(kv, "=")
		byName[name] = kv
	}
	out := make(agent.Env, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[name])
	}
	return out, nil
}

// memberState is what probe found out about one member.
type memberState struct {
	env             agent.Env
	inst            agent.Installation // Version is set for a version that is too old
	missing, tooOld bool
	auth            agent.AuthState
	failed          error // the state could not be read; the adapter's text holds no output
}

// probe runs Detect and then AuthStatus under the member's environment. The error is only
// for an environment that cannot be built, or a context that ended.
func (s *Service) probe(ctx context.Context, memberID string) (memberState, error) {
	env, err := s.MemberEnv(ctx, memberID)
	if err != nil {
		return memberState{}, err
	}
	st := memberState{env: env}
	st.inst, err = s.cfg.Adapter.Detect(ctx)
	switch {
	case errors.Is(err, agent.ErrMissing):
		st.missing = true
	case errors.Is(err, agent.ErrTooOld):
		st.tooOld = true
	case err != nil:
		st.failed = err
	default:
		st.auth, err = s.cfg.Adapter.AuthStatus(ctx, env)
		switch {
		case errors.Is(err, agent.ErrMissing):
			st.missing, st.auth = true, agent.AuthState{}
		case err != nil:
			st.failed, st.auth = err, agent.AuthState{}
		}
	}
	return st, ctx.Err()
}

// Lookup is integration.ServiceConfig.Agent: it applies to this service's adapter while the
// switch is on.
func (s *Service) Lookup(ctx context.Context, adapterID, memberID string) (integration.AgentMember, bool, error) {
	if !s.on() || adapterID != s.cfg.Adapter.ID() {
		return integration.AgentMember{}, false, nil
	}
	st, err := s.probe(ctx, memberID)
	if err != nil {
		return integration.AgentMember{}, false, err
	}
	m := integration.AgentMember{
		Env: st.env, Path: st.inst.Path, Version: st.inst.Version, Missing: st.missing, TooOld: st.tooOld,
		SignedIn: st.auth.SignedIn, Identity: st.auth.Identity,
	}
	if st.failed != nil {
		m.Failure = st.failed.Error()
	}
	return m, true, nil
}

// Ready says whether a session of the member can start: nil, agent_missing or
// agent_not_signed_in (or unavailable when the state cannot be read).
func (s *Service) Ready(ctx context.Context, memberID string) error {
	if !s.on() {
		return &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This feature is turned off on this server."}
	}
	st, err := s.probe(ctx, memberID)
	switch {
	case err != nil:
		return err
	case st.missing || st.tooOld:
		return errMissing
	case st.failed != nil:
		return errUnchecked
	case !st.auth.SignedIn:
		return errNotSignedIn
	}
	return nil
}

// caller reads the calling member and the requested agent of an agent.auth.* request.
func (s *Service) caller(req *rpc.Request) (rpc.Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.Pairing() {
		return nil, errDenied
	}
	var p struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errInvalidParams
	}
	if p.Agent != s.cfg.Adapter.ID() {
		return nil, errMissing
	}
	return c, nil
}

// statusResult is the result of agent.auth.status (agent.json).
type statusResult struct {
	Installed *string `json:"installed"`
	Required  string  `json:"required"`
	SignedIn  bool    `json:"signed_in"`
	Method    *string `json:"method"`
	Identity  *string `json:"identity"`
	Expires   *string `json:"expires"`
}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Service) status(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.caller(req)
	if err != nil {
		return nil, err
	}
	st, err := s.probe(ctx, c.MemberID())
	if err != nil {
		return nil, err
	}
	if st.failed != nil {
		s.cfg.Logger.Warn("agent sign-in check failed", "error", st.failed)
		return nil, errUnchecked
	}
	res := statusResult{
		Required: s.cfg.Required, SignedIn: st.auth.SignedIn,
		Method: opt(st.auth.Method), Identity: opt(st.auth.Identity),
	}
	if !st.missing {
		res.Installed = opt(st.inst.Version)
	}
	if !st.auth.ExpiresAt.IsZero() {
		res.Expires = opt(st.auth.ExpiresAt.UTC().Format(time.DateOnly))
	}
	return res, nil
}

// loginStart opens a login terminal for the calling member, or answers with the one that is
// still running. The terminal manager gives it the member's environment.
func (s *Service) loginStart(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.caller(req)
	if err != nil {
		return nil, err
	}
	// Without the integration service no terminal gets the member's environment, and a
	// sign-in would land in the owner's folder.
	if s.cfg.Terminals == nil || s.cfg.Integrations == nil {
		return nil, errNoTerminals
	}
	member := c.MemberID()
	env, err := s.MemberEnv(ctx, member)
	if err != nil {
		return nil, err
	}
	switch _, err := s.cfg.Adapter.Detect(ctx); {
	case errors.Is(err, agent.ErrMissing), errors.Is(err, agent.ErrTooOld):
		return nil, errMissing
	case err != nil:
		return nil, err
	}
	home, err := integration.MemberDir(s.cfg.DataDir, member)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("agentauth: creating the member directory: %w", err)
	}

	type result struct {
		TerminalID string `json:"terminal_id"`
	}
	// Held over Open, so that two calls open one terminal and its end is seen only after it
	// is recorded.
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, running := s.logins[member]; running {
		return result{l.terminal}, nil
	}
	info, err := s.cfg.Terminals.Open(ctx, terminal.Caller{MemberID: member, Role: c.Role()}, terminal.OpenRequest{
		Kind: terminal.KindLogin, Title: "Sign in", Argv: s.cfg.Adapter.LoginCommand(env).Argv,
		Cwd: home, Cols: loginCols, Rows: loginRows,
	})
	switch {
	case errors.Is(err, terminal.ErrResourceExhausted):
		return nil, errExhausted
	case errors.Is(err, terminal.ErrPermissionDenied):
		return nil, errDenied
	case err != nil:
		return nil, err
	}
	s.logins[member] = login{terminal: info.ID, device: c.DeviceID()}
	return result{info.ID}, nil
}

// terminalExited is the terminal exit hook: after a login terminal of this service, the
// member's integration row is checked, which sends integration.updated on a change, and a
// member who is then signed in is recorded as integration.connect.
func (s *Service) terminalExited(info terminal.Info) {
	// The check runs on its own goroutine: the hook must return quickly.
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.logins[info.MemberID]
	if s.closed || !ok || l.terminal != info.ID {
		return
	}
	delete(s.logins, info.MemberID)
	member := info.MemberID
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, checkTimeout)
		defer cancel()
		id, ok := s.integrationID()
		if !ok {
			return
		}
		if err := s.cfg.Integrations.Refresh(ctx, id, integration.ScopeMember, member); err != nil {
			s.cfg.Logger.Warn("integration check after a sign-in failed", "integration", id, "error", err)
		}
		s.recordSignIn(id, member, l.device)
	}()
}

// recordSignIn writes integration.connect when the member is signed in now that the login
// terminal has ended, with the audit switch on. The sign-in has happened by then, so a
// failure can only be logged.
func (s *Service) recordSignIn(integrationID, member, device string) {
	if !s.cfg.Features.On(feature.Audit) {
		return
	}
	// A time limit of its own: the row's check may have used up the one before.
	ctx, cancel := context.WithTimeout(s.ctx, checkTimeout)
	defer cancel()
	st, err := s.probe(ctx, member)
	if err == nil {
		err = st.failed
	}
	if err != nil {
		s.cfg.Logger.Warn("a sign-in could not be checked for the audit log", "integration", integrationID, "error", err)
		return
	}
	if !st.auth.SignedIn {
		return
	}
	err = errors.New("agentauth: no audit recorder")
	if s.cfg.Audit != nil {
		err = s.cfg.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
			MemberID: member, DeviceID: device, Action: "integration.connect", Target: integrationID,
			Detail: map[string]string{"scope": string(integration.ScopeMember)},
		})
	}
	if err != nil {
		s.cfg.Logger.Error("a sign-in was not written to the audit log", "integration", integrationID, "error", err)
	}
}

// integrationID is the id of the manifest that names this service's adapter.
func (s *Service) integrationID() (string, bool) {
	if s.cfg.Integrations == nil {
		return "", false
	}
	for _, m := range s.cfg.Integrations.Manifests() {
		if m.Adapter == s.cfg.Adapter.ID() {
			return m.ID, true
		}
	}
	return "", false
}

// StartExpiry checks the sign-ins for their expiry now and then once a day, until Close.
// With the switch off, or with nothing to notify through, it does nothing.
func (s *Service) StartExpiry() {
	if !s.on() || s.cfg.Notify == nil || s.cfg.Integrations == nil || s.cfg.DB == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	ticker := s.cfg.Clock.NewTicker(expiryEvery)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer ticker.Stop()
		for {
			s.checkExpiry(s.ctx)
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C():
			}
		}
	}()
}

// checkExpiry looks at every member who can have a sign-in. One member's failure does not
// stop the others.
func (s *Service) checkExpiry(ctx context.Context) {
	members, err := s.members(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn("sign-in expiry check failed", "error", err)
		}
		return
	}
	for _, id := range members {
		if ctx.Err() != nil {
			return
		}
		if err := s.checkMemberExpiry(ctx, id); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("sign-in expiry check failed", "member", id, "error", err)
		}
	}
}

// members lists the members who are not removed and whose role may sign in.
func (s *Service) members(ctx context.Context) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM members WHERE removed_at IS NULL AND role != ? ORDER BY id`,
		rpc.RoleViewer.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// checkMemberExpiry sends one notice per expiry date when it is expiryNotice away or less.
// The date is recorded before the send, so a notice is never sent twice.
func (s *Service) checkMemberExpiry(ctx context.Context, memberID string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	st, err := s.probe(ctx, memberID)
	if err != nil {
		return err
	}
	if st.failed != nil {
		return st.failed
	}
	expires := st.auth.ExpiresAt
	if !st.auth.SignedIn || expires.IsZero() || expires.Sub(s.cfg.Clock.Now()) > expiryNotice {
		return nil
	}
	first, err := s.cfg.Integrations.MarkNotice(ctx, s.cfg.Adapter.ID(), memberID, expires.UTC().Format(time.DateOnly))
	if err != nil || !first {
		return err
	}
	return s.cfg.Notify(ctx, memberID, expires)
}
