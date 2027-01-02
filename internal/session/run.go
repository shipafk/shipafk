// The agent processes of the sessions: start, prompt, interrupt, end, exit and resume.
//
// Each process has a run. A keyed "life" lock per session is held while a run or its end
// changes the session's state, and is never held while waiting for a run's done channel.
// Nothing here logs or returns a prompt, a token or an environment value.
package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	// startWait is for the first start signal of an agent. The very first start on a new
	// machine took longer than ten seconds, and a prompt typed then answers its question.
	startWait   = time.Minute
	confirmWait = 5 * time.Second  // for the hook to report a typed prompt
	submitWait  = time.Second      // for the report of a prompt, before Enter is pressed again
	submitTries = 4                // how often it is pressed again
	sentMemory  = 2 * time.Minute  // how long a typed prompt is remembered
	closeWait   = 15 * time.Second // for a terminal to end

	termCols, termRows = 80, 24
)

// EndReasonConfiguration is the end reason of a row that only carries a configuration
// landing and never had an agent. session.list leaves such a row out, and it is never
// resumed.
const EndReasonConfiguration = "configuration"

var (
	errNotLive      = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This session is not running."}
	errNotResumable = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Only a parked, ended or failed session can be resumed."}
	errFolderGone   = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The folder of this session no longer exists."}
	errSlotTaken    = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Another session already works in the main checkout of this project."}
	errNoProject    = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This project does not exist."}
	errNoAgent      = &rpc.Error{Code: serverError, DataCode: "agent_missing", Message: "The agent is not installed on this server, or its version is too old."}
)

// StartRequest is what a new session is made from. Agent "" is the server's agent.
type StartRequest struct {
	ProjectID, MemberID, Agent, Name, BaseBranch, PermissionMode, Model, Effort, Prompt, ByDevice string

	Isolated bool

	fork *forkPlan // set for a copy of another session
}

// run is one agent process of a session, from before its terminal exists until it is gone.
type run struct {
	id, memberID, projectID string
	adapter                 agent.AgentAdapter

	ctx    context.Context // ends when the run is stopped or its process exits
	cancel context.CancelFunc

	started   chan struct{} // closed at the agent's first start signal
	startOnce sync.Once
	ready     chan struct{} // closed when a prompt may be typed
	done      chan struct{} // closed when the launch opens nothing and moves nothing any more

	typing sync.Mutex // one writer to the terminal at a time

	messages turnMessages // guarded by the session's turn of hook calls
	tools    openTools
	modeSeen bool // the agent has said which permission mode it runs in; guarded by the life lock

	// Guarded by runMu.
	token           *redact.Masker // knows only the run's hook token; nil before there is one
	dbDone          func()         // ends the run's use of the project's databases
	terminalID      string
	stopped, exited bool
	attachment      *terminal.Attachment
	sent            []*sentText
	background      int       // background tasks of the agent's latest report
	backgroundAt    time.Time // when that report came
}

// sentText is a prompt that was typed and may still be reported by the agent's hook.
type sentText struct {
	text, byDevice     string   // text is the member's own
	typed              string   // what went to the terminal: text and the attachment paths
	attachments        []string // ids
	at                 time.Time
	queued             bool
	automatic          bool         // the server sent it, after a restart
	review             *reviewCount // set when it carries comments on lines
	waiting, confirmed bool         // guarded by runMu
	late               int64        // the event that was stored before a report came; guarded by the life lock
	seq                chan int64
}

// ownEvent marks the context of an event this file appends, so that it confirms no prompt.
type ownEvent struct{}

// Databases gives a session the local databases of its project.
type Databases interface {
	// Use keeps them awake until done is called.
	Use(projectID string) (done func())
	StartProject(ctx context.Context, projectID string) error
	// LocalEnv is the variables the project file names for them.
	LocalEnv(ctx context.Context, projectID string) (map[string]string, error)
}

// runState is what the running agent processes keep in memory.
type runState struct {
	databases Databases // guarded by runMu; nil: sessions get none

	beginOnce sync.Once
	admitMu   sync.Mutex // from the limit check to the inserted row

	runMu   sync.Mutex
	closed  bool // no more goroutines are started
	runs    map[string]*run
	opening int                      // terminals being opened
	early   map[string]terminal.Info // ends seen before the terminal's id was known

	lifeMu sync.Mutex
	life   map[string]*eventLock
}

// SetDatabases sets where sessions get their databases. The database service starts after
// this one, so it cannot be part of Config.
func (s *Service) SetDatabases(d Databases) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.databases = d
}

// databaseEnv starts the databases of a run's project, keeps them awake for as long as the
// run lasts and returns their variables. A database that cannot start does not stop the
// session.
func (s *Service) databaseEnv(r *run) []string {
	s.runMu.Lock()
	dbs := s.databases
	s.runMu.Unlock()
	if dbs == nil {
		return nil
	}
	done := dbs.Use(r.projectID)
	s.runMu.Lock()
	r.dbDone = done
	s.runMu.Unlock()
	if err := dbs.StartProject(r.ctx, r.projectID); err != nil {
		s.log.Warn("a database of the session did not start", "session_id", r.id, "error_type", fmt.Sprintf("%T", err))
	}
	vars, err := dbs.LocalEnv(r.ctx, r.projectID)
	if err != nil {
		s.log.Warn("the database variables of the session were not read", "session_id", r.id, "error_type", fmt.Sprintf("%T", err))
	}
	env := make([]string, 0, len(vars))
	for name, value := range vars {
		env = append(env, name+"="+value)
	}
	slices.Sort(env)
	return env
}

