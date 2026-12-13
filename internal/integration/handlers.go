package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	serverError = -32000
	// staleAfter is how old a row's checked_at may be before integration.list re-checks it.
	staleAfter = 60 * time.Second
	// maxResult is one control frame (PROTOCOL 5) minus the JSON-RPC envelope around the result.
	maxResult = 65514 - 256
	// maxChecks bounds the status commands one integration.list runs at once.
	maxChecks = 8
)

var (
	errDenied         = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errNotFound       = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "There is no such connection."}
	errStillConnected = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The tool still reports that it is signed in."}
)

// ServiceConfig builds the integration RPC service.
//
// Manifests returns the bundled and loaded manifests (Load at module start; Reload then
// replaces them, and Service.Manifests is the current list); DataDir is
// the data directory the member env expands ${member_dir} against; Notifier sends
// integration.updated (to the member's devices for a member-scope row, to admins for a
// server-scope row); Clock is the injected clock of the 60 s cache and of the timeouts.
type ServiceConfig struct {
	Store     *Store
	Manifests func() []Manifest
	DataDir   string
	Notifier  rpc.Notifier
	Clock     clock.Clock
	Logger    *slog.Logger
	// Embedded is the bundled manifest tree Reload loads next to <DataDir>/integrations.
	// Terminals opens the login terminals of install and connect.start and reports their
	// exit; nil answers both methods with failed_precondition.
	Embedded  fs.FS
	Terminals Terminals
}

// Service serves integration.list and integration.disconnect and re-checks status.
type Service struct {
	cfg   ServiceConfig
	chk   *Checker
	held  manifestHolder
	login loginState
	locks sync.Map // row key to *sync.Mutex: one check or disconnect of a row at a time
	// ponytail: the locks are never freed; they are bounded by integrations times members.
}

// NewService returns the service.
func NewService(cfg ServiceConfig) *Service {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Service{cfg: cfg, chk: NewChecker(cfg.Store, cfg.Clock)}
	s.initManifests()
	s.initLogins()
	return s
}

// Register registers integration.list, integration.disconnect, integration.install and
// integration.connect.start on r through rpc.Router.Register only. connect.submit is M5.
func (s *Service) Register(r *rpc.Router) {
	r.Register("integration.list", s.list)
	r.Register("integration.disconnect", s.disconnect)
	r.Register("integration.install", s.install)
	r.Register("integration.connect.start", s.connectStart)
}

// Refresh re-checks the status of one integration for one scope now (the reload and
// login-terminal exit paths call it), stores the row and sends integration.updated when the
// status changed.
func (s *Service) Refresh(ctx context.Context, integrationID string, scope Scope, scopeID string) error {
	m, ok := s.manifest(integrationID)
	if !ok {
		return errors.New("integration: no manifest with that id")
	}
	_, err := s.refresh(ctx, m, scope, scopeID, false)
	return err
}

func (s *Service) manifest(id string) (Manifest, bool) {
	for _, m := range s.cfg.Manifests() {
		if m.ID == id {
			return m, true
		}
	}
	return Manifest{}, false
}

// lock takes the lock of one row and returns its release.
func (s *Service) lock(id string, scope Scope, scopeID string) func() {
	v, _ := s.locks.LoadOrStore(strings.Join([]string{id, string(scope), scopeID}, "\x00"), &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// refresh re-checks a row, or with cached set returns it as it is while it is at most 60 s
// old on the injected clock. A failed check keeps the stored row.
func (s *Service) refresh(ctx context.Context, m Manifest, scope Scope, scopeID string, cached bool) (State, error) {
	defer s.lock(m.ID, scope, scopeID)()
	prior, had, err := s.cfg.Store.Get(ctx, m.ID, scope, scopeID)
	if err != nil {
		return State{}, err
	}
	if cached && had && s.cfg.Clock.Now().Sub(prior.CheckedAt) <= staleAfter {
		return prior, nil
	}
	return s.check(ctx, m, scope, scopeID, prior, had)
}

// check runs the checker and sends integration.updated when the status or identity differs
// from prior. A row that did not exist counts as changed only when it is now connected: a
// first look at an installed or missing tool is not news. The caller holds the row lock.
func (s *Service) check(ctx context.Context, m Manifest, scope Scope, scopeID string, prior State, had bool) (State, error) {
	env, err := s.env(m, scope, scopeID)
	if err != nil {
		return State{}, err
	}
	next, err := s.chk.Check(ctx, m, scope, scopeID, env)
	if err != nil {
		return State{}, err
	}
	if had && (prior.Status != next.Status || prior.Identity != next.Identity) || !had && next.Status == StatusConnected {
		to := rpc.Audience{Kind: rpc.AudienceMember, MemberID: scopeID}
		if scope == ScopeServer {
			to = rpc.Audience{Kind: rpc.AudienceAdmins}
		}
		s.cfg.Notifier.Notify(ctx, "integration.updated",
			updated{ID: m.ID, Status: string(next.Status), Identity: opt(next.Identity)}, to)
	}
	return next, nil
}

// env is the environment the tool of a member-scope row runs with: the manifest env
// expanded for that member. A server-scope row has no member, so it adds nothing.
// ponytail: member values from the vault join this at M5 (connect.submit).
func (s *Service) env(m Manifest, scope Scope, scopeID string) ([]string, error) {
	if scope != ScopeMember {
		return nil, nil
	}
	x, err := ExpandEnv(s.cfg.DataDir, scopeID, m.Env)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(x))
	for _, k := range slices.Sorted(maps.Keys(x)) {
		out = append(out, k+"="+x[k])
	}
	return out, nil
}

// updated is the params of integration.updated (events.json).
type updated struct {
	ID       string  `json:"id"`
	Status   string  `json:"status"`
	Identity *string `json:"identity"`
}

// row is one integration.list row (integration.json).
type row struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Status    string  `json:"status"`
	Identity  *string `json:"identity"`
	Installed *string `json:"installed"`
	Scope     string  `json:"scope"`
	Detail    *string `json:"detail"`
	CheckedAt int64   `json:"checked_at"`
}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func callerOf(req *rpc.Request) (rpc.Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.Pairing() {
		return nil, errDenied
	}
	return c, nil
}

