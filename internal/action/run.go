// The runs of task actions: start, log, end, cancel, restart of the server and reading the
// logs. A run has one goroutine, which reads the terminal through an attachment of its own,
// writes the masked log and records the end.
//
// The values of an env file go to the process and to the masker and nowhere else: nothing
// here logs or returns a value or a line of output.
package action

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	maxLogBytes  = 50 << 20
	maxLineBytes = 256 << 10 // a longer line is not kept, because it cannot be masked in parts
	maxEnvBytes  = 1 << 20

	cancelWait   = 10 * time.Second // from the interrupt to the close
	sampleEvery  = 5 * time.Second  // how often it is looked whether the member watches
	viewingFor   = 30 * time.Second // how long a look counts as watching
	logRetention = 30 * 24 * time.Hour
	purgeEvery   = 24 * time.Hour
	pushTimeout  = time.Second
	pushTTL      = time.Hour
	listedRuns   = 100

	runCols, runRows = 80, 24
)

const (
	noteRestart  = "The server restarted.\n"
	noteFull     = "\n[The log is full. Later output is not kept.]\n"
	noteLongLine = "[A line was too long and is not shown.]\n"
	noteGap      = "\n[Some output is missing here.]\n"
	noteUnmasked = "[Some output could not be masked and is not shown.]\n"
)

var (
	errNoRun    = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This run does not exist."}
	errNoLog    = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "The log of this run is no longer kept."}
	errNoRoot   = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This folder does not exist."}
	errRunEnded = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This run has already ended."}
	errOff      = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This feature is turned off on this server."}
	errStopping = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "The server is stopping."}
	errNoShell  = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The shell of this project cannot be used on this server."}
	errBadArg   = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "A value of this action cannot be passed safely to the shell of this project."}
	errNoStart  = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The action could not be started."}
	errTooMany  = &rpc.Error{Code: -32000, DataCode: "resource_exhausted", Message: "Too many terminals are running."}
)

// Run is one run of an action.
type Run struct {
	ID, ProjectID, ActionID, MemberID string
	Environment, Root, Commit         string
	State                             string // running, succeeded, failed or cancelled
	ExitCode                          *int
	TerminalID                        string
	StartedAt                         time.Time
	FinishedAt                        *time.Time
}

// Databases gives a run the local databases of its project.
type Databases interface {
	// Use keeps them awake until done is called.
	Use(projectID string) (done func())
	StartProject(ctx context.Context, projectID string) error
	// LocalEnv is the variables the project file names for them.
	LocalEnv(ctx context.Context, projectID string) (map[string]string, error)
	// Secrets is their passwords, for the masker.
	Secrets(ctx context.Context, projectID string) []string
}

// databasesKey is where the Databases are kept in Service.runs.
type databasesKey struct{}

// SetDatabases sets where runs get their databases. The database service starts after this
// one, so it cannot be part of Config.
func (s *Service) SetDatabases(d Databases) { s.runs.Store(databasesKey{}, d) }

// databaseEnv starts the databases of a project and returns their variables as "KEY=value"
// entries, their passwords and the call that ends the run's use of them. A database that
// cannot start does not stop the run.
func (s *Service) databaseEnv(ctx context.Context, projectID string) (vars, secrets []string, done func()) {
	v, ok := s.runs.Load(databasesKey{})
	if !ok {
		return nil, nil, func() {}
	}
	dbs := v.(Databases)
	done = dbs.Use(projectID)
	if err := dbs.StartProject(ctx, projectID); err != nil {
		s.log.Warn("a database of a run did not start", "project_id", projectID, "error_type", fmt.Sprintf("%T", err))
	}
	values, err := dbs.LocalEnv(ctx, projectID)
	if err != nil {
		s.log.Warn("the database variables of a run were not read", "project_id", projectID, "error_type", fmt.Sprintf("%T", err))
	}
	for name, value := range values {
		vars = append(vars, name+"="+value)
	}
	slices.Sort(vars)
	return vars, dbs.Secrets(ctx, projectID), done
}

// hubKey is where the hub is kept in Service.runs.
type hubKey struct{}

// hub is what the runs of one service keep in memory. mu guards it and the fields of the
// live runs that say so.
type hub struct {
	once sync.Once

	mu      sync.Mutex
	closed  bool // no more goroutines are started
	purging bool
	runs    map[string]*liveRun // by run id
	terms   map[string]*liveRun // by terminal id
	opening int                 // terminals being opened
	early   map[string]terminal.Info
}

