package terminal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	defaultMaxRunning = 50
	defaultCloseGrace = 3 * time.Second
	endedRowRetention = 7 * 24 * time.Hour
	minSize, maxSize  = 1, 65535
)

var errShutdown = errors.New("terminal: the manager is shut down")

// Manager holds the terminals of one daemon.
type Manager struct {
	db           *sql.DB
	clk          clock.Clock
	log          *slog.Logger
	ids          *id.Generator
	spawner      Spawner
	env          EnvProvider
	goos         string
	lk           Lookups
	maxRunning   int
	maxPerMember int
	grace        time.Duration

	quit     chan struct{} // closed by Shutdown: attachments stop delivering
	quitOnce sync.Once
	wg       sync.WaitGroup // every goroutine of the manager

	mu        sync.Mutex
	onExit    []func(Info)
	closed    bool
	terms     map[string]*term // terminals of this daemon run, ended ones until closed or pruned
	running   int
	perMember map[string]int
}

// OnExit registers fn to run once for every terminal that ends, after its row says exited.
// Info has ID, Kind, State, MemberID, ProjectID, ExitCode and ExitedAt set. fn runs on the
// goroutine that records the end, so it must return quickly (start a goroutine for slow work).
func (m *Manager) OnExit(fn func(Info)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onExit = append(m.onExit, fn)
}

