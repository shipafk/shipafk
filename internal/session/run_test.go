package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	runTokenVar  = brand.EnvPrefix + "HOOK_TOKEN="
	runMemberVar = "RUN_TEST_MEMBER_VAR=1"
)

type runHooks struct {
	mu      sync.Mutex
	n       int
	tokens  map[string]string
	handler hook.Handler
	fail    error
}

func (h *runHooks) Issue(id string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail != nil {
		return "", h.fail
	}
	h.n++
	h.tokens[id] = "secret-token-" + strconv.Itoa(h.n)
	return h.tokens[id], nil
}

func (h *runHooks) Forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.tokens, id)
}

func (h *runHooks) SetHandler(x hook.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handler = x
}

func (h *runHooks) current() hook.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.handler
}

func (h *runHooks) live() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.tokens)
}

type runAuth struct{ ready, env error }

func (a *runAuth) Ready(context.Context, string) error { return a.ready }

func (a *runAuth) MemberEnv(context.Context, string) (agent.Env, error) {
	return agent.Env{runMemberVar}, a.env
}

type runEnv struct{}

func (runEnv) Env(context.Context, string, terminal.Kind) ([]string, error) {
	return []string{runMemberVar}, nil
}

type runTrees struct {
	data string

	mu                    sync.Mutex
	created, removed      int
	prepareEnv            [][]string
	createErr, prepareErr error
	warning               string
	block                 chan struct{} // when set, Prepare waits for it or for its context
	preparing             chan struct{} // gets one value when Prepare blocks

	snapshots  int
	kept       map[int64]string // by the number of an event
	restored   []string         // "from to"
	refuse     error            // of CanRestore
	restoreErr error
	copies     []string // the snapshots that copies were made from
}

func (w *runTrees) Base(context.Context, worktree.Tree) (string, error) { return "base", nil }

func (w *runTrees) Snapshot(context.Context, string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.snapshots++
	return "snap-" + strconv.Itoa(w.snapshots), nil
}

func (w *runTrees) KeepSnapshot(_ context.Context, _ string, seq int64, commit string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.kept == nil {
		w.kept = map[int64]string{}
	}
	w.kept[seq] = commit
	return nil
}

func (w *runTrees) SnapshotOf(_ context.Context, _ string, seq int64) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c, ok := w.kept[seq]; ok {
		return c, nil
	}
	return "", precondition("not kept")
}

func (w *runTrees) CanRestore(context.Context, string, string, string) error { return w.refuse }

func (w *runTrees) Restore(_ context.Context, _, now, to string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.restoreErr != nil {
		return 0, w.restoreErr
	}
	w.restored = append(w.restored, now+" "+to)
	return 2, nil
}

func (w *runTrees) CreateFrom(ctx context.Context, p worktree.Project, id, name string, from worktree.Tree, snapshot string) (worktree.Tree, error) {
	w.mu.Lock()
	w.copies = append(w.copies, snapshot)
	w.mu.Unlock()
	t, err := w.Create(ctx, p, id, name, "")
	t.BaseBranch, t.BaseCommit = from.BaseBranch, from.BaseCommit
	return t, err
}

func (w *runTrees) Create(_ context.Context, p worktree.Project, _, _, base string) (worktree.Tree, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.createErr != nil {
		return worktree.Tree{}, w.createErr
	}
	w.created++
	name := "tree-" + strconv.Itoa(w.created)
	dir := filepath.Join(w.data, "worktrees", p.ID, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return worktree.Tree{}, err
	}
	if base == "" {
		base = p.DefaultBranch
	}
	return worktree.Tree{Dir: dir, Branch: "test/" + name, BaseBranch: base, BaseCommit: "abc123"}, nil
}