// liveRun is a run that is going on.
type liveRun struct {
	id, projectID, memberID, label string

	log    *runLog
	exit   chan terminal.Info // the end of the terminal, once
	done   chan struct{}      // closed when nothing more happens with the run
	dbDone func()             // ends the run's use of the project's databases

	// Guarded by hub.mu.
	terminalID string
	cancelled  bool
	attachment *terminal.Attachment // the daemon's own reader
	readers    map[string]int       // SendLog calls following the run, by member
	seen       time.Time            // when the run's member was last seen watching
}

func (s *Service) hub() *hub {
	v, _ := s.runs.LoadOrStore(hubKey{}, &hub{
		runs: map[string]*liveRun{}, terms: map[string]*liveRun{}, early: map[string]terminal.Info{},
	})
	h := v.(*hub)
	h.once.Do(func() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			<-s.ctx.Done()
			h.mu.Lock()
			defer h.mu.Unlock()
			h.closed = true
		}()
		s.cfg.Terminals.OnExit(func(i terminal.Info) { s.terminalExited(h, i) })
	})
	return h
}

// spawn runs fn in a goroutine that Close waits for. It is false once Close has begun.
func (s *Service) spawn(h *hub, fn func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || s.ctx.Err() != nil {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
	return true
}

// Start records a run of r in root for the caller of by and opens its terminal. The caller
// has passed CheckProtected.
func (s *Service) Start(ctx context.Context, by rpc.Caller, r Resolved, projectID, root string) (Run, error) {
	mainDir, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return Run{}, fmt.Errorf("action: look up the project: %w", err)
	}
	dir := mainDir
	if root != "main" {
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT workdir FROM sessions WHERE id = ? AND project_id = ?`, root, projectID).Scan(&dir)
		if errors.Is(err, sql.ErrNoRows) {
			return Run{}, errNoRoot
		}
		if err != nil {
			return Run{}, fmt.Errorf("action: look up the session: %w", err)
		}
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return Run{}, errNoRoot
	}

	// Read once, from the main checkout, also for a session's worktree.
	var vars []string
	var secrets []string
	if r.Environment != "" && r.EnvFile != "" {
		if vars, secrets, err = envValues(mainDir, r.EnvFile); err != nil {
			return Run{}, err
		}
	}

	// The env file's entries come after the databases', so that an environment's own value is
	// never replaced by the address of a local database.
	dbVars, dbSecrets, dbDone := s.databaseEnv(context.WithoutCancel(ctx), projectID)
	handedOver := false // to the live run, whose end calls dbDone
	defer func() {
		if !handedOver {
			dbDone()
		}
	}()
	vars, secrets = append(dbVars, vars...), append(secrets, dbSecrets...)

	shell, err := worktree.ResolveProjectShell(runtime.GOOS, r.Shell, terminal.Lookups{})
	if err != nil {
		return Run{}, errNoShell
	}
	argv, extra, err := shellCommand(runtime.GOOS, shell, r.Command, r.Args, vars)
	if err != nil {
		return Run{}, err
	}

	run := Run{
		ID: s.cfg.IDs.ULID(), ProjectID: projectID, ActionID: r.ID, MemberID: by.MemberID(),
		Environment: r.Environment, Root: root, Commit: s.runCommit(ctx, by.MemberID(), dir), State: "running",
		StartedAt: time.UnixMilli(s.cfg.Clock.Now().UnixMilli()).UTC(),
	}
	file, err := s.createLog(run.ID)
	if err != nil {
		return Run{}, fmt.Errorf("action: create the log: %w", err)
	}
	lr := &liveRun{
		id: run.ID, projectID: projectID, memberID: run.MemberID, label: r.Label,
		log:  s.newRunLog(file, projectID, run.MemberID, secrets),
		exit: make(chan terminal.Info, 1), done: make(chan struct{}), readers: map[string]int{},
		dbDone: dbDone,
	}
	handedOver = true
	h := s.hub()
	h.mu.Lock()
	h.runs[run.ID] = lr
	h.mu.Unlock()

	// From here the run is recorded also when the request is given up.
	keep := context.WithoutCancel(ctx)
	if _, err := s.cfg.DB.ExecContext(keep, `INSERT INTO action_runs(id, project_id, action_id, member_id, environment, workdir,
		commit_sha, state, started_at) VALUES (?,?,?,?,?,?,?,'running',?)`,
		run.ID, projectID, r.ID, run.MemberID, orNull(r.Environment), dir, orNull(run.Commit), run.StartedAt.UnixMilli()); err != nil {
		s.drop(h, lr, true)
		return Run{}, fmt.Errorf("action: record the run: %w", err)
	}
	if err := s.cfg.Audit.Record(keep, audit.Entry{
		MemberID: run.MemberID, DeviceID: by.DeviceID(), Action: "action.run", Target: r.ID,
		Detail: map[string]string{
			"action": r.ID, "environment": r.Environment, "commit": run.Commit, "project_id": projectID, "run_id": run.ID,
		},
	}); err != nil {
		s.abandon(h, lr)
		return Run{}, fmt.Errorf("action: write the audit entry: %w", err)
	}

	h.mu.Lock()
	h.opening++
	h.mu.Unlock()
	info, err := s.cfg.Terminals.Open(keep, callerOf(run.MemberID, projectID), terminal.OpenRequest{
		Kind: terminal.KindAction, ProjectID: projectID, Title: r.Label, Argv: argv, Cwd: dir,
		Cols: runCols, Rows: runRows, Env: extra,
	})
	h.mu.Lock()
	h.opening--
	early, ended := h.early[info.ID]
	delete(h.early, info.ID)
	if h.opening == 0 {
		clear(h.early)
	}
	if err == nil {
		lr.terminalID = info.ID
		h.terms[info.ID] = lr
	}
	h.mu.Unlock()
	if err != nil {
		s.abandon(h, lr)
		s.log.Warn("an action did not start", "run_id", run.ID, "error_type", fmt.Sprintf("%T", err))
		if errors.Is(err, terminal.ErrResourceExhausted) {
			return Run{}, errTooMany
		}
		return Run{}, errNoStart
	}
	run.TerminalID = info.ID
	if _, err := s.cfg.DB.ExecContext(keep, `UPDATE action_runs SET terminal_id = ? WHERE id = ?`, info.ID, run.ID); err != nil {
		s.log.Warn("the terminal of a run was not recorded", "run_id", run.ID, "error", err)
	}

	att, err := s.cfg.Terminals.Attach(keep, callerOf(run.MemberID, projectID), info.ID,
		terminal.AttachRequest{Cols: runCols, Rows: runRows, Replay: true})
	if err == nil {
		h.mu.Lock()
		lr.attachment = att
		h.mu.Unlock()
		lr.log.write(att.Replay)
	}
	if ended {
		s.sample(h, lr)
		lr.exit <- early
	}
	if err != nil || !s.spawn(h, func() { s.follow(h, lr, att) }) {
		_ = s.cfg.Terminals.Close(keep, callerOf(run.MemberID, projectID), info.ID)
		s.abandon(h, lr)
		return Run{}, errStopping
	}
	h.mu.Lock()
	cancelled := lr.cancelled
	h.mu.Unlock()
	if cancelled {
		s.interrupt(h, lr)
	}
	return run, nil
}

// runCommit is the commit the folder is on, or empty when git cannot tell.
func (s *Service) runCommit(ctx context.Context, memberID, dir string) string {
	runner, err := s.cfg.Git.Runner(ctx, memberID)
	if err != nil {
		return ""
	}
	res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "rev-parse", Args: []string{"--verify", "HEAD"}, ReadOnly: true})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(res.Stdout))
}

// envValues reads the env file name of the main checkout: the "KEY=value" entries for the
// process and the values for the masker. Its error names the file and never a value.
func envValues(mainDir, name string) (vars, values []string, err error) {
	refused := &rpc.Error{Code: -32000, DataCode: "failed_precondition",
		Message: fmt.Sprintf("The env file %s of this environment cannot be read.", name)}
	root, err := confine.OpenRoot(mainDir)
	if err != nil {
		return nil, nil, refused
	}
	defer root.Close()
	f, err := root.Open(path.Clean(name))
	if err != nil {
		return nil, nil, refused
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEnvBytes+1))
	if err != nil || len(data) > maxEnvBytes {
		return nil, nil, refused
	}
	doc, err := env.Parse(data)
	if err != nil {
		return nil, nil, refused
	}
	last := map[string]string{}
	var keys []string
	for _, e := range doc.Entries() {
		if e.Key == "" {
			continue // a line that cannot be read
		}
		if _, ok := last[e.Key]; !ok {
			keys = append(keys, e.Key)
		}
		last[e.Key] = e.Value
	}
	values = []string{} // not nil: the masker reads nil as "cannot tell"
	for _, k := range keys {
		vars = append(vars, k+"="+last[k])
		values = append(values, last[k])
	}
	return vars, values, nil
}

// shellCommand returns the argv that makes the shell run command with each of args as its own
// quoted argument, and the environment of the terminal: vars and what the shell needs.
func shellCommand(goos string, sh terminal.Resolved, command string, args, vars []string) (argv, extra []string, err error) {
	var quote func(string) (string, bool)
	switch {
	case goos == "windows" && sh.ID == "cmd":
		quote = quoteCmd
	case goos == "windows" && sh.ID == "pwsh":
		quote = quotePowerShell
	case goos == "windows", slices.Contains([]string{"sh", "bash", "zsh", "dash", "ash", "ksh"}, sh.ID):
		quote = quotePOSIX
	case sh.ID == "fish":
		quote = quoteFish
	}
	script := strings.TrimRight(command, " \t\r\n")
	for _, a := range args {
		if quote == nil {
			return nil, nil, errBadArg // a shell whose quoting is not known
		}
		q, ok := quote(a)
		if !ok || strings.IndexByte(a, 0) >= 0 {
			return nil, nil, errBadArg
		}
		script += " " + q
	}
	extra = slices.Clone(vars)
	switch {
	case goos != "windows":
		return []string{sh.Path, "-c", script}, extra, nil
	case sh.ID == "cmd":
		if !strings.Contains(script, `"`) {
			return []string{sh.Path, "/d", "/s", "/c", script}, extra, nil
		}
		// The terminal escapes a quote in an argument in a way cmd does not read, so a
		// script with quotes reaches cmd through a variable.
		name := brand.EnvPrefix + "ACTION_COMMAND"
		return []string{sh.Path, "/d", "/c", "%" + name + "%"}, append(extra, name+"="+script), nil
	case sh.ID == "pwsh":
		// -Command ends with 1 for any failure; keep the code of the failed program.
		script += "\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }"
		return []string{sh.Path, "-NoProfile", "-Command", script}, extra, nil
	case sh.ID == "git-bash":
		return []string{sh.Path, "--login", "-c", script}, append(extra, "CHERE_INVOKING=1"), nil
	}
	// WSL: only the variables named in WSLENV reach the Linux side.
	var names []string
	if v := os.Getenv("WSLENV"); v != "" {
		names = append(names, v)
	}
	for _, kv := range vars {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	extra = append(extra, "WSLENV="+strings.Join(names, ":"))
	argv = append([]string{sh.Path}, sh.Args...)
	return append(argv, "--exec", "sh", "-c", script), extra, nil
}

