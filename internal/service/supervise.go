package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	stateRunning = "running"
	stateStopped = "stopped"
	stateCrashed = "crashed"

	kindService = "service"

	// healthyAfter without a crash sets the restart counter to 0.
	healthyAfter = 10 * time.Minute
	// stopGrace is how long an interrupted service has before its terminal is closed.
	stopGrace = 10 * time.Second
	// The listening ports are looked for every earlyLook during the first earlyFor of a
	// launch, then every lateLook.
	earlyFor  = time.Minute
	earlyLook = 5 * time.Second
	lateLook  = 30 * time.Second

	lookTimeout = 4 * time.Second
	dialTimeout = 500 * time.Millisecond

	columns, lines = 120, 32
	maxEnvBytes    = 1 << 20
)

// backoffs are the waits before the restarts after a crash. When all are used up, the next
// crash is final.
var backoffs = [...]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

var (
	errNotFound   = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This service does not exist."}
	errNotService = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "This action is not a service."}
	errClosing    = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "The server is stopping."}
	errShell      = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The shell of this project cannot be used."}
	errEnvFile    = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The env file of this action cannot be read."}
	errArgs       = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The parameters of this action cannot be passed to this shell."}
	errTerminals  = &rpc.Error{Code: -32000, DataCode: "resource_exhausted", Message: "Too many terminals are running."}
	errDenied     = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "You cannot start this service."}
)

// Listening returns the TCP ports on which the process pid and the processes it started
// listen, sorted and without doubles. On macOS these are the processes of its process group.
func Listening(pid int) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), lookTimeout)
	defer cancel()
	return listening(ctx, pid)
}

// portSearch is how the supervisor learns about ports.
type portSearch interface {
	tree(ctx context.Context, pid int) ([]int, error) // as Listening
	taken(ctx context.Context, port int) bool         // something listens on the loopback
}

type hostPorts struct{}

func (hostPorts) tree(ctx context.Context, pid int) ([]int, error) {
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	return listening(ctx, pid)
}

func (hostPorts) taken(ctx context.Context, port int) bool {
	d := net.Dialer{Timeout: dialTimeout}
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			_ = c.Close()
			return true
		}
	}
	return false
}

// Databases are the local databases of a project, as a service needs them.
type Databases interface {
	// Use keeps them awake until done is called.
	Use(projectID string) (done func())
	StartProject(ctx context.Context, projectID string) error
	// LocalEnv is the variables the project file names for them.
	LocalEnv(ctx context.Context, projectID string) (map[string]string, error)
}

// databasesKey is where the Databases are kept in supervisor.live.
type databasesKey struct{}

// SetDatabases sets where services get their databases. The database service starts after
// this one, so it cannot be part of Config.
func (s *Service) SetDatabases(d Databases) { s.sup.live.Store(databasesKey{}, d) }

// useDatabases keeps the databases of a project awake until done is called.
func (s *supervisor) useDatabases(projectID string) (done func()) {
	v, ok := s.live.Load(databasesKey{})
	if !ok {
		return func() {}
	}
	return v.(Databases).Use(projectID)
}

// databaseEnv starts the databases of a project and returns their variables as sorted
// "KEY=value" entries. A database that cannot start does not stop the service.
func (s *supervisor) databaseEnv(ctx context.Context, projectID string) []string {
	v, ok := s.live.Load(databasesKey{})
	if !ok {
		return nil
	}
	dbs := v.(Databases)
	if err := dbs.StartProject(ctx, projectID); err != nil {
		s.log.Warn("a database of a service did not start", "project_id", projectID, "error_type", fmt.Sprintf("%T", err))
	}
	values, err := dbs.LocalEnv(ctx, projectID)
	if err != nil {
		s.log.Warn("the database variables of a service were not read", "project_id", projectID, "error_type", fmt.Sprintf("%T", err))
	}
	var vars []string
	for name, value := range values {
		vars = append(vars, name+"="+value)
	}
	slices.Sort(vars)
	return vars
}

// place is where at most one service runs.
type place struct{ projectID, actionID, workdir string }