func (w *runTrees) Prepare(ctx context.Context, _ worktree.Project, _ worktree.Tree, env []string) (string, error) {
	w.mu.Lock()
	w.prepareEnv = append(w.prepareEnv, slices.Clone(env))
	block, warning, err := w.block, w.warning, w.prepareErr
	w.mu.Unlock()
	if block != nil {
		w.preparing <- struct{}{}
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return warning, err
}

func (w *runTrees) Changed(context.Context, worktree.Tree) ([]string, error) { return nil, nil }

func (w *runTrees) Unlanded(context.Context, worktree.Project, worktree.Tree) ([]string, error) {
	return nil, nil
}

func (w *runTrees) Remove(context.Context, worktree.Project, worktree.Tree, bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removed++
	return nil
}

func (w *runTrees) Overlaps(string) []worktree.Overlap { return nil }

// runAdapter is the stub agent's adapter. The methods it does not need are nil.
type runAdapter struct {
	agent.AgentAdapter
	rewinds   []string // "prompt|skip" of each dialog that was asked for
	rewindErr error
	asks      bool // the first screen asks a question
	unknown   bool // it is one that the adapter does not know
	looked    atomic.Int32
	first     atomic.Pointer[agent.StartQuestion] // what it asks before that, until the test takes it away
	detectErr error
	noCommand bool
	settings  string // when set, where the adapter wants its file
}

func (a *runAdapter) ID() string { return "stub-agent" }

func (a *runAdapter) Detect(context.Context) (agent.Installation, error) {
	return agent.Installation{Path: "stub-agent", Version: "1.0.0"}, a.detectErr
}

// HookConfig puts the program that the hooks are to call in the file.
func (a *runAdapter) HookConfig(spec agent.SessionSpec) []agent.File {
	path := spec.SettingsPath
	if a.settings != "" {
		path = a.settings
	}
	return []agent.File{{Path: path, Data: []byte(spec.Executable), Mode: 0o600}}
}

func (a *runAdapter) command(flag string, spec agent.SessionSpec) agent.Command {
	if a.noCommand {
		return agent.Command{}
	}
	argv := []string{"stub-agent", flag, spec.SessionID}
	for _, v := range []string{spec.PermissionMode, spec.Model, spec.Effort} {
		if v != "" {
			argv = append(argv, v)
		}
	}
	return agent.Command{Argv: argv, Env: spec.Env, Dir: spec.Dir}
}

func (a *runAdapter) LaunchCommand(spec agent.SessionSpec) agent.Command {
	return a.command("--session-id", spec)
}

func (a *runAdapter) ResumeCommand(spec agent.SessionSpec) agent.Command {
	return a.command("--resume", spec)
}

func (a *runAdapter) ForkCommand(from string, spec agent.SessionSpec) agent.Command {
	c := a.command("--fork", spec)
	if len(c.Argv) > 0 {
		c.Argv = append(c.Argv, from)
	}
	return c
}

// StartQuestion is what the test says the first screen asks.
func (a *runAdapter) StartQuestion([]string, string) *agent.StartQuestion {
	if !a.asks {
		return nil
	}
	if q := a.first.Load(); q != nil {
		return q
	}
	if a.unknown {
		a.looked.Add(1)
		return &agent.StartQuestion{}
	}
	return &agent.StartQuestion{Tool: "Trust", Input: json.RawMessage(`{"question":"Trust?"}`), Accept: runDialog{line: "<yes>"}, Refused: "not trusted"}
}

// RewindDialog types one line that says what it was asked for, or fails.
func (a *runAdapter) RewindDialog(prompt string, skip int) agent.Dialog {
	a.rewinds = append(a.rewinds, prompt+"|"+strconv.Itoa(skip))
	return runDialog{"<rewind " + prompt + ">", a.rewindErr}
}

type runDialog struct {
	line string
	err  error
}

func (d runDialog) Open() []byte  { return []byte("<open>") }
func (d runDialog) Leave() []byte { return []byte("<leave>") }
func (d runDialog) Next([]string) ([]byte, bool, bool, error) {
	return []byte(d.line), false, true, d.err
}

func (a *runAdapter) Commands(dir string, env agent.Env) []agent.SlashCommand {
	return []agent.SlashCommand{{Name: "deploy", Description: dir, Source: agent.CommandOfProject}, {Name: "compact", Source: agent.CommandOfAgent}}
}

func (a *runAdapter) PromptBytes(text string) []byte { return []byte(text + "\r") }
func (a *runAdapter) InterruptBytes() []byte         { return []byte{0x1b} }

type runLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *runLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *runLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// runHarness is a service on a real terminal manager whose processes are a stub agent.
type runHarness struct {
	t       *testing.T
	s       *Service
	m       *terminal.Manager
	fake    *terminal.FakeSpawner
	hooks   *runHooks
	auth    *runAuth
	trees   *runTrees
	adapter *runAdapter
	log     *runLog
	data    string
	dirs    map[string]string // project id to main checkout

	// How the stub agent behaves. Set before the start.
	silent    bool // sends no start signal
	reports   bool // reports typed prompts, as the intake of the hooks will
	exitAtRun int  // above 0: exits with this code as soon as it starts
	memory    uint64

	stubs sync.WaitGroup
}

// Start is the terminal.Spawner of the stub agent.
func (h *runHarness) Start(ctx context.Context, spec terminal.SpawnSpec) (terminal.Process, error) {
	p, err := h.fake.Start(ctx, spec)
	if err != nil || len(spec.Argv) < 3 {
		return p, err
	}
	proc, id := p.(*terminal.FakeProcess), spec.Argv[2]
	if h.exitAtRun > 0 {
		proc.Exit(h.exitAtRun)
		return p, nil
	}
	silent, reports, handler := h.silent, h.reports, h.hooks.current()
	h.stubs.Add(1)
	go func() {
		defer h.stubs.Done()
		if !silent && handler != nil {
			_, _ = handler.Hook(context.Background(), id, agent.HookEvent{Name: "SessionStart"})
		}
		seen := 0
		for reports && !proc.Exited() {
			input := string(proc.Input())
			if text, _, ok := strings.Cut(input[seen:], "\r"); ok {
				seen += len(text) + 1
				payload, _ := json.Marshal(map[string]any{"text": text, "attachments": []string{}, "by_device": nil, "queued": false})
				_, _ = h.s.Append(context.Background(), id, agent.Event{Kind: "user_prompt", Payload: payload})
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return p, nil
}

func newRunHarness(t *testing.T, mods ...func(*Config)) *runHarness {
	t.Helper()
	data := t.TempDir()
	db, err := store.Open(filepath.Join(data, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &runHarness{
		t: t, fake: terminal.NewFakeSpawner(), hooks: &runHooks{tokens: map[string]string{}}, auth: &runAuth{},
		trees: &runTrees{data: data, preparing: make(chan struct{}, 8)}, adapter: &runAdapter{}, log: &runLog{},
		data: data, dirs: map[string]string{storeProject: t.TempDir(), storeOther: t.TempDir()}, memory: 8 << 30,
	}
	exec := func(query string, args ...any) {
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, storeMember)
	for i, p := range []string{storeProject, storeOther} {
		exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, 'P', ?, 'main', 1)`,
			p, "p"+strconv.Itoa(i), h.dirs[p])
	}
	logger := slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(h.stubs.Wait)
	h.m, err = terminal.New(terminal.Config{DB: db, Logger: logger, Spawner: h, Env: runEnv{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.m.Shutdown(ctx)
	})
	cfg := Config{
		DB: db, Notifier: &storeNotifier{}, Logger: logger, DataDir: data,
		Features:  feature.New([]string{string(feature.Sessions)}, logger),
		Terminals: h.m, Auth: h.auth, Hooks: h.hooks, Worktrees: h.trees,
		Agents:   func(id string) (agent.AgentAdapter, bool) { return h.adapter, id == "stub-agent" },
		Settings: func(string, *slog.Logger) project.Settings { return project.Settings{} },
		Memory:   func() (uint64, error) { return h.memory, nil },
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	h.s, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.s.Close() })
	h.connect()
	return h
}

// connect makes the service the handler of the hook calls, as the daemon does.
func (h *runHarness) connect() {
	if h.s.cfg.Features.On(feature.Sessions) {
		h.hooks.SetHandler(h.s)
	}
}

func runRequest(projectID, name, prompt string) StartRequest {
	return StartRequest{
		ProjectID: projectID, MemberID: storeMember, Agent: "stub-agent", Name: name, Prompt: prompt, Isolated: true,
	}
}

func (h *runHarness) start(req StartRequest) Session {
	h.t.Helper()
	v, err := h.s.Start(context.Background(), req)
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}

// idle starts a session without a prompt and waits until it waits for input.
func (h *runHarness) idle(name string) Session {
	h.t.Helper()
	v := h.start(runRequest(storeProject, name, ""))
	return h.waitState(v.ID, StateAwaitingInput)
}

func (h *runHarness) until(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (h *runHarness) get(id string) Session {
	h.t.Helper()
	v, err := h.s.Get(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}

func (h *runHarness) waitState(id string, want State) Session {
	h.t.Helper()
	h.until("state "+string(want), func() bool { return h.get(id).State == want })
	return h.get(id)
}

func (h *runHarness) events(id, kind string) []EventRecord {
	h.t.Helper()
	list, err := h.s.Events(context.Background(), id, 0, 0, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return slices.DeleteFunc(list, func(e EventRecord) bool { return e.Kind != kind })
}

// process returns the last process started for a session and what it was started with.
func (h *runHarness) process(id string) (*terminal.FakeProcess, terminal.SpawnSpec) {
	h.t.Helper()
	for i := h.fake.Count() - 1; i >= 0; i-- {
		if spec := h.fake.Spec(i); len(spec.Argv) > 2 && spec.Argv[2] == id {
			return h.fake.Proc(i), spec
		}
	}
	h.t.Fatal("no process for the session")
	return nil, terminal.SpawnSpec{}
}

func (h *runHarness) nothingRuns() {
	h.t.Helper()
	for i := range h.fake.Count() {
		if !h.fake.Proc(i).Exited() {
			h.t.Errorf("process %d still runs", i)
		}
	}
	if n := h.hooks.live(); n != 0 {
		h.t.Errorf("%d hook tokens are still valid", n)
	}
}

func runCode(t *testing.T, err error, code string) {
	t.Helper()
	told, ok := errors.AsType[*rpc.Error](err)
	if !ok || told.DataCode != code {
		t.Fatalf("error = %v, want data code %s", err, code)
	}
}

// runTokens returns the values of the token variable in env. Callers must not print them.
func runTokens(env []string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, runTokenVar); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestF13_1_promptedSessionIsWorkingWithEvents(t *testing.T) {
	h := newRunHarness(t)
	h.reports = true
	v := h.start(runRequest(storeProject, "limiter", "add a limiter"))
	if v.State != StateStarting {
		t.Fatalf("Start returned state %s", v.State)
	}
	h.until("a working session with its events", func() bool {
		return h.get(v.ID).State == StateWorking && len(h.events(v.ID, "user_prompt")) == 1
	})
	proc, _ := h.process(v.ID)
	if string(proc.Input()) != "add a limiter\r" {
		t.Error("the first prompt was not typed once, as the adapter encodes it")
	}
}

func TestF13_2_threeSessionsAreSeparate(t *testing.T) {
	h := newRunHarness(t)
	h.reports = true
	started := []Session{
		h.start(runRequest(storeProject, "one", "first task")),
		h.start(runRequest(storeProject, "two", "second task")),
		h.start(runRequest(storeOther, "three", "third task")),
	}
	seen := map[string]bool{}
	for i, v := range started {
		h.until("the prompt's event", func() bool { return len(h.events(v.ID, "user_prompt")) == 1 })
		got := h.waitState(v.ID, StateWorking)
		for _, own := range []string{"dir " + got.Workdir, "branch " + got.Branch, "terminal " + got.TerminalID} {
			if seen[own] || strings.HasSuffix(own, " ") {
				t.Errorf("session %d: %q is empty or shared", i, own)
			}
			seen[own] = true
		}
		if _, spec := h.process(v.ID); spec.Cwd != got.Workdir {
			t.Errorf("session %d runs in %q, not its worktree", i, spec.Cwd)
		}
		want := []string{"first", "second", "third"}[i]
		if !strings.Contains(string(h.events(v.ID, "user_prompt")[0].Payload), want) {
			t.Errorf("session %d has another session's events", i)
		}
	}
}

func TestF13_4_crashKeepsTheWorktreeAndResumeWorks(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("crash")
	h.hook(v.ID, promptEvent("hello"))
	proc, first := h.process(v.ID)
	proc.Exit(9)
	got := h.waitState(v.ID, StateFailed)
	if got.EndReason != "exit code 9" {
		t.Errorf("end reason = %q", got.EndReason)
	}
	if ended := h.events(v.ID, "session_ended"); len(ended) != 1 || !strings.Contains(string(ended[0].Payload), `"exit_code":9`) {
		t.Error("want one session_ended event with the code")
	}
	if _, err := os.Stat(got.Workdir); err != nil {
		t.Fatalf("the worktree is gone: %v", err)
	}
	h.nothingRuns()

	state, err := h.s.Resume(context.Background(), v.ID)
	if err != nil || state != StateAwaitingInput {
		t.Fatalf("Resume = %s, %v", state, err)
	}
	_, second := h.process(v.ID)
	if second.Argv[1] != "--resume" || second.Cwd != first.Cwd {
		t.Errorf("resume ran %q in %q", second.Argv[1], second.Cwd)
	}
	before, after := runTokens(first.Env), runTokens(second.Env)
	if len(before) != 1 || len(after) != 1 || before[0] == after[0] {
		t.Error("resume must pass exactly one new token")
	}
	again := h.get(v.ID)
	if again.EndReason != "" || !again.EndedAt.IsZero() || again.TerminalID == got.TerminalID {
		t.Error("a resumed session keeps the end or the terminal of the old one")
	}
}

func TestF13_cleanExitEndsTheSession(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("clean")
	proc, _ := h.process(v.ID)
	proc.Exit(0)
	h.waitState(v.ID, StateEnded)
	h.nothingRuns()
}

func TestF13_exitWhileTheTerminalOpens(t *testing.T) {
	h := newRunHarness(t)
	h.exitAtRun = 7
	v := h.start(runRequest(storeProject, "early", "a task"))
	if got := h.waitState(v.ID, StateFailed); got.EndReason != "exit code 7" {
		t.Errorf("end reason = %q", got.EndReason)
	}
	h.nothingRuns()
}

func TestF13_failureAtEachStepOfStart(t *testing.T) {
	boom := errors.New("boom")
	before := map[string]struct {
		code    string
		arrange func(*runHarness)
	}{
		"sign-in": {"agent_not_signed_in", func(h *runHarness) {
			h.auth.ready = &rpc.Error{Code: serverError, DataCode: "agent_not_signed_in", Message: "no"}
		}},
		"limit": {"resource_exhausted", func(h *runHarness) { h.memory = 1 }},
	}
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			c.arrange(h)
			_, err := h.s.Start(context.Background(), runRequest(storeProject, name, "a task"))
			runCode(t, err, c.code)
			list, err := h.s.listRows(context.Background(), "", nil)
			if err != nil || len(list) != 0 || h.fake.Count() != 0 {
				t.Fatal("a refused start left a row or a process")
			}
			h.nothingRuns()
		})
	}

	after := map[string]func(*runHarness){
		"worktree":    func(h *runHarness) { h.trees.createErr = boom },
		"environment": func(h *runHarness) { h.auth.env = boom },
		"prepare":     func(h *runHarness) { h.trees.prepareErr = boom },
		"detect":      func(h *runHarness) { h.adapter.detectErr = agent.ErrMissing },
		"token":       func(h *runHarness) { h.hooks.fail = boom },
		"settings": func(h *runHarness) {
			file := filepath.Join(h.data, "a-file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				h.t.Fatal(err)
			}
			h.adapter.settings = filepath.Join(file, "settings.json")
		},
		"command":  func(h *runHarness) { h.adapter.noCommand = true },
		"terminal": func(h *runHarness) { h.fake.FailWith(boom) },
	}
	for name, breakIt := range after {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			breakIt(h)
			v := h.start(runRequest(storeProject, name, "a task"))
			got := h.waitState(v.ID, StateFailed)
			if got.EndReason == "" {
				t.Error("no reason")
			}
			if got.Workdir != "" {
				if _, err := os.Stat(got.Workdir); err != nil {
					t.Errorf("the worktree was not kept: %v", err)
				}
			}
			h.nothingRuns()
		})
	}
}

func TestF13_worktreeRefusalIsTheReason(t *testing.T) {
	h := newRunHarness(t)
	h.trees.createErr = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The project has no commits."}
	v := h.start(runRequest(storeProject, "empty", ""))
	if got := h.waitState(v.ID, StateFailed); got.EndReason != "The project has no commits." {
		t.Errorf("end reason = %q", got.EndReason)
	}
}

func TestF13_oneInPlaceSessionPerProject(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	req := runRequest(storeProject, "here", "")
	req.Isolated = false
	first := h.start(req)
	got := h.waitState(first.ID, StateAwaitingInput)
	if got.Workdir != h.dirs[storeProject] || got.Branch != "" {
		t.Errorf("an in-place session runs in %q on branch %q", got.Workdir, got.Branch)
	}
	_, err := h.s.Start(ctx, req)
	runCode(t, err, "failed_precondition")
	if h.fake.Count() != 1 || h.trees.created != 0 || len(h.trees.prepareEnv) != 0 {
		t.Error("want one process, no worktree and no setup")
	}

	if _, err := h.s.End(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second := h.start(req)
	h.waitState(second.ID, StateAwaitingInput)
	_, err = h.s.Resume(ctx, first.ID)
	runCode(t, err, "failed_precondition")
	if h.get(first.ID).State != StateEnded {
		t.Error("a refused resume changed the session")
	}
}

func TestF17_4_setupWarningIsOneEvent(t *testing.T) {
	h := newRunHarness(t)
	h.trees.warning = "exit 3\nnpm failed\nsecond line"
	v := h.idle("warned")
	list := h.events(v.ID, "setup_warning")
	if len(list) != 1 {
		t.Fatalf("%d setup_warning events", len(list))
	}
	var payload struct {
		ExitCode int    `json:"exit_code"`
		LogTail  string `json:"log_tail"`
	}
	if err := json.Unmarshal(list[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ExitCode != 3 || payload.LogTail != "npm failed\nsecond line" {
		t.Error("the warning was not split into its code and tail")
	}
}

func TestF17_4_setupWarningIsMasked(t *testing.T) {
	h := newRunHarness(t, intakeMasker())
	h.trees.warning = "exit 3\nKEY=" + intakeSecret + "\nsetup failed"
	v := h.idle("masked warning")
	list := h.events(v.ID, "setup_warning")
	if len(list) != 1 {
		t.Fatalf("%d setup_warning events", len(list))
	}
	if p := string(list[0].Payload); strings.Contains(p, intakeSecret) || !strings.Contains(p, "setup failed") {
		t.Error("the warning holds the value, or lost the rest of the log")
	}
	for _, s := range h.sent() {
		if strings.Contains(string(s.e.Payload), intakeSecret) {
			t.Error("a sent event holds the value")
		}
	}
}

func TestF13_hookTokenReachesOnlyTheAgentProcess(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	first, second := h.idle("first"), h.idle("second")
	var tokens []string
	for _, v := range []Session{first, second} {
		_, spec := h.process(v.ID)
		got := runTokens(spec.Env)
		if len(got) != 1 {
			t.Fatalf("the token variable is there %d times", len(got))
		}
		if !slices.Contains(spec.Env, runMemberVar) {
			t.Error("the member's environment is missing")
		}
		tokens = append(tokens, got[0])
	}
	if tokens[0] == tokens[1] {
		t.Error("two sessions share a token")
	}

	n := h.fake.Count()
	if _, err := h.m.Open(ctx, callerOf(storeMember, storeProject), terminal.OpenRequest{
		Kind: terminal.KindAgent, ProjectID: storeProject, Title: "plain", Argv: []string{"plain"}, Cwd: h.data,
		Cols: 80, Rows: 24,
	}); err != nil {
		t.Fatal(err)
	}
	if len(runTokens(h.fake.Spec(n).Env)) != 0 {
		t.Error("a terminal opened without Env got a token")
	}

	proc, _ := h.process(first.ID)
	proc.Exit(2)
	failed := h.waitState(first.ID, StateFailed)
	if _, err := h.s.Resume(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	_, resumed := h.process(first.ID)
	got := runTokens(resumed.Env)
	if len(got) != 1 || got[0] == tokens[0] {
		t.Fatal("resume did not pass a new token")
	}
	tokens = append(tokens, got[0])

	var rows string
	if err := h.s.cfg.DB.QueryRow(`SELECT group_concat(title || cwd || COALESCE(shell, '')) FROM terminals`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens {
		for i := range h.fake.Count() {
			if strings.Contains(strings.Join(h.fake.Spec(i).Argv, " "), token) {
				t.Error("a token is on a command line")
			}
		}
		if strings.Contains(rows, token) || strings.Contains(failed.EndReason, token) || strings.Contains(h.log.String(), token) {
			t.Error("a token is in a terminals row, an end reason or the log")
		}
	}
	for _, env := range h.trees.prepareEnv {
		if len(runTokens(env)) != 0 {
			t.Error("the setup command got a token")
		}
	}
}

// The daemon has no hook command: a hook that called it would start a second daemon.
func TestF13_hooksCallTheCommandLineProgramBesideTheDaemon(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("limiter")
	dir, err := h.s.sessionDir(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	daemon, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := brand.CLIBinary
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if want := filepath.Join(filepath.Dir(daemon), name); string(got) != want {
		t.Errorf("the hooks call %s, want %s", got, want)
	}
	// There is no such program beside a test binary, and the log has to say so.
	if !strings.Contains(h.log.String(), "the program that the agent's hooks call is missing") {
		t.Error("the missing program is not in the log")
	}
}

func TestF13_firstPromptWaitsAMinuteWithoutAStartSignal(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk })
	h.silent = true
	v := h.start(runRequest(storeProject, "slow", "a task"))
	h.until("the wait", func() bool { return h.fake.Count() == 1 && clk.Pending() == 1 })
	proc, _ := h.process(v.ID)
	clk.Advance(startWait - time.Second)
	if len(proc.Input()) != 0 || h.get(v.ID).State != StateStarting {
		t.Fatal("the prompt was typed too early")
	}
	clk.Advance(time.Second)
	h.waitState(v.ID, StateWorking)
	// Nobody reports the prompt, so Enter is pressed again a few times.
	typed := "a task\r"
	for range submitTries {
		h.until("the wait for the report", func() bool { return clk.Pending() == 2 })
		clk.Advance(submitWait)
		typed += "\r"
		h.until("another Enter", func() bool { return string(proc.Input()) == typed })
	}
	h.until("the last wait for the report", func() bool { return clk.Pending() == 1 })
	clk.Advance(confirmWait)
	h.until("the prompt's event", func() bool { return len(h.events(v.ID, "user_prompt")) == 1 })
	if string(proc.Input()) != typed {
		t.Error("Enter is still pressed after the last try")
	}
}

func TestF14_promptReturnsTheNumberOfTheReportedEvent(t *testing.T) {
	h := newRunHarness(t)
	h.reports = true
	v := h.idle("reported")
	seq, err := h.s.Prompt(context.Background(), v.ID, "do it", "Asha's phone")
	if err != nil {
		t.Fatal(err)
	}
	list := h.events(v.ID, "user_prompt")
	if len(list) != 1 || list[0].Seq != seq {
		t.Fatal("want the one reported event and its number")
	}
	if h.get(v.ID).State != StateWorking {
		t.Error("a prompted session is not working")
	}
}

func TestF14_promptIsAppendedWhenNoHookReportsIt(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk })
	v := h.idle("unreported")
	type result struct {
		seq int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		seq, err := h.s.Prompt(context.Background(), v.ID, "do it", "Asha's phone")
		done <- result{seq, err}
	}()
	h.until("the wait for the report", func() bool { return clk.Pending() == 2 })
	if text, device, ok := h.s.sentPrompt(v.ID, "do  it"); !ok || text != "do it" || device != "Asha's phone" {
		t.Error("the typed prompt is not remembered")
	}
	clk.Advance(confirmWait)
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if st := h.get(v.ID).State; st != StateAwaitingInput {
		t.Errorf("a session whose prompt nobody confirmed is %s", st)
	}
	list := h.events(v.ID, "user_prompt")
	if len(list) == 1 && !strings.Contains(string(list[0].Payload), `"unconfirmed":true`) {
		t.Errorf("the prompt does not say that it is not confirmed: %s", list[0].Payload)
	}
	if len(list) != 1 || list[0].Seq != got.seq || !strings.Contains(string(list[0].Payload), "Asha's phone") {
		t.Fatal("want one appended event with the device")
	}
	clk.Advance(sentMemory)
	if _, _, ok := h.s.sentPrompt(v.ID, "do it"); ok {
		t.Error("a prompt is remembered for too long")
	}
}

func TestF14_aPromptNoHookReportsIsMasked(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk }, intakeMasker())
	v := h.idle("unreported secret")
	_, spec := h.process(v.ID)
	tokens := runTokens(spec.Env)
	if len(tokens) != 1 {
		t.Fatalf("the token variable is there %d times", len(tokens))
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.s.Prompt(context.Background(), v.ID, "use "+intakeSecret+" and "+tokens[0], "Asha's phone")
		done <- err
	}()
	h.until("the wait for the report", func() bool { return clk.Pending() == 2 })
	clk.Advance(confirmWait)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	list := h.events(v.ID, "user_prompt")
	if len(list) != 1 || !strings.Contains(string(list[0].Payload), "use ") {
		t.Fatal("want one appended event with the rest of the prompt")
	}
	payloads := []string{string(list[0].Payload)}
	for _, s := range h.sent() {
		payloads = append(payloads, string(s.e.Payload))
	}
	for _, p := range payloads {
		if strings.Contains(p, intakeSecret) || strings.Contains(p, tokens[0]) {
			t.Error("a stored or sent event holds a value it must not")
		}
	}
}

func TestF14_samePrompt(t *testing.T) {
	for _, c := range []struct {
		sent, got string
		same      bool
	}{
		{"a\tb", "a    b", true},
		{"cafe\u0301 1", "caf\u00e9 1", true},
		{"one\ntwo", "one\ntwo", true},
		{"add tests", "add test", false},
		{"step 1", "step 2", false},
	} {
		if samePrompt(c.sent, c.got) != c.same {
			t.Errorf("case %q: want %v", c.sent, c.same)
		}
	}
}

func TestF13_onlyALiveSessionTakesInput(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	_, err := h.s.Prompt(ctx, "00000000-0000-4000-8000-000000000000", "hi", "")
	runCode(t, err, "not_found")
	v := h.idle("gone")
	if _, err := h.s.End(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	_, err = h.s.Prompt(ctx, v.ID, "hi", "")
	runCode(t, err, "failed_precondition")
	_, err = h.s.Interrupt(ctx, v.ID)
	runCode(t, err, "failed_precondition")
}

func TestF13_interrupt(t *testing.T) {
	h := newRunHarness(t)
	h.reports = true
	v := h.start(runRequest(storeProject, "stop me", "a task"))
	h.until("the prompt's event", func() bool { return len(h.events(v.ID, "user_prompt")) == 1 })
	h.waitState(v.ID, StateWorking)
	state, err := h.s.Interrupt(context.Background(), v.ID)
	if err != nil || state != StateAwaitingInput {
		t.Fatalf("Interrupt = %s, %v", state, err)
	}
	proc, _ := h.process(v.ID)
	if !bytes.HasSuffix(proc.Input(), []byte{0x1b}) || proc.Exited() {
		t.Error("want the interrupt byte and a running process")
	}
}

func TestF13_endStopsTheProcessAndKeepsTheWork(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	v := h.idle("end")
	for range 2 {
		state, err := h.s.End(ctx, v.ID)
		if err != nil || state != StateEnded {
			t.Fatalf("End = %s, %v", state, err)
		}
	}
	h.nothingRuns()
	got := h.get(v.ID)
	if _, err := os.Stat(got.Workdir); err != nil || got.Branch == "" || h.trees.removed != 0 {
		t.Error("End removed the worktree or the branch")
	}
	if len(h.events(v.ID, "session_ended")) != 1 {
		t.Error("want one session_ended event")
	}
}

func TestF13_endWhileStarting(t *testing.T) {
	h := newRunHarness(t)
	h.trees.block = make(chan struct{})
	v := h.start(runRequest(storeProject, "early end", "a task"))
	<-h.trees.preparing
	state, err := h.s.End(context.Background(), v.ID)
	if err != nil || state != StateEnded {
		t.Fatalf("End = %s, %v", state, err)
	}
	if h.fake.Count() != 0 {
		t.Error("an ended session started an agent")
	}
	h.nothingRuns()
}

func TestF13_aSessionParkedMeanwhileIsLeftAlone(t *testing.T) {
	h := newRunHarness(t)
	h.trees.block = make(chan struct{})
	v := h.start(runRequest(storeProject, "parked", "a task"))
	<-h.trees.preparing
	if err := h.s.SetState(context.Background(), v.ID, StateParked, ""); err != nil {
		t.Fatal(err)
	}
	r := h.s.currentRun(v.ID)
	close(h.trees.block)
	<-r.done
	proc, _ := h.process(v.ID)
	if len(proc.Input()) != 0 || h.get(v.ID).State != StateParked {
		t.Fatal("the launch moved or typed into a parked session")
	}
	proc.Exit(9)
	h.until("the run to be dropped", func() bool { return h.s.currentRun(v.ID) == nil })
	if h.get(v.ID).State != StateParked {
		t.Error("the exit moved a parked session")
	}
}

func TestF13_resumeRefusals(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	v := h.idle("refused")
	_, err := h.s.Resume(ctx, v.ID)
	runCode(t, err, "failed_precondition")
	if proc, _ := h.process(v.ID); proc.Exited() {
		t.Fatal("a refused resume stopped a running session")
	}
	if _, err := h.s.End(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(v.Workdir); err != nil {
		t.Fatal(err)
	}
	_, err = h.s.Resume(ctx, v.ID)
	runCode(t, err, "failed_precondition")
	if h.fake.Count() != 1 || h.get(v.ID).State != StateEnded {
		t.Error("a resume without a folder started something")
	}
}

func TestF21_resumeRefusesAConfigurationRow(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	const id = "00000000-0000-4000-8000-0000000000c0"
	if _, err := h.s.cfg.DB.Exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated,
		created_at, updated_at, ended_at, end_reason) VALUES (?, ?, ?, 'stub-agent', 'Configuration', 'ended', ?, 1, 1, 1, 1, ?)`,
		id, storeProject, storeMember, t.TempDir(), EndReasonConfiguration); err != nil {
		t.Fatal(err)
	}
	state, err := h.s.Resume(ctx, id)
	runCode(t, err, "failed_precondition")
	if state != StateEnded || h.fake.Count() != 0 {
		t.Errorf("Resume = %s with %d processes, want ended and none", state, h.fake.Count())
	}
	if v := h.get(id); v.State != StateEnded || v.EndReason != EndReasonConfiguration {
		t.Errorf("the row is %s with reason %q", v.State, v.EndReason)
	}
}

func TestF13_resumeThatCannotStartFails(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	v := h.idle("broken")
	if _, err := h.s.End(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	h.fake.FailWith(errors.New("boom"))
	state, err := h.s.Resume(ctx, v.ID)
	if err == nil || state != StateFailed || h.get(v.ID).EndReason == "" {
		t.Fatalf("Resume = %s, %v", state, err)
	}
	h.nothingRuns()
}

func TestF13_switchOffStartsNothing(t *testing.T) {
	h := newRunHarness(t, func(c *Config) { c.Features = nil })
	ctx := context.Background()
	const id = "00000000-0000-4000-8000-000000000000"
	_, err := h.s.Start(ctx, runRequest(storeProject, "off", "a task"))
	runCode(t, err, "unavailable")
	_, err = h.s.Prompt(ctx, id, "hi", "")
	runCode(t, err, "unavailable")
	_, err = h.s.Interrupt(ctx, id)
	runCode(t, err, "unavailable")
	_, err = h.s.End(ctx, id)
	runCode(t, err, "unavailable")
	_, err = h.s.Resume(ctx, id)
	runCode(t, err, "unavailable")
	if h.fake.Count() != 0 || h.hooks.current() != nil {
		t.Error("something was started or connected")
	}
}