// begin connects the service to the terminals, the hooks and its own events, once.
func (s *Service) begin() {
	s.beginOnce.Do(func() {
		s.runMu.Lock()
		s.runs = map[string]*run{}
		s.early = map[string]terminal.Info{}
		s.runMu.Unlock()
		// Counted until it has set closed, so that spawn never adds to a waited group.
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			<-s.ctx.Done()
			s.runMu.Lock()
			s.closed = true
			var attached []*terminal.Attachment
			for _, r := range s.runs {
				if r.attachment != nil {
					attached = append(attached, r.attachment)
				}
			}
			s.runMu.Unlock()
			for _, a := range attached {
				a.Close()
			}
		}()
		s.cfg.Terminals.OnExit(s.terminalExited)
		// A service that answers the hooks itself is set as their handler by the daemon
		// and calls agentStarted.
		if _, own := any(s).(hook.Handler); !own {
			s.cfg.Hooks.SetHandler(startSignal{s})
		}
		s.OnEvent(s.confirmPrompt)
		s.OnEvent(s.turnEnded)
		s.OnState(s.settingsAtRest)
	})
}

// startSignal reads the one thing this file needs of the hooks: that the agent started.
type startSignal struct{ s *Service }

func (h startSignal) Hook(_ context.Context, sessionID string, ev agent.HookEvent) ([]byte, error) {
	if ev.Name == "SessionStart" {
		h.s.agentStarted(sessionID)
	}
	return nil, nil
}

func (s *Service) agentStarted(id string) {
	if r := s.currentRun(id); r != nil {
		r.startOnce.Do(func() { close(r.started) })
	}
}

// spawn runs fn on a goroutine that Close waits for. It reports false once Close began.
func (s *Service) spawn(fn func()) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
	return true
}

func (s *Service) lockLife(id string) func() {
	s.lifeMu.Lock()
	if s.life == nil {
		s.life = map[string]*eventLock{}
	}
	l := s.life[id]
	if l == nil {
		l = &eventLock{}
		s.life[id] = l
	}
	l.users++
	s.lifeMu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.lifeMu.Lock()
		defer s.lifeMu.Unlock()
		if l.users--; l.users == 0 {
			delete(s.life, id)
		}
	}
}

func (s *Service) newRun(v Session, a agent.AgentAdapter) *run {
	r := &run{
		id: v.ID, memberID: v.MemberID, projectID: v.ProjectID, adapter: a,
		started: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{}),
	}
	r.ctx, r.cancel = context.WithCancel(s.ctx)
	return r
}

func (s *Service) addRun(r *run) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.runs[r.id] = r
}

func (s *Service) currentRun(id string) *run {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.runs[id]
}

// knowToken makes hideToken mask the hook token of r. The agent has it in its environment, so
// a tool can print it.
func (s *Service) knowToken(r *run, token string) {
	m := redact.New()
	m.SetSource("hook", func(context.Context, string, string) []string { return []string{token} })
	// Asks the source now, so that its answer is there at the first event.
	m.Mask(r.ctx, r.projectID, r.memberID, json.RawMessage(`""`))
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r.token = m
}

// hideToken masks the hook token of r in raw. r may be nil.
func (s *Service) hideToken(ctx context.Context, r *run, raw json.RawMessage) json.RawMessage {
	if r == nil {
		return raw
	}
	s.runMu.Lock()
	m := r.token
	s.runMu.Unlock()
	if m == nil {
		return raw
	}
	return m.Mask(ctx, r.projectID, r.memberID, raw)
}

// alive says whether r is still the session's run and its process has not been given up.
func (s *Service) alive(r *run) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.runs[r.id] == r && !r.stopped && !r.exited
}

// release forgets the token of r and drops it. closeTerminal also ends the process tree;
// a process that exited by itself keeps its terminal, so that its output can still be read.
func (s *Service) release(r *run, closeTerminal bool) {
	r.cancel()
	s.runMu.Lock()
	r.stopped = true
	terminalID := r.terminalID
	s.runMu.Unlock()
	if closeTerminal && terminalID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), closeWait)
		defer cancel()
		if err := s.cfg.Terminals.Close(ctx, callerOf(r.memberID, r.projectID), terminalID); err != nil {
			s.log.Warn("the agent's terminal did not close", "session_id", r.id, "error", err)
		}
	}
	s.runMu.Lock()
	if s.runs[r.id] == r {
		s.cfg.Hooks.Forget(r.id)
		delete(s.runs, r.id)
	}
	attached := r.attachment
	dbDone := r.dbDone
	r.dbDone = nil
	s.runMu.Unlock()
	if attached != nil {
		attached.Close()
	}
	if dbDone != nil {
		dbDone()
	}
}

// stop ends a run and returns once its process is gone. The caller holds no life lock.
func (s *Service) stop(r *run) {
	s.runMu.Lock()
	r.stopped = true
	s.runMu.Unlock()
	r.cancel()
	<-r.done
	s.release(r, true)
}

// lockStopped takes the life lock of a session. When wanted says so for the session as it
// is, its process is stopped first.
func (s *Service) lockStopped(ctx context.Context, id string, wanted func(State) bool) (Session, func(), error) {
	for {
		unlock := s.lockLife(id)
		v, err := s.Get(ctx, id)
		if err != nil {
			unlock()
			return Session{}, nil, err
		}
		r := s.currentRun(id)
		if r == nil || !wanted(v.State) {
			return v, unlock, nil
		}
		unlock()
		s.stop(r)
	}
}

func over(st State) bool { return st == StateEnded || st == StateFailed }

func callerOf(memberID, projectID string) terminal.Caller {
	return terminal.Caller{
		MemberID: memberID, Role: rpc.RoleMember,
		HasProjectAccess: func(p string) bool { return p == projectID },
	}
}