// unit is one supervised service. Its goroutine (supervise) owns the process from the first
// launch until it closes done. The fields below the channels are guarded by table.mu.
type unit struct {
	place
	id       string
	caller   terminal.Caller
	resolved action.Resolved
	dbDone   func() // ends the unit's use of the databases

	stop     chan struct{} // closed to stop for good
	stopOnce sync.Once
	done     chan struct{}

	exit       <-chan struct{} // the end of the current terminal
	terminalID string
	pid        int
	clash      bool // the declared port was taken when this launch began
	launched   time.Time

	state    string
	port     int
	restarts int

	// What the goroutine waits for, and how often it has looked for ports.
	watching bool
	waiting  time.Duration
	looks    int
}

// table is the state of the supervisor. It is the one value of supervisor.live.
type table struct {
	sup     *supervisor
	ports   portSearch
	resolve func(ctx context.Context, projectID, actionID string) (action.Resolved, error)
	hook    sync.Once

	locks sync.Map // place -> *sync.Mutex: one start or stop of a place at a time

	mu    sync.Mutex
	units map[place]*unit
	exits map[string]chan struct{} // by terminal id, until the unit or the exit has come
}

type tableKey struct{}

func (s *supervisor) table() *table {
	v, _ := s.live.LoadOrStore(tableKey{}, &table{
		sup: s, ports: hostPorts{}, resolve: s.cfg.Actions.Resolve,
		units: map[place]*unit{}, exits: map[string]chan struct{}{},
	})
	t := v.(*table)
	t.hook.Do(func() {
		s.cfg.Terminals.OnExit(func(i terminal.Info) {
			if i.Kind != terminal.KindService || s.ctx.Err() != nil {
				return
			}
			select {
			case t.exitOf(i.ID) <- struct{}{}:
			default:
			}
		})
	})
	return t
}

// exitOf returns the channel that gets the end of a terminal, whichever side asks first.
func (t *table) exitOf(terminalID string) chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.exits[terminalID]
	if c == nil {
		c = make(chan struct{}, 1)
		t.exits[terminalID] = c
	}
	return c
}

func (t *table) forgetExit(terminalID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.exits, terminalID)
}