// serverScopeID is the server scope id, "" when the database has none yet.
func (s *Service) serverScopeID(ctx context.Context) (string, error) {
	id, err := s.cfg.Store.ServerScopeID(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// list is integration.list: for every manifest the caller's member-scope row, and the
// server-scope row when the server has a connection (shared by every role). Rows older
// than 60 s are re-checked first, a few at a time. The rows come in id order and the list
// is cut at the first row that would not fit one control frame.
func (s *Service) list(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	serverID, err := s.serverScopeID(ctx)
	if err != nil {
		return nil, err
	}
	type slot struct {
		m       Manifest
		scope   Scope
		scopeID string
		st      State
		ok      bool
	}
	ms := slices.Clone(s.cfg.Manifests())
	slices.SortFunc(ms, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
	var slots []*slot
	for _, m := range ms {
		if len(m.Auth.Scope) == 0 || slices.Contains(m.Auth.Scope, string(ScopeMember)) {
			slots = append(slots, &slot{m: m, scope: ScopeMember, scopeID: c.MemberID()})
		}
		if serverID == "" {
			continue
		}
		if _, shared, err := s.cfg.Store.Get(ctx, m.ID, ScopeServer, serverID); err != nil {
			return nil, err
		} else if shared {
			slots = append(slots, &slot{m: m, scope: ScopeServer, scopeID: serverID})
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxChecks)
	for _, sl := range slots {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			st, err := s.refresh(ctx, sl.m, sl.scope, sl.scopeID, true)
			if err != nil {
				s.cfg.Logger.Warn("integration status check failed", "integration", sl.m.ID, "scope", sl.scope, "error", err)
				st, sl.ok, _ = s.cfg.Store.Get(ctx, sl.m.ID, sl.scope, sl.scopeID)
			} else {
				sl.ok = true
			}
			sl.st = st
		}()
	}
	wg.Wait()

	rows := []row{}
	size := len(`{"integrations":[]}`)
	for _, sl := range slots {
		if !sl.ok {
			continue
		}
		r := row{
			ID: sl.m.ID, Name: sl.m.Name, Status: string(sl.st.Status), Identity: opt(sl.st.Identity),
			Installed: opt(sl.st.InstalledVer), Scope: string(sl.scope), Detail: opt(sl.st.Detail),
			CheckedAt: sl.st.CheckedAt.UnixMilli(),
		}
		b, err := json.Marshal(r)
		if err != nil {
			return nil, fmt.Errorf("integration: encoding a row: %w", err)
		}
		if size += len(b) + 1; size > maxResult {
			break
		}
		rows = append(rows, r)
	}
	return struct {
		Integrations []row `json:"integrations"`
	}{rows}, nil
}

// disconnect is integration.disconnect: it runs the manifest's logout command with the
// member's env (the same bound and process-tree kill as status), clears the row to
// installed and re-checks it, so the row ends installed unless the tool still says it is
// signed in. A server-scope connection is only for Owner and Admin (object-level rule: the
// method itself is open to members for their own connections).
func (s *Service) disconnect(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID    string `json:"id"`
		Scope Scope  `json:"scope"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	if p.Scope == ScopeServer && c.Role() < rpc.RoleAdmin {
		return nil, errDenied
	}
	m, ok := s.manifest(p.ID)
	if !ok {
		return nil, errNotFound
	}
	scopeID := c.MemberID()
	if p.Scope == ScopeServer {
		if scopeID, err = s.serverScopeID(ctx); err != nil {
			return nil, err
		}
	}
	if scopeID == "" {
		return nil, errNotFound
	}
	defer s.lock(m.ID, p.Scope, scopeID)()
	prior, had, err := s.cfg.Store.Get(ctx, m.ID, p.Scope, scopeID)
	if err != nil {
		return nil, err
	}
	if !had && p.Scope == ScopeServer {
		return nil, errNotFound
	}
	env, err := s.env(m, p.Scope, scopeID)
	if err != nil {
		return nil, err
	}
	failed := false
	if len(m.Auth.Logout) > 0 {
		r, err := runTool(ctx, s.cfg.Clock, m.Auth.Logout, env)
		if err != nil {
			return nil, err
		}
		if failed = r.startErr != nil || r.timedOut || r.exit != 0; failed {
			s.cfg.Logger.Warn("integration logout failed", "integration", m.ID, "scope", p.Scope, "timed_out", r.timedOut, "exit", r.exit)
		}
	}
	if err := s.cfg.Store.Set(ctx, State{IntegrationID: m.ID, Scope: p.Scope, ScopeID: scopeID, Status: StatusInstalled}); err != nil {
		return nil, err
	}
	next, err := s.check(ctx, m, p.Scope, scopeID, prior, had)
	if err != nil {
		return nil, err
	}
	if failed && next.Status == StatusConnected {
		return nil, errStillConnected
	}
	return struct{}{}, nil
}