// newSessionID returns a random UUID, which is also the agent's own session id.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("session: make an id: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func (s *Service) loadProject(ctx context.Context, id string) (worktree.Project, error) {
	p := worktree.Project{ID: id}
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT path, default_branch FROM projects WHERE id = ? AND archived_at IS NULL`, id).
		Scan(&p.Dir, &p.DefaultBranch)
	if errors.Is(err, sql.ErrNoRows) {
		return p, errNoProject
	}
	if err != nil {
		return p, fmt.Errorf("session: read the project: %w", err)
	}
	return p, nil
}

// slotTaken refuses when a session other than id holds the project's in-place slot.
func (s *Service) slotTaken(ctx context.Context, projectID, id string) error {
	var n int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT count(*) FROM sessions
		WHERE project_id = ? AND isolated = 0 AND id <> ? AND state NOT IN ('ended', 'failed')`, projectID, id).Scan(&n); err != nil {
		return fmt.Errorf("session: check the main checkout: %w", err)
	}
	if n > 0 {
		return errSlotTaken
	}
	return nil
}

// Start makes a new session and returns it as soon as its row exists, in the state
// starting. The worktree and the agent follow in the background; a failure there ends the
// session in failed, with the reason.
func (s *Service) Start(ctx context.Context, req StartRequest) (Session, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return Session{}, errUnavailable
	}
	s.begin()
	if err := s.cfg.Auth.Ready(ctx, req.MemberID); err != nil {
		return Session{}, err
	}
	project, err := s.loadProject(ctx, req.ProjectID)
	if err != nil {
		return Session{}, err
	}
	agentID := req.Agent
	if ids := agent.IDs(); agentID == "" && len(ids) > 0 {
		agentID = ids[0]
	}
	adapter, ok := s.cfg.Agents(agentID)
	if !ok {
		return Session{}, errNoAgent
	}
	id, err := newSessionID()
	if err != nil {
		return Session{}, err
	}
	v := Session{
		ID: id, ProjectID: req.ProjectID, MemberID: req.MemberID, Agent: agentID, Name: req.Name,
		Isolated: req.Isolated, PermissionMode: req.PermissionMode, Model: req.Model, Effort: req.Effort,
	}
	if req.fork != nil {
		v.ForkedFrom = req.fork.from.ID
	}
	if !req.Isolated {
		v.Workdir = project.Dir
	}

	s.admitMu.Lock()
	defer s.admitMu.Unlock()
	if err := s.CanStart(ctx); err != nil {
		return Session{}, err
	}
	if !req.Isolated {
		if err := s.slotTaken(ctx, req.ProjectID, id); err != nil {
			return Session{}, err
		}
	}
	// The run is there before the row, so that whoever sees the row can stop it.
	r := s.newRun(v, adapter)
	s.addRun(r)
	stored, err := s.insertRow(ctx, v)
	if err != nil {
		s.release(r, false)
		close(r.done)
		return Session{}, err
	}
	if !s.spawn(func() { s.launch(r, stored, project, req) }) {
		s.release(r, false)
		close(r.done)
		return Session{}, errUnavailable
	}
	return stored, nil
}

// launch is the background half of Start.
func (s *Service) launch(r *run, v Session, project worktree.Project, req StartRequest) {
	err := s.prepare(r, &v, project, req)
	if err == nil && req.fork != nil {
		err = s.noteFork(r.ctx, r.id, req.fork)
	}
	if err == nil {
		err = s.openAgent(r, v, false)
	}
	if err == nil && req.fork != nil && !s.settled(r) && r.ctx.Err() == nil {
		err = precondition(unsettledReason)
	}
	if err != nil {
		close(r.ready)
		close(r.done)
		s.fail(r, s.reason(r.id, err))
		return
	}
	typed, err := s.firstPrompt(r, req)
	close(r.ready)
	close(r.done)
	if err != nil {
		s.fail(r, s.reason(r.id, err))
		return
	}
	if typed != nil {
		if _, err := s.confirm(s.ctx, r, typed); err != nil && s.ctx.Err() == nil {
			s.log.Warn("the first prompt was not recorded", "session_id", r.id, "error", err)
		}
	}
}

// stepError keeps an error that already says what to tell the member; any other one is
// logged and replaced by message.
func (s *Service) stepError(id string, err error, message string) error {
	if told, ok := errors.AsType[*rpc.Error](err); ok {
		return told
	}
	s.log.Warn("a session step failed", "session_id", id, "step", message, "error", err)
	return &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: message}
}

// reason is the end reason of a session that failed with err.
func (s *Service) reason(id string, err error) string {
	if told, ok := errors.AsType[*rpc.Error](err); ok {
		return told.Message
	}
	s.log.Warn("a session failed", "session_id", id, "error", err)
	return "The session could not be started."
}