func quotePOSIX(a string) (string, bool) { return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'", true }

func quoteFish(a string) (string, bool) {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(a) + "'", true
}

// quotePowerShell doubles every character PowerShell reads as a single quote. A double quote
// is refused: Windows PowerShell does not hand it to a program unchanged.
func quotePowerShell(a string) (string, bool) {
	r := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")
	return "'" + r.Replace(a) + "'", !strings.Contains(a, `"`)
}

// quoteCmd quotes for cmd and for the program that splits the line again. cmd has no escape
// for a double quote inside quotes, and a line break ends the command.
func quoteCmd(a string) (string, bool) {
	trailing := len(a) - len(strings.TrimRight(a, `\`))
	return `"` + a + strings.Repeat(`\`, trailing) + `"`, !strings.ContainsAny(a, "\"\r\n")
}

// callerOf is the member as the terminal manager sees them.
func callerOf(memberID, projectID string) terminal.Caller {
	return terminal.Caller{
		MemberID: memberID, Role: rpc.RoleMember,
		HasProjectAccess: func(p string) bool { return p == projectID },
	}
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// drop forgets a run that is over, and removes its log when it has no row.
func (s *Service) drop(h *hub, r *liveRun, removeLog bool) {
	r.log.close(false)
	if removeLog {
		_ = os.Remove(s.logPath(r.id))
	}
	h.mu.Lock()
	delete(h.runs, r.id)
	delete(h.terms, r.terminalID)
	h.mu.Unlock()
	if r.dbDone != nil {
		r.dbDone()
	}
	close(r.done)
}

// abandon marks a run that never got going as failed.
func (s *Service) abandon(h *hub, r *liveRun) {
	if _, err := s.cfg.DB.ExecContext(context.Background(),
		`UPDATE action_runs SET state = 'failed', finished_at = ? WHERE id = ? AND state = 'running'`,
		s.cfg.Clock.Now().UnixMilli(), r.id); err != nil {
		s.log.Warn("the end of a run was not recorded", "run_id", r.id, "error", err)
	}
	s.drop(h, r, false)
}

// terminalExited is the OnExit hook. It must return quickly.
func (s *Service) terminalExited(h *hub, i terminal.Info) {
	if i.Kind != terminal.KindAction {
		return
	}
	h.mu.Lock()
	r := h.terms[i.ID]
	if r == nil && h.opening > 0 {
		h.early[i.ID] = i
	}
	h.mu.Unlock()
	if r == nil {
		return
	}
	s.sample(h, r)
	select {
	case r.exit <- i:
	default:
	}
}

// sample notes that the run's member is watching: they follow the log, or their device is
// attached to the terminal besides the daemon's own reader. Nobody else can attach to it.
func (s *Service) sample(h *hub, r *liveRun) {
	h.mu.Lock()
	tid := r.terminalID
	h.mu.Unlock()
	attached := s.cfg.Terminals.Attached(tid)
	h.mu.Lock()
	defer h.mu.Unlock()
	if attached > 1 || r.readers[r.memberID] > 0 {
		r.seen = s.cfg.Clock.Now()
	}
}

// follow writes the output of the run to its log until the terminal has ended, and then
// records the end.
func (s *Service) follow(h *hub, r *liveRun, att *terminal.Attachment) {
	tick := s.cfg.Clock.NewTicker(sampleEvery)
	defer tick.Stop()
	out := att.Output
	var exit *terminal.Info
	for out != nil || exit == nil {
		select {
		case b, ok := <-out:
			if ok {
				r.log.write(b)
			} else {
				out = s.reattach(h, r)
			}
		case i := <-r.exit:
			exit = &i
		case <-tick.C():
			s.sample(h, r)
		case <-s.ctx.Done():
			// The row stays running: Recover marks it at the next start.
			s.detach(h, r)
			r.log.close(true)
			return
		}
	}
	s.finish(h, r, exit.ExitCode)
}

// reattach is called when the daemon's reader was closed. It returns nil when the terminal
// has ended, and keeps the old attachment then, so that the count of the last sample holds.
// Otherwise the reader fell too far behind and is attached again.
func (s *Service) reattach(h *hub, r *liveRun) <-chan []byte {
	h.mu.Lock()
	tid, old := r.terminalID, r.attachment
	h.mu.Unlock()
	att, err := s.cfg.Terminals.Attach(s.ctx, callerOf(r.memberID, r.projectID), tid,
		terminal.AttachRequest{Cols: runCols, Rows: runRows})
	if err != nil {
		return nil
	}
	var first []byte
	select {
	case b, ok := <-att.Output:
		if !ok { // an ended terminal gives a closed output at once
			att.Close()
			return nil
		}
		first = b
	default:
	}
	old.Close()
	h.mu.Lock()
	r.attachment = att
	h.mu.Unlock()
	r.log.note(noteGap)
	r.log.write(first)
	return att.Output
}

func (s *Service) detach(h *hub, r *liveRun) {
	h.mu.Lock()
	att := r.attachment
	h.mu.Unlock()
	if att != nil {
		att.Close()
	}
}

// finish records the end of a run, tells the clients and calls the member back.
func (s *Service) finish(h *hub, r *liveRun, code *int) {
	h.mu.Lock()
	cancelled := r.cancelled
	h.mu.Unlock()
	state := "failed"
	switch {
	case cancelled:
		state = "cancelled"
	case code != nil && *code == 0:
		state = "succeeded"
	}
	var exit any
	if code != nil {
		exit = *code
	}
	r.log.flush()
	// Not cancelled by Close: the end has happened and is recorded.
	if _, err := s.cfg.DB.ExecContext(context.Background(),
		`UPDATE action_runs SET state = ?, exit_code = ?, finished_at = ? WHERE id = ? AND state = 'running'`,
		state, exit, s.cfg.Clock.Now().UnixMilli(), r.id); err != nil {
		s.log.Warn("the end of a run was not recorded", "run_id", r.id, "error", err)
	}
	r.log.close(false)
	if s.cfg.Notifier != nil {
		s.cfg.Notifier.Notify(s.ctx, "action.finished", map[string]any{"run_id": r.id, "state": state, "exit_code": code},
			rpc.Audience{Kind: rpc.AudienceProject, ProjectID: r.projectID})
	}
	s.push(h, r, state)
	s.detach(h, r)
	s.drop(h, r, false)
}

// push tells the member that the run ended, unless they were watching it just now.
func (s *Service) push(h *hub, r *liveRun, state string) {
	h.mu.Lock()
	watching := r.readers[r.memberID] > 0 || !r.seen.IsZero() && s.cfg.Clock.Now().Sub(r.seen) <= viewingFor
	h.mu.Unlock()
	if watching || s.cfg.Push == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, pushTimeout)
	defer cancel()
	devices, err := s.devices(ctx, r.memberID)
	if err != nil {
		s.log.Warn("a push was not sent", "run_id", r.id, "error", err)
		return
	}
	if len(devices) == 0 {
		return
	}
	body := "The action " + map[string]string{"succeeded": "succeeded", "failed": "failed", "cancelled": "was cancelled"}[state]
	var project string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, r.projectID).Scan(&project); err == nil {
		body += " in " + project
	}
	if err := s.cfg.Push.Notify(ctx, devices, "action", push.Content{
		Title: r.label, Body: body + ".", IDs: map[string]string{"project_id": r.projectID, "run_id": r.id},
		Collapse: r.id, TTL: pushTTL,
	}); err != nil {
		s.log.Warn("a push was not sent", "run_id", r.id, "error", err)
	}
}

// devices returns the devices of a member that are not revoked.
func (s *Service) devices(ctx context.Context, memberID string) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM devices WHERE member_id = ? AND revoked_at IS NULL ORDER BY id`, memberID)
	if err != nil {
		return nil, fmt.Errorf("action: read the devices: %w", err)
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("action: read a device: %w", err)
		}
		list = append(list, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("action: read the devices: %w", err)
	}
	return list, nil
}

// Cancel interrupts the run and closes its terminal if it does not end.
func (s *Service) Cancel(ctx context.Context, by rpc.Caller, runID string) error {
	var id, member, state string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id, member_id, state FROM action_runs WHERE id = ?`, runID).Scan(&id, &member, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return errNoRun
	}
	if err != nil {
		return fmt.Errorf("action: look up the run: %w", err)
	}
	own := member == by.MemberID() && by.Role() >= rpc.RoleMember
	if !own && by.Role() < rpc.RoleAdmin {
		return &rpc.Error{Code: -32000, DataCode: "permission_denied", RequiredRole: rpc.RoleAdmin.String(),
			Message: "Only the member who started this run or an admin can cancel it."}
	}
	h := s.hub()
	h.mu.Lock()
	r := h.runs[id]
	if state != "running" || r == nil {
		h.mu.Unlock()
		return errRunEnded
	}
	again := r.cancelled
	r.cancelled = true
	opened := r.attachment != nil
	h.mu.Unlock()
	if !again && opened {
		s.interrupt(h, r) // otherwise Start does it
	}
	return nil
}

// interrupt types Ctrl-C and closes the terminal when the run has not ended in time. The
// close ends the whole process tree.
func (s *Service) interrupt(h *hub, r *liveRun) {
	h.mu.Lock()
	att, tid := r.attachment, r.terminalID
	h.mu.Unlock()
	timer := s.cfg.Clock.NewTimer(cancelWait)
	if err := att.Write([]byte{0x03}); err != nil {
		s.log.Warn("a run was not interrupted", "run_id", r.id, "error_type", fmt.Sprintf("%T", err))
	}
	started := s.spawn(h, func() {
		defer timer.Stop()
		select {
		case <-r.done:
		case <-s.ctx.Done():
		case <-timer.C():
			if err := s.cfg.Terminals.Close(s.ctx, callerOf(r.memberID, r.projectID), tid); err != nil {
				s.log.Warn("the terminal of a run did not close", "run_id", r.id, "error_type", fmt.Sprintf("%T", err))
			}
		}
	})
	if !started {
		timer.Stop()
	}
}

// Runs returns the recent runs of the project, of one action when actionID is not empty.
func (s *Service) Runs(ctx context.Context, projectID, actionID string) ([]Run, error) {
	mainDir, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("action: look up the project: %w", err)
	}
	roots, err := s.sessionRoots(ctx, projectID)
	if err != nil {
		return nil, err
	}
	roots[mainDir] = "main"
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id, action_id, member_id, environment, workdir, commit_sha, state, exit_code,
		terminal_id, started_at, finished_at FROM action_runs WHERE project_id = ? AND (? = '' OR action_id = ?)
		ORDER BY started_at DESC, id DESC LIMIT ?`, projectID, actionID, actionID, listedRuns)
	if err != nil {
		return nil, fmt.Errorf("action: list the runs: %w", err)
	}
	defer rows.Close()
	var list []Run
	for rows.Next() {
		var (
			r                     Run
			dir                   string
			environment, commit   sql.NullString
			terminalID            sql.NullString
			code, started, finish sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.ActionID, &r.MemberID, &environment, &dir, &commit, &r.State, &code,
			&terminalID, &started, &finish); err != nil {
			return nil, fmt.Errorf("action: read a run: %w", err)
		}
		r.ProjectID, r.Environment, r.Commit, r.TerminalID = projectID, environment.String, commit.String, terminalID.String
		// A folder no session names any more is shown as the main checkout.
		if r.Root = roots[dir]; r.Root == "" {
			r.Root = "main"
		}
		if code.Valid {
			c := int(code.Int64)
			r.ExitCode = &c
		}
		r.StartedAt = time.UnixMilli(started.Int64).UTC()
		if finish.Valid {
			at := time.UnixMilli(finish.Int64).UTC()
			r.FinishedAt = &at
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("action: list the runs: %w", err)
	}
	return list, nil
}

// sessionRoots maps the folder of each session of the project to its id, the newest last.
func (s *Service) sessionRoots(ctx context.Context, projectID string) (map[string]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT workdir, id FROM sessions WHERE project_id = ? ORDER BY created_at, id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("action: list the sessions: %w", err)
	}
	defer rows.Close()
	roots := map[string]string{}
	for rows.Next() {
		var dir, id string
		if err := rows.Scan(&dir, &id); err != nil {
			return nil, fmt.Errorf("action: read a session: %w", err)
		}
		roots[dir] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("action: list the sessions: %w", err)
	}
	return roots, nil
}

// Recover marks the runs a restart of the server cut off as failed, deletes the logs that
// are too old and goes on deleting them once a day. With the switch off it does nothing.
func (s *Service) Recover(ctx context.Context) error {
	if !s.cfg.Features.On(feature.Actions) {
		return nil
	}
	h := s.hub()
	ids, err := s.runIDs(ctx, `SELECT id FROM action_runs WHERE state = 'running'`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		h.mu.Lock()
		_, live := h.runs[id]
		h.mu.Unlock()
		if live {
			continue
		}
		if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE action_runs SET state = 'failed', finished_at = ?
			WHERE id = ? AND state = 'running'`, s.cfg.Clock.Now().UnixMilli(), id); err != nil {
			return fmt.Errorf("action: mark a cut off run: %w", err)
		}
		// The table holds no reason, so the log says it.
		if f, err := os.OpenFile(s.logPath(id), os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = io.WriteString(f, "\n"+noteRestart)
			_ = f.Close()
		}
	}
	if err := s.purge(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	purging := h.purging
	h.purging = true
	h.mu.Unlock()
	if purging {
		return nil
	}
	tick := s.cfg.Clock.NewTicker(purgeEvery)
	if !s.spawn(h, func() {
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C():
				if err := s.purge(s.ctx); err != nil {
					s.log.Warn("old run logs were not deleted", "error_type", fmt.Sprintf("%T", err))
				}
			}
		}
	}) {
		tick.Stop()
	}
	return nil
}

// purge deletes the logs of the ended runs that are older than the retention.
func (s *Service) purge(ctx context.Context) error {
	ids, err := s.runIDs(ctx, `SELECT id FROM action_runs WHERE state <> 'running' AND started_at < ?`,
		s.cfg.Clock.Now().Add(-logRetention).UnixMilli())
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := os.Remove(s.logPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("an old run log was not deleted", "run_id", id, "error_type", fmt.Sprintf("%T", err))
		}
	}
	return nil
}

func (s *Service) runIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("action: list runs: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("action: read a run: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("action: list runs: %w", err)
	}
	return ids, nil
}

// SendLog writes the masked log of the run to w for the member memberID: all of it, and for
// a run that is going on what follows until it has ended. The caller has checked the access
// to the project. A slow w holds up only this call.
func (s *Service) SendLog(ctx context.Context, memberID, runID string, w io.Writer) error {
	if !s.cfg.Features.On(feature.Actions) {
		return errOff
	}
	var id string
	var started int64
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id, started_at FROM action_runs WHERE id = ?`, runID).Scan(&id, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return errNoRun
	}
	if err != nil {
		return fmt.Errorf("action: look up the run: %w", err)
	}
	if started < s.cfg.Clock.Now().Add(-logRetention).UnixMilli() {
		return errNoLog
	}
	// Looked up before the file is opened: a run that is not here has its whole log.
	h := s.hub()
	h.mu.Lock()
	r := h.runs[id]
	if r != nil {
		r.readers[memberID]++
		if memberID == r.memberID {
			r.seen = s.cfg.Clock.Now()
		}
	}
	h.mu.Unlock()
	if r != nil {
		defer func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			r.readers[memberID]--
			if memberID == r.memberID {
				r.seen = s.cfg.Clock.Now()
			}
		}()
	}
	f, err := os.Open(s.logPath(id))
	if err != nil {
		return errNoLog
	}
	defer f.Close()
	buf := make([]byte, 32<<10)
	for {
		done, aborted := true, false
		var changed <-chan struct{}
		if r != nil {
			done, aborted, changed = r.log.state()
		}
		for { // to the end of what is there now
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := f.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return fmt.Errorf("action: send the log: %w", werr)
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("action: read the log: %w", err)
			}
		}
		switch {
		case aborted:
			return errStopping
		case done:
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Service) logPath(runID string) string {
	return filepath.Join(s.cfg.DataDir, "logs", "actions", runID+".log")
}

func (s *Service) createLog(runID string) (*os.File, error) {
	name := s.logPath(runID)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// runLog writes the log of one run, masked line by line. One goroutine writes; readers read
// the file and wait on state for more.
type runLog struct {
	// Of the writer only.
	partial  []byte // the line that has not ended yet
	skipping bool   // inside a line that is too long
	mask     func([]byte) []byte

	mu      sync.Mutex
	file    *os.File
	room    int // bytes the file still takes, the closing note not counted
	full    bool
	done    bool
	aborted bool // closed before the run had ended
	changed chan struct{}
}

// newRunLog masks with the values loaded for this run, which stay the same for all of it,
// and with what the masker knows.
func (s *Service) newRunLog(file *os.File, projectID, memberID string, secrets []string) *runLog {
	var maskers []*redact.Masker
	if len(secrets) > 0 {
		own := redact.New()
		own.SetSource("run", func(context.Context, string, string) []string { return secrets })
		maskers = append(maskers, own)
	}
	if s.cfg.Masker != nil {
		maskers = append(maskers, s.cfg.Masker)
	}
	mask := func(p []byte) []byte {
		raw, err := json.Marshal(string(p))
		if err != nil {
			return []byte(noteUnmasked)
		}
		for _, m := range maskers {
			raw = m.Mask(context.Background(), projectID, memberID, raw)
		}
		var text *string
		if json.Unmarshal(raw, &text) != nil || text == nil {
			return []byte(noteUnmasked)
		}
		return []byte(*text)
	}
	// Asks the sources now, so that their answer is there at the first line.
	mask(nil)
	return &runLog{mask: mask, file: file, room: maxLogBytes - len(noteFull), changed: make(chan struct{})}
}

// write takes output and keeps the lines that have ended. A carriage return ends a line too.
func (l *runLog) write(p []byte) {
	if l.isFull() {
		l.partial = nil
		return
	}
	if l.skipping {
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			return
		}
		l.skipping, p = false, p[i+1:]
	}
	l.partial = append(l.partial, p...)
	if i := bytes.LastIndexAny(l.partial, "\r\n"); i >= 0 {
		l.append(l.mask(l.partial[:i+1]))
		l.partial = append(l.partial[:0], l.partial[i+1:]...)
	}
	if len(l.partial) > maxLineBytes {
		l.partial, l.skipping = nil, true
		l.append([]byte(noteLongLine))
	}
}

// flush keeps the last line, which has no end.
func (l *runLog) flush() {
	if len(l.partial) > 0 {
		l.append(l.mask(l.partial))
		l.partial = nil
	}
}

// note adds a line of the server after what is there.
func (l *runLog) note(text string) {
	l.flush()
	l.append([]byte(text))
}

func (l *runLog) isFull() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.full
}

// append writes masked bytes up to the limit and wakes the readers. A full disk must not
// decide how the run ends, so a failed write is not an error.
func (l *runLog) append(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done || l.full {
		return
	}
	n := min(len(p), l.room)
	_, _ = l.file.Write(p[:n])
	l.room -= n
	if n < len(p) {
		l.full = true
		_, _ = io.WriteString(l.file, noteFull)
	}
	close(l.changed)
	l.changed = make(chan struct{})
}

// close ends the log. aborted says that the run goes on without it.
func (l *runLog) close(aborted bool) {
	if aborted {
		l.flush()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return
	}
	l.done, l.aborted = true, aborted
	_ = l.file.Close()
	close(l.changed)
}

// state says whether more will come, and gives a channel that closes when it does.
func (l *runLog) state() (done, aborted bool, changed <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.done, l.aborted, l.changed
}

// target names the project of a run.
func (s *Service) target(ctx context.Context, runID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT project_id FROM action_runs WHERE id = ?`, runID).Scan(&t.ProjectID)
	return t, err
}