// New opens the manager and, at start, turns every terminals row still 'running' (its
// process died with the previous daemon) into 'exited' with exited_at = now.
func New(cfg Config) (*Manager, error) {
	if cfg.DB == nil || cfg.Spawner == nil {
		return nil, errors.New("terminal: Config needs a DB and a Spawner")
	}
	m := &Manager{
		db: cfg.DB, clk: cfg.Clock, log: cfg.Logger, ids: cfg.IDs, spawner: cfg.Spawner, env: cfg.Env,
		goos: cfg.GOOS, lk: realLookups(cfg.Lookups), maxRunning: cfg.MaxRunning,
		maxPerMember: cfg.MaxPerMember, grace: cfg.CloseGrace,
		quit: make(chan struct{}), terms: map[string]*term{}, perMember: map[string]int{},
	}
	if m.clk == nil {
		m.clk = clock.Real{}
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.ids == nil {
		m.ids = id.NewGenerator(m.clk.Now)
	}
	if m.goos == "" {
		m.goos = runtime.GOOS
	}
	if m.maxRunning <= 0 {
		m.maxRunning = defaultMaxRunning
	}
	if m.grace <= 0 {
		m.grace = defaultCloseGrace
	}
	res, err := m.db.Exec(`UPDATE terminals SET state = 'exited', exited_at = ?, pid = NULL WHERE state = 'running'`,
		m.clk.Now().UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("terminal: fix up running rows: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		m.log.Info("terminal rows of the previous run marked exited", "count", n)
	}
	return m, nil
}

func validSize(cols, rows int) bool {
	return cols >= minSize && cols <= maxSize && rows >= minSize && rows <= maxSize
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArgument, fmt.Sprintf(format, a...))
}

func denied(why string) error { return fmt.Errorf("%w: %s", ErrPermissionDenied, why) }

func validateOpen(req OpenRequest) error {
	switch req.Kind {
	case KindShell:
		if len(req.Argv) > 0 {
			return invalid("a shell terminal takes a shell id, not a command")
		}
	case KindAgent, KindLogin, KindAction, KindService:
		if len(req.Argv) == 0 || req.Argv[0] == "" {
			return invalid("a %s terminal needs a command", req.Kind)
		}
		if req.Shell != "" {
			return invalid("a %s terminal takes no shell id", req.Kind)
		}
	default:
		return invalid("unknown terminal kind %q", string(req.Kind))
	}
	if !validSize(req.Cols, req.Rows) {
		return invalid("size must be %d..%d columns and rows", minSize, maxSize)
	}
	if req.Cwd == "" {
		return invalid("a terminal needs a working directory")
	}
	return nil
}

// Open validates the request and the shell id, enforces the limits, starts the process
// and inserts the row.
func (m *Manager) Open(ctx context.Context, c Caller, req OpenRequest) (Info, error) {
	if c.Role < rpc.RoleMember {
		return Info{}, denied("opening a terminal needs the member role")
	}
	if err := validateOpen(req); err != nil {
		return Info{}, err
	}
	if req.ProjectID != "" {
		if c.Role < rpc.RoleAdmin && (c.HasProjectAccess == nil || !c.HasProjectAccess(req.ProjectID)) {
			return Info{}, denied("no access to this project")
		}
		var one int
		if err := m.db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, req.ProjectID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Info{}, ErrNotFound
			}
			return Info{}, fmt.Errorf("terminal: look up project: %w", err)
		}
	}
	var shell Resolved
	if req.Kind == KindShell {
		var err error
		if shell, err = ResolveShell(m.goos, req.Shell, m.lk); err != nil {
			return Info{}, err
		}
	}
	if err := m.reserve(c.MemberID); err != nil {
		return Info{}, err
	}
	started := false
	defer func() {
		if !started {
			m.unreserve(c.MemberID)
		}
	}()
	var env []string
	if m.env != nil {
		var err error
		if env, err = m.env.Env(ctx, c.MemberID, req.Kind); err != nil {
			return Info{}, fmt.Errorf("terminal: member environment: %w", err)
		}
	}
	if len(req.Env) > 0 {
		env = append(slices.Clone(env), req.Env...)
	}
	proc, err := m.spawner.Start(context.WithoutCancel(ctx), SpawnSpec{
		Kind: req.Kind, Shell: shell, Argv: req.Argv, Cwd: req.Cwd, Env: env, Cols: req.Cols, Rows: req.Rows,
	})
	if err != nil {
		return Info{}, fmt.Errorf("terminal: start: %w", err)
	}
	info := Info{
		ID: m.ids.ULID(), Kind: req.Kind, Title: req.Title, State: StateRunning, MemberID: c.MemberID,
		ProjectID: req.ProjectID, Shell: shell.ID, Cwd: req.Cwd, Cols: req.Cols, Rows: req.Rows,
		CreatedAt: time.UnixMilli(m.clk.Now().UnixMilli()).UTC(),
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO terminals(id, member_id, project_id, kind, title, shell, cwd, cols, rows, pid, state, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,'running',?)`,
		info.ID, info.MemberID, nullString(info.ProjectID), string(info.Kind), info.Title, nullString(info.Shell),
		info.Cwd, info.Cols, info.Rows, proc.Pid(), info.CreatedAt.UnixMilli())
	if err != nil {
		discard(proc)
		return Info{}, fmt.Errorf("terminal: record terminal: %w", err)
	}
	t := &term{
		m: m, id: info.ID, owner: info.MemberID, kind: info.Kind, project: info.ProjectID, proc: proc,
		ring: newRing(), subs: map[*sub]struct{}{}, cols: req.Cols, rows: req.Rows,
		readDone: make(chan struct{}), done: make(chan struct{}),
	}
	m.mu.Lock()
	m.terms[t.id] = t
	closed := m.closed
	m.mu.Unlock()
	started = true // from here the waiter goroutine releases the slot when the process ends
	go t.readLoop()
	go t.waitLoop()
	m.log.Info("terminal opened", "terminal", t.id, "kind", string(t.kind), "member", t.owner,
		"project", t.project, "shell", info.Shell, "pid", proc.Pid())
	if closed {
		_ = m.terminate(context.Background(), t)
		return Info{}, errShutdown
	}
	return info, nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// discard ends a process that never became a terminal.
func discard(p Process) {
	_ = p.Signal(os.Kill)
	_, _ = p.Wait()
	_ = p.Close()
}

// reserve takes a running slot and one wg count for each of the terminal's two goroutines.
func (m *Manager) reserve(member string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.closed:
		return errShutdown
	case m.running >= m.maxRunning:
		return fmt.Errorf("%w: %d terminals are running", ErrResourceExhausted, m.running)
	case m.maxPerMember > 0 && m.perMember[member] >= m.maxPerMember:
		return fmt.Errorf("%w: you already have %d terminals running", ErrResourceExhausted, m.perMember[member])
	}
	m.running++
	m.perMember[member]++
	m.wg.Add(2)
	return nil
}

func (m *Manager) unreserve(member string) {
	m.release(member)
	m.wg.Add(-2)
}

// release gives a running slot back.
func (m *Manager) release(member string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running--
	if m.perMember[member]--; m.perMember[member] <= 0 {
		delete(m.perMember, member)
	}
}

// enter counts one more goroutine of the manager, or fails once Shutdown has begun.
func (m *Manager) enter() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.wg.Add(1)
	return true
}

func (m *Manager) term(tid string) *term {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.terms[tid]
}

// Attached returns how many attachments the terminal has.
func (m *Manager) Attached(terminalID string) int {
	t := m.term(terminalID)
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.subs)
}

// processLister is a Process that can name the other processes it holds, as the job object
// of a Windows terminal does.
type processLister interface{ Pids() ([]int, error) }

// Processes returns the process ids of the running terminals of a project, sorted and
// without doubles: the first process of each, and the others where the process knows them.
// An empty projectID returns nothing. It is for the daemon's own use.
func (m *Manager) Processes(projectID string) ([]int, error) {
	if projectID == "" {
		return nil, nil
	}
	m.mu.Lock()
	var of []*term
	for _, t := range m.terms {
		if t.project == projectID {
			of = append(of, t)
		}
	}
	m.mu.Unlock()
	var out []int
	for _, t := range of {
		t.mu.Lock()
		ended := t.ended
		t.mu.Unlock()
		if ended {
			continue
		}
		pids := []int{t.proc.Pid()}
		if lister, ok := t.proc.(processLister); ok {
			more, err := lister.Pids()
			if errors.Is(err, os.ErrClosed) {
				continue // the terminal closed meanwhile
			}
			if err != nil {
				return nil, fmt.Errorf("terminal: processes of a terminal: %w", err)
			}
			pids = append(pids, more...)
		}
		out = append(out, pids...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// forget drops an ended terminal from memory and frees its scrollback.
func (m *Manager) forget(t *term) {
	m.mu.Lock()
	delete(m.terms, t.id)
	m.mu.Unlock()
	t.mu.Lock()
	t.ring.release()
	t.mu.Unlock()
}

const infoColumns = `id, member_id, project_id, kind, title, shell, cwd, cols, rows, state, exit_code, created_at, exited_at`

type scanner interface{ Scan(dest ...any) error }

func scanInfo(sc scanner) (Info, error) {
	var (
		i                  Info
		project, shell     sql.NullString
		code, created, end sql.NullInt64
		kind, state        string
	)
	if err := sc.Scan(&i.ID, &i.MemberID, &project, &kind, &i.Title, &shell, &i.Cwd, &i.Cols, &i.Rows, &state,
		&code, &created, &end); err != nil {
		return Info{}, err
	}
	i.Kind, i.State, i.ProjectID, i.Shell = Kind(kind), State(state), project.String, shell.String
	if code.Valid {
		c := int(code.Int64)
		i.ExitCode = &c
	}
	i.CreatedAt = time.UnixMilli(created.Int64).UTC()
	if end.Valid {
		i.ExitedAt = time.UnixMilli(end.Int64).UTC()
	}
	return i, nil
}

func (m *Manager) info(ctx context.Context, tid string) (Info, error) {
	i, err := scanInfo(m.db.QueryRowContext(ctx, `SELECT `+infoColumns+` FROM terminals WHERE id = ?`, tid))
	if errors.Is(err, sql.ErrNoRows) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, fmt.Errorf("terminal: look up terminal: %w", err)
	}
	return i, nil
}

// List returns the terminals the caller may see (projectID "" means all of them).
func (m *Manager) List(ctx context.Context, c Caller, projectID string) ([]Info, error) {
	q, args := `SELECT `+infoColumns+` FROM terminals`, []any(nil)
	if projectID != "" {
		q, args = q+` WHERE project_id = ?`, []any{projectID}
	}
	rows, err := m.db.QueryContext(ctx, q+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("terminal: list: %w", err)
	}
	defer rows.Close()
	var out []Info
	for rows.Next() {
		i, err := scanInfo(rows)
		if err != nil {
			return nil, fmt.Errorf("terminal: list: %w", err)
		}
		// Owner and Admin may close any terminal, so they must be able to find it.
		if view, _ := access(c, i); view || c.Role >= rpc.RoleAdmin {
			out = append(out, i)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("terminal: list: %w", err)
	}
	return out, nil
}

// access applies TERMINAL-ACCESS: a member reads and types in their own terminals; others'
// agent terminals can be watched, never typed in; others' shell, login, action and service
// terminals are closed to them. A terminal of a project needs access to that project
// (Owner and Admin have it everywhere).
func access(c Caller, i Info) (view, write bool) {
	if c.Role < rpc.RoleViewer {
		return false, false
	}
	if i.ProjectID != "" && c.Role < rpc.RoleAdmin && (c.HasProjectAccess == nil || !c.HasProjectAccess(i.ProjectID)) {
		return false, false
	}
	if i.MemberID == c.MemberID && c.Role >= rpc.RoleMember {
		return true, true
	}
	return i.Kind == KindAgent, false
}

// Attach attaches a device to a terminal the caller may see.
func (m *Manager) Attach(ctx context.Context, c Caller, terminalID string, req AttachRequest) (*Attachment, error) {
	if !validSize(req.Cols, req.Rows) {
		return nil, invalid("size must be %d..%d columns and rows", minSize, maxSize)
	}
	i, err := m.info(ctx, terminalID)
	if err != nil {
		return nil, err
	}
	view, write := access(c, i)
	if !view {
		return nil, denied("this terminal is not yours to open")
	}
	s := newSub(m, req.Cols, req.Rows)
	a := &Attachment{ReadOnly: !write, s: s}
	if t := m.term(terminalID); t != nil && m.enter() {
		t.mu.Lock()
		if req.Replay {
			a.Replay = t.ring.bytes()
		}
		if !t.ended {
			s.t = t
			t.subs[s] = struct{}{}
			t.mu.Unlock()
			a.Output = s.out
			go s.pump()
			return a, nil
		}
		t.mu.Unlock()
		m.wg.Done()
	}
	// An ended terminal (or one this daemon run does not hold) has no more output.
	close(s.out)
	a.Output = s.out
	return a, nil
}

// Close ends a terminal (signal, then os.Kill after CloseGrace) and releases its
// scrollback; closing an exited or already closed terminal returns nil.
func (m *Manager) Close(ctx context.Context, c Caller, terminalID string) error {
	i, err := m.info(ctx, terminalID)
	if err != nil {
		return err
	}
	if !(i.MemberID == c.MemberID && c.Role >= rpc.RoleViewer) && c.Role < rpc.RoleAdmin {
		return denied("this terminal is not yours to close")
	}
	t := m.term(terminalID)
	if t == nil {
		return nil
	}
	if err := m.terminate(ctx, t); err != nil {
		return err
	}
	m.forget(t)
	return nil
}

// terminate signals the process, escalates to os.Kill after the grace period (on the
// injected clock) and returns once the terminal has ended.
func (m *Manager) terminate(ctx context.Context, t *term) error {
	select {
	case <-t.done:
		return nil
	default:
	}
	_ = t.proc.Signal(syscall.SIGHUP) // an error means the process is already gone
	tm := m.clk.NewTimer(m.grace)
	defer tm.Stop()
	select {
	case <-t.done:
		return nil
	case <-tm.C():
	case <-ctx.Done():
		return ctx.Err()
	}
	_ = t.proc.Signal(os.Kill)
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Prune deletes ended rows older than seven days and returns how many. A row that a
// session, an action run or a service still points at stays.
func (m *Manager) Prune(ctx context.Context) (int, error) {
	cutoff := m.clk.Now().Add(-endedRowRetention).UnixMilli()
	rows, err := m.db.QueryContext(ctx, `DELETE FROM terminals
		WHERE state = 'exited' AND exited_at IS NOT NULL AND exited_at < ?
		  AND NOT EXISTS (SELECT 1 FROM sessions WHERE terminal_id = terminals.id)
		  AND NOT EXISTS (SELECT 1 FROM action_runs WHERE terminal_id = terminals.id)
		  AND NOT EXISTS (SELECT 1 FROM services WHERE terminal_id = terminals.id)
		RETURNING id`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("terminal: prune: %w", err)
	}
	defer rows.Close()
	var gone []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return 0, fmt.Errorf("terminal: prune: %w", err)
		}
		gone = append(gone, tid)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("terminal: prune: %w", err)
	}
	for _, tid := range gone {
		if t := m.term(tid); t != nil {
			select {
			case <-t.done:
				m.forget(t)
			default:
			}
		}
	}
	return len(gone), nil
}

// Shutdown ends every running terminal and waits for all goroutines of the manager.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	all := make([]*term, 0, len(m.terms))
	for _, t := range m.terms {
		all = append(all, t)
	}
	m.mu.Unlock()
	var (
		stop sync.WaitGroup
		emu  sync.Mutex
		err  error
	)
	for _, t := range all {
		stop.Add(1)
		go func() {
			defer stop.Done()
			if e := m.terminate(ctx, t); e != nil {
				emu.Lock()
				err = e
				emu.Unlock()
			}
		}()
	}
	stop.Wait()
	m.quitOnce.Do(func() { close(m.quit) })
	waited := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		return ctx.Err()
	}
	return err
}