// prepare makes the folder of a new session. An in-place session uses the main checkout as
// it is: no worktree, no copies and no setup.
func (s *Service) prepare(r *run, v *Session, project worktree.Project, req StartRequest) error {
	if !v.Isolated {
		if info, err := os.Stat(v.Workdir); err != nil || !info.IsDir() {
			return errFolderGone
		}
		return nil
	}
	project.Settings = s.cfg.Settings(project.Dir, s.log)
	var tree worktree.Tree
	var err error
	if f := req.fork; f != nil {
		from := worktree.Tree{Dir: f.from.Workdir, Branch: f.from.Branch, BaseBranch: f.from.BaseBranch, BaseCommit: f.from.BaseCommit}
		tree, err = s.cfg.Worktrees.CreateFrom(r.ctx, project, v.ID, v.Name, from, f.snapshot)
	} else {
		tree, err = s.cfg.Worktrees.Create(r.ctx, project, v.ID, v.Name, req.BaseBranch)
	}
	if err != nil {
		return s.stepError(v.ID, err, "The worktree could not be created.")
	}
	v.Workdir, v.Branch, v.BaseBranch, v.BaseCommit = tree.Dir, tree.Branch, tree.BaseBranch, tree.BaseCommit
	// Stored even when the run was stopped meanwhile, so that the worktree is never lost.
	if _, err := s.cfg.DB.ExecContext(context.WithoutCancel(r.ctx), `UPDATE sessions SET workdir = ?, branch = NULLIF(?, ''),
		base_branch = NULLIF(?, ''), base_commit = NULLIF(?, ''), updated_at = ? WHERE id = ?`,
		v.Workdir, v.Branch, v.BaseBranch, v.BaseCommit, s.cfg.Clock.Now().UnixMilli(), v.ID); err != nil {
		return s.stepError(v.ID, err, "The worktree could not be recorded.")
	}
	env, err := s.cfg.Auth.MemberEnv(r.ctx, v.MemberID)
	if err != nil {
		return s.stepError(v.ID, err, "The member's environment could not be read.")
	}
	warning, err := s.cfg.Worktrees.Prepare(r.ctx, project, tree, env)
	if err != nil {
		return s.stepError(v.ID, err, "The worktree could not be prepared.")
	}
	if warning != "" {
		if err := s.warnSetup(r.ctx, *v, warning); err != nil {
			return s.stepError(v.ID, err, "The setup warning could not be recorded.")
		}
	}
	return nil
}

// warnSetup stores the warning of Prepare, "exit <code>" and then the log tail, as one
// setup_warning event. The setup command can print the env files, so the event is masked.
func (s *Service) warnSetup(ctx context.Context, v Session, warning string) error {
	first, tail, _ := strings.Cut(warning, "\n")
	code, err := strconv.Atoi(strings.TrimPrefix(first, "exit "))
	if err != nil {
		code, tail = -1, warning
	}
	payload, err := json.Marshal(map[string]any{"exit_code": code, "log_tail": tail})
	if err != nil {
		return err
	}
	payload = s.cfg.Masker.Mask(ctx, v.ProjectID, v.MemberID, payload)
	_, err = s.Append(context.WithValue(ctx, ownEvent{}, true), v.ID, agent.Event{Kind: "setup_warning", Payload: payload})
	return err
}

// openAgent issues the hook token, writes the adapter's files and opens the terminal.
func (s *Service) openAgent(r *run, v Session, resume bool) error {
	installed, err := r.adapter.Detect(r.ctx)
	if errors.Is(err, agent.ErrMissing) || errors.Is(err, agent.ErrTooOld) {
		return errNoAgent
	}
	if err != nil {
		return s.stepError(v.ID, err, "The agent could not be checked.")
	}
	token, err := s.cfg.Hooks.Issue(v.ID)
	if err != nil {
		return s.stepError(v.ID, err, "The session's hook token could not be made.")
	}
	s.knowToken(r, token)
	const noSettings = "The agent's settings could not be written."
	program, err := hookProgram()
	if err != nil {
		return s.stepError(v.ID, err, noSettings)
	}
	if _, err := os.Stat(program); err != nil {
		// The session still runs, but nothing it does would reach the member's devices.
		s.log.Warn("the program that the agent's hooks call is missing", "session_id", v.ID, "error", err)
	}
	dir, err := s.sessionDir(v.ID)
	if err != nil {
		return s.stepError(v.ID, err, noSettings)
	}
	spec := agent.SessionSpec{
		SessionID: v.ID, Name: v.Name, Dir: v.Workdir, SettingsPath: filepath.Join(dir, "settings.json"),
		Executable: program, PermissionMode: launchMode(v), Model: v.Model, Effort: v.Effort,
		// The terminal manager adds the member's environment itself.
		Env:          agent.Env{brand.EnvPrefix + "HOOK_TOKEN=" + token},
		AgentVersion: installed.Version,
	}
	files := r.adapter.HookConfig(spec)
	if len(files) == 0 {
		return s.stepError(v.ID, errors.New("session: the adapter gave no settings"), noSettings)
	}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
			return s.stepError(v.ID, err, noSettings)
		}
		if err := os.WriteFile(f.Path, f.Data, f.Mode); err != nil {
			return s.stepError(v.ID, err, noSettings)
		}
	}
	// The agent resumes only a conversation that has a prompt. One without is started again,
	// and a copy without a prompt of its own is copied again.
	prompted := false
	if resume {
		if prompted, err = s.prompted(r.ctx, v.ID); err != nil {
			return s.stepError(v.ID, err, "The session could not be read.")
		}
	}
	var cmd agent.Command
	switch {
	case prompted:
		cmd = r.adapter.ResumeCommand(spec)
	case v.ForkedFrom != "":
		cmd = r.adapter.ForkCommand(v.ForkedFrom, spec)
	default:
		cmd = r.adapter.LaunchCommand(spec)
	}
	if len(cmd.Argv) == 0 {
		return s.stepError(v.ID, errors.New("session: the adapter gave no command"), "The agent cannot be started with these settings.")
	}
	// The adapter's own variables come last, so that they win.
	cmd.Env = append(s.databaseEnv(r), cmd.Env...)
	return s.openTerminal(r, v, cmd)
}