func (t *table) lock(p place) (unlock func()) {
	v, _ := t.locks.LoadOrStore(p, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// active returns the unit of p while its goroutine runs.
func (t *table) active(p place) *unit {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := t.units[p]
	if u == nil || closed(u.done) {
		return nil
	}
	return u
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (t *table) snapshot(u *unit) Service {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Service{ID: u.id, ActionID: u.actionID, Workdir: u.workdir, State: u.state, Port: u.port}
}

// Running returns the services of the project that are running.
func (s *Service) Running(ctx context.Context, projectID string) ([]Service, error) {
	all, err := s.List(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(v Service) bool { return v.State != stateRunning }), nil
}

// List returns every service of the project, stopped and crashed ones included.
func (s *Service) List(ctx context.Context, projectID string) ([]Service, error) {
	rows, err := s.sup.cfg.DB.QueryContext(ctx, `SELECT id, action_id, workdir, state, port FROM services
		WHERE project_id = ? ORDER BY action_id, workdir`, projectID)
	if err != nil {
		return nil, fmt.Errorf("service: list: %w", err)
	}
	defer rows.Close()
	var out []Service
	for rows.Next() {
		var v Service
		var port sql.NullInt64
		if err := rows.Scan(&v.ID, &v.ActionID, &v.Workdir, &v.State, &port); err != nil {
			return nil, fmt.Errorf("service: list: %w", err)
		}
		v.Port = int(port.Int64)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("service: list: %w", err)
	}
	return out, nil
}

// stored returns the row of a place.
func (s *supervisor) stored(ctx context.Context, p place) (v Service, terminalID string, err error) {
	var port sql.NullInt64
	var term sql.NullString
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT id, state, port, terminal_id FROM services
		WHERE project_id = ? AND action_id = ? AND workdir = ?`, p.projectID, p.actionID, p.workdir).
		Scan(&v.ID, &v.State, &port, &term)
	if errors.Is(err, sql.ErrNoRows) {
		return Service{}, "", errNotFound
	}
	if err != nil {
		return Service{}, "", fmt.Errorf("service: look up: %w", err)
	}
	v.ActionID, v.Workdir, v.Port = p.actionID, p.workdir, int(port.Int64)
	return v, term.String, nil
}

// callerFor is who the terminals of a service belong to. The handler has decided before that
// the member may start it, so restarts need no more than the member's own project.
func callerFor(memberID, projectID string) terminal.Caller {
	return terminal.Caller{
		MemberID: memberID, Role: rpc.RoleMember,
		HasProjectAccess: func(p string) bool { return p == projectID },
	}
}

// Start starts r in root for the caller of by, or returns it when it is running. The caller
// has passed the checks of action.Service.CheckProtected.
func (s *Service) Start(ctx context.Context, by rpc.Caller, r action.Resolved, projectID, root string) (Service, error) {
	if r.Kind != kindService {
		return Service{}, errNotService
	}
	dir, err := s.sup.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return Service{}, err
	}
	t := s.sup.table()
	p := place{projectID, r.ID, dir.Dir}
	defer t.lock(p)()
	if u := t.active(p); u != nil {
		return t.snapshot(u), nil
	}
	return t.begin(ctx, p, callerFor(by.MemberID(), projectID), r)
}

// Stop stops the service of the action in root for good.
func (s *Service) Stop(ctx context.Context, by rpc.Caller, projectID, actionID, root string) (Service, error) {
	dir, err := s.sup.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return Service{}, err
	}
	t := s.sup.table()
	p := place{projectID, actionID, dir.Dir}
	defer t.lock(p)()
	return t.halt(ctx, p)
}

// Restart stops the service of r in root and starts it again.
func (s *Service) Restart(ctx context.Context, by rpc.Caller, r action.Resolved, projectID, root string) (Service, error) {
	if r.Kind != kindService {
		return Service{}, errNotService
	}
	dir, err := s.sup.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return Service{}, err
	}
	t := s.sup.table()
	p := place{projectID, r.ID, dir.Dir}
	defer t.lock(p)()
	if _, err := t.halt(ctx, p); err != nil && !errors.Is(err, errNotFound) {
		return Service{}, err
	}
	return t.begin(ctx, p, callerFor(by.MemberID(), projectID), r)
}

// StopWorkdir stops the services of a folder that is removed.
func (s *Service) StopWorkdir(ctx context.Context, projectID, workdir string) error {
	if !s.sup.cfg.Features.On(feature.Actions) {
		return nil
	}
	rows, err := s.sup.cfg.DB.QueryContext(ctx,
		`SELECT action_id FROM services WHERE project_id = ? AND workdir = ?`, projectID, workdir)
	if err != nil {
		return fmt.Errorf("service: stop a folder: %w", err)
	}
	var ids []string
	for rows.Next() {
		var actionID string
		if err := rows.Scan(&actionID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("service: stop a folder: %w", err)
		}
		ids = append(ids, actionID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("service: stop a folder: %w", err)
	}
	t := s.sup.table()
	var failed []error
	for _, actionID := range ids {
		p := place{projectID, actionID, workdir}
		unlock := t.lock(p)
		_, err := t.halt(ctx, p)
		unlock()
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// StopMember stops the services that a member who is removed has started. They are stopped
// all at once, because each may take its grace period.
func (s *Service) StopMember(ctx context.Context, memberID string) error {
	if !s.sup.cfg.Features.On(feature.Actions) {
		return nil
	}
	rows, err := s.sup.cfg.DB.QueryContext(ctx, `SELECT s.project_id, s.action_id, s.workdir
		FROM services s JOIN terminals t ON t.id = s.terminal_id WHERE t.member_id = ?`, memberID)
	if err != nil {
		return fmt.Errorf("service: stop a member: %w", err)
	}
	var places []place
	for rows.Next() {
		var p place
		if err := rows.Scan(&p.projectID, &p.actionID, &p.workdir); err != nil {
			_ = rows.Close()
			return fmt.Errorf("service: stop a member: %w", err)
		}
		places = append(places, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("service: stop a member: %w", err)
	}
	t := s.sup.table()
	failed := make([]error, len(places))
	var wg sync.WaitGroup
	for i, p := range places {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer t.lock(p)()
			// Another member may have started it again meanwhile.
			theirs, err := t.startedBy(ctx, p, memberID)
			if err == nil && theirs {
				_, err = t.halt(ctx, p)
			}
			failed[i] = err
		}()
	}
	wg.Wait()
	return errors.Join(failed...)
}

// startedBy says whether the service of a place is the member's. The caller holds the lock
// of the place.
func (t *table) startedBy(ctx context.Context, p place, memberID string) (bool, error) {
	if u := t.active(p); u != nil {
		return u.caller.MemberID == memberID, nil
	}
	var n int
	err := t.sup.cfg.DB.QueryRowContext(ctx, `SELECT count(*) FROM services s JOIN terminals t ON t.id = s.terminal_id
		WHERE s.project_id = ? AND s.action_id = ? AND s.workdir = ? AND t.member_id = ?`,
		p.projectID, p.actionID, p.workdir, memberID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("service: stop a member: %w", err)
	}
	return n > 0, nil
}

// Resume starts again the services that were running when the server stopped. One that
// cannot be started is marked crashed. Those of a removed member are left to StopMember.
func (s *Service) Resume(ctx context.Context) error {
	if !s.sup.cfg.Features.On(feature.Actions) {
		return nil
	}
	rows, err := s.sup.cfg.DB.QueryContext(ctx, `SELECT s.id, s.project_id, s.action_id, s.workdir, t.member_id
		FROM services s LEFT JOIN terminals t ON t.id = s.terminal_id LEFT JOIN members m ON m.id = t.member_id
		WHERE s.state = 'running' AND m.removed_at IS NULL`)
	if err != nil {
		return fmt.Errorf("service: resume: %w", err)
	}
	type row struct {
		id     string
		p      place
		member sql.NullString
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.p.projectID, &r.p.actionID, &r.p.workdir, &r.member); err != nil {
			_ = rows.Close()
			return fmt.Errorf("service: resume: %w", err)
		}
		all = append(all, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("service: resume: %w", err)
	}
	t := s.sup.table()
	for _, r := range all {
		if ctx.Err() != nil || s.sup.ctx.Err() != nil {
			return ctx.Err()
		}
		unlock := t.lock(r.p)
		if t.active(r.p) == nil {
			resolved, err := t.resolve(ctx, r.p.projectID, r.p.actionID)
			ok := err == nil && resolved.Kind == kindService && r.member.Valid
			if ok {
				_, err = t.begin(ctx, r.p, callerFor(r.member.String, r.p.projectID), resolved)
				ok = err == nil
			}
			// A shutdown in the middle leaves the row for the next start.
			if !ok && ctx.Err() == nil && s.sup.ctx.Err() == nil {
				s.sup.log.Warn("service not started again", "service", r.id, "action", r.p.actionID)
				if _, uerr := s.sup.cfg.DB.ExecContext(ctx, `UPDATE services SET state = 'crashed', port = NULL, stopped_at = ?
					WHERE id = ?`, s.sup.cfg.Clock.Now().UnixMilli(), r.id); uerr != nil {
					unlock()
					return fmt.Errorf("service: resume: %w", uerr)
				}
				s.sup.notify(r.p.projectID, r.id, stateCrashed, 0)
			}
		}
		unlock()
	}
	return nil
}

// started is one launch of a service.
type started struct {
	terminalID string
	pid        int
	clash      bool
}

// launch opens the terminal of a service. The old process tree of the place has ended.
func (t *table) launch(ctx context.Context, p place, caller terminal.Caller, r action.Resolved) (started, error) {
	s := t.sup
	shell, err := worktree.ResolveProjectShell(runtime.GOOS, r.Shell, terminal.Lookups{})
	if err != nil {
		return started{}, errShell
	}
	args, err := commandArgs(runtime.GOOS, shell, r.Command, r.Args)
	if err != nil {
		return started{}, err
	}
	// Read at every launch: a database can have another port after a restart.
	environment, err := s.environment(ctx, p.projectID, shell, r, s.databaseEnv(ctx, p.projectID))
	if err != nil {
		return started{}, err
	}
	out := started{clash: r.Port > 0 && t.ports.taken(ctx, r.Port)}
	info, err := s.cfg.Terminals.Open(ctx, caller, terminal.OpenRequest{
		Kind: terminal.KindService, ProjectID: p.projectID, Title: r.Label,
		Argv: append([]string{shell.Path}, args...), Cwd: p.workdir, Cols: columns, Rows: lines, Env: environment,
	})
	switch {
	case errors.Is(err, terminal.ErrResourceExhausted):
		return started{}, errTerminals
	case errors.Is(err, terminal.ErrPermissionDenied):
		return started{}, errDenied
	case err != nil:
		return started{}, fmt.Errorf("service: open the terminal: %w", err)
	}
	out.terminalID = info.ID
	var pid sql.NullInt64 // null when the process has ended already
	if err := s.cfg.DB.QueryRowContext(context.WithoutCancel(ctx), `SELECT pid FROM terminals WHERE id = ?`, info.ID).
		Scan(&pid); err != nil {
		s.log.Warn("process of the service not known", "action", r.ID, "error", err)
	}
	out.pid = int(pid.Int64)
	if out.clash {
		s.log.Warn("declared port is taken by something else", "action", r.ID, "port", r.Port)
	}
	return out, nil
}

// environment is the database variables, then the values of the action's env file in the
// main checkout, so that the file wins, and PORT when the action has a port and the file sets
// none. Its errors never carry a value.
func (s *supervisor) environment(ctx context.Context, projectID string, shell terminal.Resolved, r action.Resolved, databases []string) ([]string, error) {
	var out, names []string
	hasPort := false
	set := func(key, entry string) {
		out = append(out, entry)
		if name := key + "/u"; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, entry := range databases {
		key, _, _ := strings.Cut(entry, "=")
		set(key, entry)
	}
	add := func(key, value string) {
		set(key, key+"="+value)
		if key == "PORT" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PORT")) {
			hasPort = true
		}
	}
	if r.EnvFile != "" {
		entries, err := s.envEntries(ctx, projectID, r.EnvFile)
		if err != nil {
			s.log.Warn("env file of a service not read", "action", r.ID)
			return nil, errEnvFile
		}
		for _, e := range entries {
			if e.Key != "" {
				add(e.Key, e.Value)
			}
		}
	}
	if r.Port > 0 && !hasPort {
		add("PORT", strconv.Itoa(r.Port))
	}
	// Only the variables named in WSLENV reach the Linux side.
	if strings.HasPrefix(shell.ID, "wsl:") && len(names) > 0 {
		if v := os.Getenv("WSLENV"); v != "" {
			names = append([]string{v}, names...)
		}
		out = append(out, "WSLENV="+strings.Join(names, ":"))
	}
	return out, nil
}

// envEntries reads an env file of the main checkout. A file that does not exist has none.
func (s *supervisor) envEntries(ctx context.Context, projectID, name string) ([]env.Entry, error) {
	var dir string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir); err != nil {
		return nil, err
	}
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEnvBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxEnvBytes {
		return nil, errEnvFile
	}
	doc, err := env.Parse(data)
	if err != nil {
		return nil, err
	}
	return doc.Entries(), nil
}

// plainArg is an argument that cmd.exe reads as it stands.
var plainArg = regexp.MustCompile(`^[A-Za-z0-9_./:=,@+-]+$`)

// commandArgs returns the arguments that make the shell run command, with each of args as
// its own argument.
func commandArgs(goos string, shell terminal.Resolved, command string, args []string) ([]string, error) {
	pwsh := goos == "windows" && shell.ID == "pwsh"
	cmd := goos == "windows" && shell.ID == "cmd"
	script := command
	for _, a := range args {
		switch {
		case cmd:
			if !plainArg.MatchString(a) {
				return nil, errArgs
			}
		case pwsh:
			// PowerShell ends a single-quoted string at the typographic quotes too.
			for _, q := range []string{"'", "\u2018", "\u2019", "\u201a", "\u201b"} {
				a = strings.ReplaceAll(a, q, q+q)
			}
			a = "'" + a + "'"
		default:
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		script += " " + a
	}
	switch {
	case goos != "windows":
		return []string{"-c", script}, nil
	case cmd:
		return []string{"/d", "/s", "/c", script}, nil
	case shell.ID == "git-bash":
		return []string{"--login", "-c", script}, nil
	case pwsh:
		return []string{"-NoProfile", "-NonInteractive", "-Command", script}, nil
	}
	return append(slices.Clone(shell.Args), "--exec", "sh", "-c", script), nil // WSL
}

// begin launches the service of a place that has no active unit, records it and starts its
// goroutine. The caller holds the lock of the place.
func (t *table) begin(ctx context.Context, p place, caller terminal.Caller, r action.Resolved) (Service, error) {
	s := t.sup
	if s.ctx.Err() != nil {
		return Service{}, errClosing
	}
	_, previous, err := s.stored(ctx, p)
	if err != nil && !errors.Is(err, errNotFound) {
		return Service{}, err
	}
	// The unit uses the databases from before its first launch until its goroutine ends.
	dbDone := s.useDatabases(p.projectID)
	supervised := false
	defer func() {
		if !supervised {
			dbDone()
		}
	}()
	run, err := t.launch(ctx, p, caller, r)
	if err != nil {
		return Service{}, err
	}
	now := s.cfg.Clock.Now()
	u := &unit{
		place: p, caller: caller, resolved: r, dbDone: dbDone, stop: make(chan struct{}), done: make(chan struct{}),
		terminalID: run.terminalID, pid: run.pid, clash: run.clash, launched: now, state: stateRunning,
		exit: t.exitOf(run.terminalID),
	}
	err = s.cfg.DB.QueryRowContext(context.WithoutCancel(ctx), `INSERT INTO services
		(id, project_id, action_id, workdir, state, port, restarts, terminal_id, started_at, stopped_at)
		VALUES (?, ?, ?, ?, 'running', NULL, 0, ?, ?, NULL)
		ON CONFLICT (project_id, action_id, workdir) DO UPDATE SET state = 'running', port = NULL, restarts = 0,
			terminal_id = excluded.terminal_id, started_at = excluded.started_at, stopped_at = NULL
		RETURNING id`,
		s.cfg.IDs.ULID(), p.projectID, p.actionID, p.workdir, run.terminalID, now.UnixMilli()).Scan(&u.id)
	if err != nil {
		t.discard(caller, run.terminalID)
		return Service{}, fmt.Errorf("service: record: %w", err)
	}
	if previous != "" {
		t.discard(caller, previous)
	}

	t.mu.Lock()
	if s.ctx.Err() != nil {
		t.mu.Unlock()
		return Service{}, errClosing // the row stays running and is started again next time
	}
	s.wg.Add(1)
	t.units[p] = u
	t.mu.Unlock()
	out := t.snapshot(u)
	s.notify(p.projectID, u.id, stateRunning, 0)
	supervised = true
	go t.supervise(u)
	return out, nil
}

// discard closes a terminal that is no longer the one of its service, which frees its log.
func (t *table) discard(caller terminal.Caller, terminalID string) {
	// The terminal may belong to another member, who started the service before.
	var owner string
	err := t.sup.cfg.DB.QueryRowContext(t.sup.ctx, `SELECT member_id FROM terminals WHERE id = ?`, terminalID).Scan(&owner)
	if err == nil {
		caller.MemberID = owner
		err = t.sup.cfg.Terminals.Close(t.sup.ctx, caller, terminalID)
	}
	if err != nil {
		t.sup.log.Debug("old terminal of a service not closed", "terminal", terminalID, "error", err)
	}
	t.forgetExit(terminalID)
}

// halt stops the service of a place for good. The caller holds the lock of the place.
func (t *table) halt(ctx context.Context, p place) (Service, error) {
	s := t.sup
	if u := t.active(p); u != nil {
		u.stopOnce.Do(func() { close(u.stop) })
		select {
		case <-u.done:
		case <-ctx.Done():
			return Service{}, ctx.Err()
		}
	}
	v, _, err := s.stored(ctx, p)
	if err != nil {
		return Service{}, err
	}
	if v.State == stateStopped {
		return v, nil
	}
	// A crashed service, or a running one that was not started again yet.
	var restarts int
	err = s.cfg.DB.QueryRowContext(ctx, `UPDATE services SET state = 'stopped', port = NULL, stopped_at = ?
		WHERE id = ? RETURNING restarts`, s.cfg.Clock.Now().UnixMilli(), v.ID).Scan(&restarts)
	if err != nil {
		return Service{}, fmt.Errorf("service: stop: %w", err)
	}
	s.notify(p.projectID, v.ID, stateStopped, restarts)
	v.State, v.Port = stateStopped, 0
	return v, nil
}

func (s *supervisor) notify(projectID, serviceID, state string, restarts int) {
	if s.cfg.Notifier == nil {
		return
	}
	s.cfg.Notifier.Notify(s.ctx, "service.updated",
		map[string]any{"service_id": serviceID, "state": state, "restarts": restarts},
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: projectID})
}

// save writes what the unit is now to its row.
func (t *table) save(u *unit) {
	t.mu.Lock()
	state, port, restarts, terminalID := u.state, u.port, u.restarts, u.terminalID
	t.mu.Unlock()
	var portValue, stopped any
	if port > 0 {
		portValue = port
	}
	if state != stateRunning {
		stopped = t.sup.cfg.Clock.Now().UnixMilli()
	}
	if _, err := t.sup.cfg.DB.ExecContext(context.Background(), `UPDATE services
		SET state = ?, port = ?, restarts = ?, terminal_id = ?, stopped_at = ? WHERE id = ?`,
		state, portValue, restarts, terminalID, stopped, u.id); err != nil {
		t.sup.log.Warn("service not recorded", "service", u.id, "error", err)
	}
}

// change applies fn to the unit, writes it and tells the apps.
func (t *table) change(u *unit, fn func()) {
	t.mu.Lock()
	fn()
	state, restarts := u.state, u.restarts
	t.mu.Unlock()
	t.save(u)
	t.sup.notify(u.projectID, u.id, state, restarts)
}

func (t *table) set(fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn()
}

// ending is why watch returned.
type ending int

const (
	exited ending = iota
	asked
	shutdown
)

// supervise keeps one service running until it is stopped, has crashed for good or the
// server stops. On a server stop the row stays running, for Resume.
func (t *table) supervise(u *unit) {
	defer t.sup.wg.Done()
	defer close(u.done)
	defer u.dbDone() // before done is closed, so a stop returns with the use ended
	alive := true
	for {
		if alive {
			switch t.watch(u) {
			case shutdown:
				return
			case asked:
				t.end(u)
				return
			case exited:
				t.forgetExit(u.terminalID)
			}
		}
		if t.sup.ctx.Err() != nil {
			return
		}
		if closed(u.stop) {
			t.change(u, func() { u.state, u.port = stateStopped, 0 })
			return
		}
		if u.restarts >= len(backoffs) { // only this goroutine writes restarts
			t.change(u, func() { u.state, u.port = stateCrashed, 0 })
			return
		}
		wait := backoffs[u.restarts]
		timer := t.sup.cfg.Clock.NewTimer(wait)
		t.change(u, func() { u.restarts, u.port, u.pid = u.restarts+1, 0, 0 })
		t.set(func() { u.waiting = wait })
		select {
		case <-u.stop:
			timer.Stop()
			t.change(u, func() { u.state = stateStopped })
			return
		case <-t.sup.ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		t.set(func() { u.waiting = 0 })
		alive = t.relaunch(u)
	}
}

// relaunch starts a crashed service again. A failure counts as one more crash, and the log
// of the last run stays.
func (t *table) relaunch(u *unit) bool {
	run, err := t.launch(t.sup.ctx, u.place, u.caller, u.resolved)
	if err != nil {
		t.sup.log.Warn("service not started again", "service", u.id, "action", u.actionID)
		return false
	}
	previous := u.terminalID
	t.change(u, func() {
		u.terminalID, u.pid, u.clash, u.launched = run.terminalID, run.pid, run.clash, t.sup.cfg.Clock.Now()
	})
	u.exit = t.exitOf(run.terminalID)
	t.discard(u.caller, previous)
	return true
}

// lookEvery is how long after a look the next one comes, for a launch that old.
func lookEvery(age time.Duration) time.Duration {
	if age < earlyFor {
		return earlyLook
	}
	return lateLook
}

// watch looks after a launched service until something ends the launch.
func (t *table) watch(u *unit) ending {
	clk := t.sup.cfg.Clock
	look := clk.NewTimer(earlyLook)
	defer look.Stop()
	healthy := clk.NewTimer(healthyAfter)
	defer healthy.Stop()
	t.set(func() { u.watching = true })
	defer t.set(func() { u.watching = false })
	for {
		select {
		case <-u.exit:
			return exited
		case <-u.stop:
			return asked
		case <-t.sup.ctx.Done():
			return shutdown
		case <-look.C():
			t.look(u)
			look.Reset(lookEvery(clk.Now().Sub(u.launched)))
			t.set(func() { u.looks++ })
		case <-healthy.C():
			if u.restarts > 0 {
				t.change(u, func() { u.restarts = 0 })
			}
		}
	}
}

// look finds the port of a running service. The first rule that applies counts: the declared
// port when the service itself listens on it; the declared port when something does and it
// was free at the launch (the listener may be outside the process tree, as with a
// container); the lowest port of the service's own processes; none.
func (t *table) look(u *unit) {
	if u.pid <= 0 {
		return
	}
	own, err := t.ports.tree(t.sup.ctx, u.pid)
	if err != nil {
		t.sup.log.Debug("ports of a service not read", "service", u.id, "error", err)
		return
	}
	declared, port := u.resolved.Port, 0
	switch {
	case declared > 0 && slices.Contains(own, declared):
		port = declared
	case declared > 0 && !u.clash && t.ports.taken(t.sup.ctx, declared):
		port = declared
	case len(own) > 0:
		port = slices.Min(own)
	}
	if port != u.port {
		t.change(u, func() { u.port = port })
	}
}

// end stops a running service as a task is cancelled: an interrupt, then after stopGrace the
// terminal is closed. The row says stopped first, so a server stop in between does not bring
// the service back.
func (t *table) end(u *unit) {
	s := t.sup
	t.set(func() { u.state, u.port = stateStopped, 0 })
	t.save(u)
	// As the owner of the terminal, the only one who may type in it.
	a, err := s.cfg.Terminals.Attach(s.ctx, u.caller, u.terminalID, terminal.AttachRequest{Cols: columns, Rows: lines})
	if err == nil {
		err = a.Write([]byte{3}) // Ctrl-C
		a.Close()
	}
	if err != nil {
		s.log.Debug("service not interrupted", "service", u.id, "error", err)
	}
	grace := s.cfg.Clock.NewTimer(stopGrace)
	defer grace.Stop()
	t.set(func() { u.waiting = stopGrace })
	select {
	case <-u.exit:
	case <-s.ctx.Done():
		return
	case <-grace.C():
		// Close returns once the process tree has ended.
		if err := s.cfg.Terminals.Close(s.ctx, u.caller, u.terminalID); err != nil {
			s.log.Warn("service terminal not closed", "service", u.id, "error", err)
		}
	}
	t.forgetExit(u.terminalID)
	s.notify(u.projectID, u.id, stateStopped, u.restarts)
}