// hookProgram is the path of the command-line program, which every install puts beside the
// daemon. The daemon itself has no hook command.
func hookProgram() (string, error) {
	daemon, err := os.Executable()
	if err != nil {
		return "", err
	}
	name := brand.CLIBinary
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(daemon), name), nil
}

func (s *Service) openTerminal(r *run, v Session, cmd agent.Command) error {
	s.runMu.Lock()
	s.opening++
	s.runMu.Unlock()
	info, err := s.cfg.Terminals.Open(r.ctx, callerOf(v.MemberID, v.ProjectID), terminal.OpenRequest{
		Kind: terminal.KindAgent, ProjectID: v.ProjectID, Title: v.Name, Argv: cmd.Argv, Cwd: cmd.Dir,
		Cols: termCols, Rows: termRows, Env: cmd.Env,
	})
	s.runMu.Lock()
	s.opening--
	var ended terminal.Info
	exited := false
	if err == nil {
		r.terminalID = info.ID
		if ended, exited = s.early[info.ID]; exited {
			r.exited = true
		}
	}
	if s.opening == 0 {
		clear(s.early)
	}
	s.runMu.Unlock()
	switch {
	case errors.Is(err, terminal.ErrResourceExhausted):
		return &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This server is running the most terminals it can."}
	case err != nil:
		return s.stepError(v.ID, err, "The agent could not be started.")
	}
	_, err = s.setRowTerminal(context.WithoutCancel(r.ctx), v.ID, info.ID)
	if exited {
		r.cancel()
		s.spawn(func() { s.exit(r, ended.ExitCode) })
	}
	if err != nil {
		return s.stepError(v.ID, err, "The agent's terminal could not be recorded.")
	}
	return nil
}

// awaitStart waits for the agent's first start signal, at most startWait. An agent that asks
// something first is waited for until its member has answered, and a new one asks several
// things in a row. It reports false when the run was given up.
func (s *Service) awaitStart(r *run) bool {
	timer := s.cfg.Clock.NewTimer(startWait)
	defer timer.Stop()
	late := timer.C()
	asked := make(chan *agent.StartQuestion)
	look, done := context.WithCancel(r.ctx)
	defer done()
	s.spawn(func() { s.watchStart(look, r, asked) })
	var q *agent.StartQuestion
	for {
		if q == nil {
			select {
			case <-r.started:
				return r.ctx.Err() == nil
			case <-r.ctx.Done():
				return false
			case q = <-asked:
			case <-late:
				// Slow to start, unless its question was found just now.
				select {
				case q = <-asked:
				default:
					return r.ctx.Err() == nil
				}
			}
		}
		late = nil // a prompt must not land in the next question
		next, ok := s.answerStart(r, q, asked)
		if !ok {
			return false
		}
		q = next
	}
}

// firstPrompt brings a started agent out of starting: it types the prompt, when there is
// one. A session that was parked, ended or stopped meanwhile is left as it is.
func (s *Service) firstPrompt(r *run, req StartRequest) (*sentText, error) {
	if !s.awaitStart(r) {
		return nil, nil
	}
	unlock := s.lockLife(r.id)
	defer unlock()
	ctx := context.WithoutCancel(r.ctx)
	v, err := s.Get(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if !s.alive(r) || over(v.State) || v.State == StateParked {
		return nil, nil
	}
	if req.Prompt == "" {
		return nil, s.SetState(ctx, r.id, StateAwaitingInput, "")
	}
	typed, err := s.typePrompt(ctx, r, promptSpec{text: req.Prompt, byDevice: req.ByDevice}, req.Prompt, false)
	if err != nil {
		return nil, s.stepError(r.id, err, "The first prompt could not be sent.")
	}
	return typed, s.SetState(ctx, r.id, StateWorking, "")
}

// fail ends a run whose launch did not work, unless someone else has taken the session over.
func (s *Service) fail(r *run, reason string) {
	unlock := s.lockLife(r.id)
	defer unlock()
	if s.ctx.Err() != nil {
		// The daemon is stopping: the session stays as it is for the next start.
		s.release(r, true)
		return
	}
	if !s.alive(r) {
		return
	}
	s.release(r, true)
	v, err := s.Get(s.ctx, r.id)
	if err != nil || over(v.State) || v.State == StateParked {
		return
	}
	s.finish(r.id, StateFailed, reason, reason, nil)
}

// finish writes the session_ended event, moves the session to ended or failed and withdraws
// the approvals it still waits for. The caller holds the life lock.
func (s *Service) finish(id string, to State, endReason, eventReason string, code *int) {
	ctx := context.WithValue(context.Background(), ownEvent{}, true)
	payload, err := json.Marshal(map[string]any{"reason": eventReason, "exit_code": code})
	if err == nil {
		_, err = s.Append(ctx, id, agent.Event{Kind: "session_ended", Payload: payload})
	}
	if err != nil {
		s.log.Warn("the end of a session was not recorded", "session_id", id, "error", err)
	}
	if err := s.SetState(ctx, id, to, endReason); err != nil {
		s.log.Warn("a session was not moved to its end", "session_id", id, "error", err)
	}
	if s.cfg.Approvals != nil {
		s.cfg.Approvals.Withdraw(ctx, id, eventReason)
	}
}

// terminalExited is the terminal exit hook. It returns at once.
func (s *Service) terminalExited(info terminal.Info) {
	if info.Kind != terminal.KindAgent || s.ctx.Err() != nil {
		return
	}
	s.runMu.Lock()
	var found *run
	for _, r := range s.runs {
		if r.terminalID == info.ID {
			found = r
			break
		}
	}
	if found == nil {
		if s.opening > 0 {
			s.early[info.ID] = info
		}
		s.runMu.Unlock()
		return
	}
	if found.stopped || found.exited {
		s.runMu.Unlock()
		return
	}
	found.exited = true
	s.runMu.Unlock()
	found.cancel()
	s.spawn(func() { s.exit(found, info.ExitCode) })
}

// exit records a process that ended by itself: code 0 is ended, anything else is failed.
func (s *Service) exit(r *run, code *int) {
	<-r.done
	unlock := s.lockLife(r.id)
	defer unlock()
	s.runMu.Lock()
	mine := s.runs[r.id] == r && !r.stopped
	s.runMu.Unlock()
	if !mine || s.ctx.Err() != nil {
		return
	}
	s.release(r, false)
	v, err := s.Get(s.ctx, r.id)
	if err != nil || over(v.State) || v.State == StateParked {
		return
	}
	switch {
	case code == nil:
		s.finish(r.id, StateFailed, "exit code unknown", "exit code unknown", nil)
	case *code == 0:
		s.finish(r.id, StateEnded, "", "exited", code)
	default:
		reason := "exit code " + strconv.Itoa(*code)
		s.finish(r.id, StateFailed, reason, reason, code)
	}
}

// liveRun returns the run of a session whose agent can be typed to, waiting for a resumed
// agent to be ready.
func (s *Service) liveRun(ctx context.Context, id string) (*run, Session, error) {
	s.begin()
	v, err := s.Get(ctx, id)
	if err != nil {
		return nil, v, err
	}
	r := s.currentRun(id)
	typable := []State{StateWorking, StateAwaitingApproval, StateAwaitingInput}
	if r == nil || !slices.Contains(typable, v.State) {
		return nil, v, errNotLive
	}
	select {
	case <-r.ready:
	case <-ctx.Done():
		return nil, v, ctx.Err()
	}
	if !s.alive(r) {
		return nil, v, errNotLive
	}
	// The wait may have been long.
	v, err = s.Get(ctx, id)
	return r, v, err
}

// inputAttachment returns the run's one attachment, at the size the terminal has now, so
// that typing never resizes what a viewer sees. The caller holds r.typing.
func (s *Service) inputAttachment(ctx context.Context, r *run) (*terminal.Attachment, error) {
	s.runMu.Lock()
	a, terminalID := r.attachment, r.terminalID
	s.runMu.Unlock()
	caller := callerOf(r.memberID, r.projectID)
	if a == nil {
		var err error
		a, err = s.cfg.Terminals.Attach(ctx, caller, terminalID, terminal.AttachRequest{Cols: termCols, Rows: termRows})
		if err != nil {
			return nil, err
		}
		output := a.Output
		// The output is read and dropped; it ends with the terminal or the attachment.
		if !s.spawn(func() {
			for range output {
			}
		}) {
			a.Close()
			return nil, errUnavailable
		}
		s.runMu.Lock()
		kept := s.runs[r.id] == r && !r.stopped
		if kept {
			r.attachment = a
		}
		s.runMu.Unlock()
		if !kept {
			a.Close()
			return nil, errNotLive
		}
	}
	list, err := s.cfg.Terminals.List(ctx, caller, r.projectID)
	if err != nil {
		return nil, err
	}
	for _, info := range list {
		if info.ID == terminalID {
			if err := a.Resize(info.Cols, info.Rows); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

func (s *Service) write(ctx context.Context, r *run, b []byte) error {
	a, err := s.inputAttachment(ctx, r)
	if err != nil {
		return err
	}
	return a.Write(b)
}

// promptSpec is a prompt as it is sent.
type promptSpec struct {
	text, byDevice string
	attachments    []string // ids
	automatic      bool
	review         *reviewCount
}

// typePrompt types typed, which holds the prompt text and the paths of attachments, and
// remembers the prompt until the hook reports it.
func (s *Service) typePrompt(ctx context.Context, r *run, spec promptSpec, typed string, queued bool) (*sentText, error) {
	r.typing.Lock()
	defer r.typing.Unlock()
	now := s.cfg.Clock.Now()
	p := &sentText{
		text: spec.text, typed: typed, attachments: slices.Clone(spec.attachments), automatic: spec.automatic, review: spec.review,
		byDevice: spec.byDevice, at: now, queued: queued, waiting: true, seq: make(chan int64, 1),
	}
	// Remembered before the write, because the report can come at once.
	s.runMu.Lock()
	r.sent = slices.DeleteFunc(r.sent, func(o *sentText) bool { return !o.waiting && now.Sub(o.at) > sentMemory })
	r.sent = append(r.sent, p)
	s.runMu.Unlock()
	if err := s.write(ctx, r, r.adapter.PromptBytes(typed)); err != nil {
		s.runMu.Lock()
		r.sent = slices.DeleteFunc(r.sent, func(o *sentText) bool { return o == p })
		s.runMu.Unlock()
		return nil, err
	}
	return p, nil
}

// confirm returns the number of the user_prompt event of a typed prompt: the hook's, or one
// appended here, masked as the hook's is, when none comes within confirmWait. That one says
// that the agent has not confirmed the prompt, and a session that only this prompt set to
// work waits for input again.
//
// Enter is pressed again meanwhile. An agent that is still drawing its first screen, or still
// reading an attached picture, keeps the typed text and drops the Enter. This is only for an
// agent that had nothing to do: such an agent reports a prompt before it acts on it, so this
// Enter cannot answer one of its questions.
func (s *Service) confirm(ctx context.Context, r *run, p *sentText) (int64, error) {
	timer := s.cfg.Clock.NewTimer(confirmWait)
	defer timer.Stop()
	var press clock.Timer
	var pressed <-chan time.Time
	stopped := r.ctx.Done()
	if !p.queued {
		press = s.cfg.Clock.NewTimer(submitWait)
		pressed = press.C()
		defer func() { press.Stop() }()
	}
	for tries, waiting := 0, true; waiting; {
		select {
		case seq := <-p.seq:
			return seq, nil
		case <-pressed:
			r.typing.Lock()
			err := s.write(ctx, r, r.adapter.PromptBytes(""))
			r.typing.Unlock()
			if tries++; err != nil || tries == submitTries {
				pressed = nil
				continue
			}
			press = s.cfg.Clock.NewTimer(submitWait)
			pressed = press.C()
		case <-stopped:
			pressed, stopped = nil, nil
		case <-timer.C():
			waiting = false
		case <-s.ctx.Done():
			waiting = false
		}
	}
	// A report is handled under the life lock too, so it comes wholly before or after this.
	unlock := s.lockLife(r.id)
	defer unlock()
	s.runMu.Lock()
	p.waiting = false
	s.runMu.Unlock()
	select {
	case seq := <-p.seq:
		return seq, nil
	default:
	}
	fields := map[string]any{"text": p.text, "unconfirmed": true}
	p.fill(fields)
	payload, err := json.Marshal(fields)
	if err != nil {
		return 0, errEventPayload
	}
	ctx = context.WithoutCancel(ctx)
	payload = s.cfg.Masker.Mask(ctx, r.projectID, r.memberID, s.hideToken(ctx, r, payload))
	seq, err := s.Append(context.WithValue(ctx, ownEvent{}, true), r.id, agent.Event{Kind: "user_prompt", Payload: payload})
	if err != nil {
		return 0, err
	}
	p.late = seq
	if !p.queued && s.alive(r) {
		if v, err := s.Get(ctx, r.id); err == nil && v.State == StateWorking && v.LastSeq == seq {
			if err := s.SetState(ctx, r.id, StateAwaitingInput, ""); err != nil {
				s.log.Warn("a session was not moved back", "session_id", r.id, "error", err)
			}
		}
	}
	return seq, nil
}

// fill puts what the server knows of a prompt into the fields of its event.
func (p *sentText) fill(fields map[string]any) {
	fields["attachments"], fields["queued"], fields["by_device"] = append([]string{}, p.attachments...), p.queued, nil // [] and never null
	if p.byDevice != "" {
		fields["by_device"] = p.byDevice
	}
	if p.automatic {
		fields["automatic"] = true
	}
	if p.review != nil {
		fields["review"] = p.review
	}
}

// confirmPrompt is the OnEvent callback that hands a reported prompt to whoever typed it.
func (s *Service) confirmPrompt(ctx context.Context, v Session, seq int64, ev agent.Event) {
	if ev.Kind != "user_prompt" || ctx.Value(ownEvent{}) != nil {
		return
	}
	var payload struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(ev.Payload, &payload) != nil {
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.runs[v.ID]
	if r == nil {
		return
	}
	for _, p := range r.sent {
		if p.waiting && reports(p, payload.Text) {
			p.waiting, p.confirmed = false, true
			p.seq <- seq
			return
		}
	}
}

// reports says whether the text of a user_prompt event is of the prompt p. The event holds
// what was typed, or already the member's own text. An own text without letters or digits,
// such as the empty one beside an attachment, must be equal, or it would match any such text.
func reports(p *sentText, got string) bool {
	return got == p.text || samePrompt(p.typed, got) || plain(p.text) != "" && samePrompt(p.text, got)
}

// sentPrompt finds the prompt that was typed into a session and that the agent now reports
// as reported: the event is to carry this text and device, not the reported ones.
func (s *Service) sentPrompt(id, reported string) (text, byDevice string, ok bool) {
	if p := s.unconfirmed(id, reported); p != nil {
		return p.text, p.byDevice, true
	}
	return "", "", false
}

// unconfirmed is the remembered prompt of a session that was typed as reported and that no
// event has confirmed, or nil. Only the fields that never change may be read from it.
func (s *Service) unconfirmed(id, reported string) *sentText {
	return s.unconfirmedWith(id, func(p *sentText) bool { return samePrompt(p.typed, reported) })
}

// unconfirmedWith is unconfirmed for the first prompt that matches.
func (s *Service) unconfirmedWith(id string, matches func(*sentText) bool) *sentText {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.runs[id]
	if r == nil {
		return nil
	}
	now := s.cfg.Clock.Now()
	for _, p := range r.sent {
		if !p.confirmed && now.Sub(p.at) <= sentMemory && matches(p) {
			return p
		}
	}
	return nil
}

// pictured says whether got is the agent's report of p with the marks of so many pictures
// taken out. The agent puts a mark in place of the path of a picture, and keeps the path of any
// other file.
func (p *sentText) pictured(got string, pictures int) bool {
	want := p.text
	for path := range strings.SplitSeq(strings.TrimPrefix(p.typed, p.text), "\n") {
		switch {
		case path == "":
		case strings.Contains(got, path):
			want += path
		default:
			pictures--
		}
	}
	return pictures == 0 && samePrompt(want, got)
}

// samePrompt says whether the agent's report of a prompt is of the typed text. The agent
// changes a pasted text a little, so only the ASCII letters and digits are compared, without
// a letter that a combining mark follows.
func samePrompt(sent, got string) bool { return plain(sent) == plain(got) }

func plain(text string) string {
	runes := []rune(text)
	var b strings.Builder
	for i, c := range runes {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (c < '0' || c > '9') {
			continue
		}
		if letter && i+1 < len(runes) && unicode.Is(unicode.Mn, runes[i+1]) {
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Prompt types a prompt into the session's agent and returns the number of its user_prompt
// event. byDevice names the device that sent it.
func (s *Service) Prompt(ctx context.Context, id, text, byDevice string) (int64, error) {
	return s.promptWith(ctx, id, promptSpec{text: text, byDevice: byDevice})
}

// promptWith is Prompt with attachments: each path is typed on its own line after the text.
// The event keeps the text as given and lists the ids, never a path.
func (s *Service) promptWith(ctx context.Context, id string, spec promptSpec) (int64, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return 0, errUnavailable
	}
	r, v, err := s.liveRun(ctx, id)
	if err != nil {
		return 0, err
	}
	full := spec.text
	if len(spec.attachments) > 0 {
		paths, err := s.resolveAttachments(ctx, id, spec.attachments)
		if err != nil {
			return 0, err
		}
		full = strings.Join(paths, "\n")
		if spec.text != "" {
			full = spec.text + "\n" + full
		}
	}
	typed, err := s.typePrompt(ctx, r, spec, full, v.State == StateWorking)
	if err != nil {
		return 0, err
	}
	if err := s.moveAlive(context.WithoutCancel(ctx), r, StateWorking, StateAwaitingInput); err != nil {
		s.log.Warn("a session was not moved to working", "session_id", id, "error", err)
	}
	return s.confirm(ctx, r, typed)
}

// moveAlive moves a session to another state if its process is alive and it is in one of
// from.
func (s *Service) moveAlive(ctx context.Context, r *run, to State, from ...State) error {
	unlock := s.lockLife(r.id)
	defer unlock()
	v, err := s.Get(ctx, r.id)
	if err != nil || !s.alive(r) || !slices.Contains(from, v.State) {
		return err
	}
	return s.SetState(ctx, r.id, to, "")
}

// Interrupt stops the agent's current turn and returns the session's state.
func (s *Service) Interrupt(ctx context.Context, id string) (State, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return "", errUnavailable
	}
	r, _, err := s.liveRun(ctx, id)
	if err != nil {
		return "", err
	}
	r.typing.Lock()
	err = s.write(ctx, r, r.adapter.InterruptBytes())
	r.typing.Unlock()
	if err != nil {
		return "", err
	}
	// The agent reports no end of an interrupted turn that could be waited for.
	ctx = context.WithoutCancel(ctx)
	if err := s.moveAlive(ctx, r, StateAwaitingInput, StateWorking, StateAwaitingApproval); err != nil {
		return "", err
	}
	v, err := s.Get(ctx, id)
	return v.State, err
}

// End stops the session's process tree and sets ended. The worktree and the branch stay. A
// session that already ended or failed is left as it is.
func (s *Service) End(ctx context.Context, id string) (State, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return "", errUnavailable
	}
	s.begin()
	// A caller that gives up must not leave half an end.
	ctx = context.WithoutCancel(ctx)
	v, unlock, err := s.lockStopped(ctx, id, func(st State) bool { return !over(st) })
	if err != nil {
		return "", err
	}
	defer unlock()
	if over(v.State) {
		return v.State, nil
	}
	s.finish(id, StateEnded, "", "ended", nil)
	v, err = s.Get(ctx, id)
	return v.State, err
}

// Resume starts the agent of a parked, ended or failed session again, in the same folder,
// and returns the session's state.
func (s *Service) Resume(ctx context.Context, id string) (State, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return "", errUnavailable
	}
	ctx = context.WithoutCancel(ctx)
	// A configuration row is refused before anything is connected: it never ran, and its
	// end reason never changes.
	if v, err := s.Get(ctx, id); err != nil {
		return "", err
	} else if v.EndReason == EndReasonConfiguration {
		return v.State, errNotResumable
	}
	s.begin()
	resumable := func(st State) bool { return over(st) || st == StateParked }
	v, unlock, err := s.lockStopped(ctx, id, resumable)
	if err != nil {
		return "", err
	}
	defer unlock()
	if !resumable(v.State) {
		return v.State, errNotResumable
	}
	if info, err := os.Stat(v.Workdir); v.Workdir == "" || err != nil || !info.IsDir() {
		return v.State, errFolderGone
	}
	adapter, ok := s.cfg.Agents(v.Agent)
	if !ok {
		return v.State, errNoAgent
	}
	r := s.newRun(v, adapter)
	s.addRun(r)
	abandon := func(err error) (State, error) {
		close(r.ready)
		close(r.done)
		s.release(r, true)
		return v.State, err
	}
	if over(v.State) {
		if !v.Isolated {
			s.admitMu.Lock()
			err = s.slotTaken(ctx, v.ProjectID, id)
			if err == nil {
				err = s.SetState(ctx, id, StateStarting, "")
			}
			s.admitMu.Unlock()
		} else {
			err = s.SetState(ctx, id, StateStarting, "")
		}
		if err != nil {
			return abandon(err)
		}
	}
	if err := s.openAgent(r, v, true); err != nil {
		reason := s.reason(id, err)
		_, _ = abandon(err)
		s.finish(id, StateFailed, reason, reason, nil)
		return StateFailed, err
	}
	err = s.SetState(ctx, id, StateAwaitingInput, "")
	close(r.done)
	s.makeReady(r)
	if err != nil {
		return "", err
	}
	return StateAwaitingInput, nil
}

// makeReady lets prompts through once the agent of r has started and its conversation is
// where the session is.
func (s *Service) makeReady(r *run) {
	if !s.spawn(func() {
		ok := s.settled(r)
		close(r.ready)
		if !ok && r.ctx.Err() == nil {
			s.fail(r, unsettledReason)
		}
	}) {
		close(r.ready)
	}
}
