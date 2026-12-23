//go:build agent

package claudecode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
	"github.com/shipafk/shipafk/internal/testkit"
)

// minVersion is the oldest Claude Code these checks accept.
var minVersion = [3]int{2, 1, 295}

// hookEvents are all the events the rig registers.
var hookEvents = []string{
	"SessionStart", "SessionEnd", "UserPromptSubmit", "MessageDisplay",
	"PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionRequest",
	"Notification", "Stop", "StopFailure", "SubagentStart",
	"SubagentStop", "PreCompact", "PostCompact", "CwdChanged",
}

const (
	permissionTimeout = 86400 * time.Second // the PermissionRequest hook
	hookTimeout       = 5 * time.Second     // every other hook
	timeoutMargin     = time.Minute         // added when a hookReply waits longer
	startTimeout      = 90 * time.Second
	pasteGap          = 250 * time.Millisecond // between the end of a paste and Enter
	rigPoll           = 50 * time.Millisecond
	cliTimeout        = 30 * time.Second
	closeTimeout      = 15 * time.Second
)

type rigConfig struct {
	cols, rows int
	env        []string
	mode       string
	hookFolder string
}

// rigOption changes how newRig starts the agent.
type rigOption func(*rigConfig)

// withSize sets the terminal size; the default is 120 by 40.
func withSize(cols, rows int) rigOption {
	return func(c *rigConfig) { c.cols, c.rows = cols, rows }
}

// withEnv adds "NAME=value" entries to the agent's environment; they win over inherited
// ones, so an entry for PATH replaces it.
func withEnv(env ...string) rigOption {
	return func(c *rigConfig) { c.env = append(c.env, env...) }
}

// withMode sets the permission mode the session starts in, for example "plan". The default
// is "default", whatever the person's own settings say.
func withMode(mode string) rigOption {
	return func(c *rigConfig) { c.mode = mode }
}

// withHookFolder registers a copy of the recorder that lives in a new folder of this name,
// for example one with a space in it.
func withHookFolder(name string) rigOption {
	return func(c *rigConfig) { c.hookFolder = name }
}

// rig is one Claude Code session in a terminal of its own. Its methods are for the test
// goroutine.
type rig struct {
	t testing.TB

	claude    string // the agent's executable
	dir       string // the git repository the agent works in
	records   string // the folder shared with the recorder
	settings  string // the generated settings file
	sessionID string

	cols, rows int
	env        []string
	hooked     bool // SessionStart runs the recorder, so it tells when the agent is up
	returned   map[string]int

	mu         sync.Mutex
	output     bytes.Buffer
	lastOutput time.Time

	proc   terminal.Process
	exited chan struct{} // closed when proc has ended
	read   chan struct{} // closed when the reader of proc has returned

	stopAnswers chan struct{}
	answersDone chan struct{}
	closeOnce   sync.Once
}

// newRig makes a git repository with one commit, writes a settings file that registers the
// recorder for every event, starts the agent on it and returns once the agent is up. hooks
// says per event name what the hook does; see hookReply. The rig closes itself when the
// test ends.
//
// The repository is new, so the agent asks whether to trust the folder; the rig says yes.
// The agent keeps that answer in its own configuration.
func newRig(t testing.TB, hooks map[string]hookReply, opts ...rigOption) *rig {
	t.Helper()
	cfg := rigConfig{cols: 120, rows: 40, mode: "default"}
	for _, o := range opts {
		o(&cfg)
	}
	for name := range hooks {
		if !slices.Contains(hookEvents, name) {
			t.Fatalf("rig: %q is not a registered hook event", name)
		}
	}
	claude := requireClaude(t)

	r := &rig{
		t:         t,
		claude:    claude,
		dir:       tempDir(t),
		records:   tempDir(t),
		sessionID: newUUID(t),
		cols:      cfg.cols,
		rows:      cfg.rows,
		hooked:    hooks["SessionStart"].program == "",
		returned:  map[string]int{},
	}
	r.settings = filepath.Join(r.records, "settings.json")
	initRepo(t, r.dir)

	// The hook command is this test binary; the environment the agent passes on to its
	// hooks makes it run the recorder instead of the tests.
	helper := testkit.HelperCommand(t, hookHelper)
	program := helper.Path
	if cfg.hookFolder != "" {
		program = copyProgram(t, program, filepath.Join(tempDir(t), cfg.hookFolder))
	}
	r.env = append(slices.Clone(helper.Env[len(helper.Env)-2:]), cfg.env...)

	r.writeSettings(program, cfg.mode, hooks)

	// Registered after the temporary folders, so that it runs before they are removed.
	t.Cleanup(r.close)
	r.startAnswers(hooks)
	r.start("--session-id", r.sessionID)
	return r
}

func (r *rig) writeSettings(program, mode string, hooks map[string]hookReply) {
	r.t.Helper()
	registered := map[string]any{}
	specs := map[string]recorderSpec{}
	for _, name := range hookEvents {
		reply := hooks[name]
		timeout := hookTimeout
		if name == "PermissionRequest" {
			timeout = permissionTimeout
		}
		if reply.wait > 0 {
			timeout = max(timeout, reply.wait+timeoutMargin)
		}
		command := program
		if reply.program != "" {
			command = reply.program
		}
		hook := map[string]any{
			"type":      "command",
			"command":   command,
			"args":      []string{r.records, name},
			"timeout":   int(math.Ceil(timeout.Seconds())),
			"onFailure": "continue",
		}
		if name == "PermissionRequest" {
			hook["statusMessage"] = brand.ApprovalStatus
		}
		registered[name] = []any{map[string]any{"hooks": []any{hook}}}
		specs[name] = recorderSpec{Output: reply.output, Wait: reply.wait, Exit: reply.exit, Ask: reply.answer != nil}
	}
	r.writeJSON(r.settings, map[string]any{
		"hooks":       registered,
		"permissions": map[string]any{"defaultMode": mode},
	})
	r.writeJSON(filepath.Join(r.records, repliesFile), specs)
}

func (r *rig) writeJSON(path string, v any) {
	r.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		r.t.Fatalf("rig: encode %s: %v", filepath.Base(path), err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		r.t.Fatalf("rig: write %s: %v", filepath.Base(path), err)
	}
}

// startAnswers runs the hookReply.answer functions for the calls the recorder holds open.
func (r *rig) startAnswers(hooks map[string]hookReply) {
	answers := map[string]func(json.RawMessage) string{}
	for name, reply := range hooks {
		if reply.answer != nil && reply.program == "" {
			answers[name] = reply.answer
		}
	}
	if len(answers) == 0 {
		return
	}
	r.stopAnswers, r.answersDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(r.answersDone)
		tick := time.NewTicker(rigPoll)
		defer tick.Stop()
		done := map[string]bool{}
		for {
			select {
			case <-r.stopAnswers:
				return
			case <-tick.C:
			}
			calls, err := readCalls(r.records)
			if err != nil {
				r.t.Errorf("rig: read the hook records: %v", err)
				return
			}
			for _, c := range calls {
				answer := answers[c.Name]
				if answer == nil || done[c.ID] {
					continue
				}
				done[c.ID] = true
				if err := writeReply(r.records, c.ID, answer(c.Event)); err != nil {
					r.t.Errorf("rig: answer %s: %v", c.Name, err)
					return
				}
			}
		}
	}()
}

// start runs the agent with first, which names the session, and waits until it is up.
func (r *rig) start(first ...string) {
	r.t.Helper()
	var spawner terminal.Spawner = ptyunix.New()
	if runtime.GOOS == "windows" {
		spawner = conpty.New()
	}
	argv := append([]string{r.claude}, first...)
	argv = append(argv, "--settings", r.settings)

	sessionStarts := len(r.hooks("SessionStart"))
	offset := len(r.screen())

	proc, err := spawner.Start(r.t.Context(), terminal.SpawnSpec{
		Kind: terminal.KindAgent,
		Argv: argv,
		Cwd:  r.dir,
		Env:  r.env,
		Cols: r.cols,
		Rows: r.rows,
	})
	if err != nil {
		r.t.Fatalf("rig: start the agent: %v", err)
	}
	exited, read := make(chan struct{}), make(chan struct{})
	r.proc, r.exited, r.read = proc, exited, read
	go func() {
		defer close(read)
		buf := make([]byte, 32<<10)
		for {
			n, err := proc.Read(buf)
			if n > 0 {
				r.mu.Lock()
				r.output.Write(buf[:n])
				r.lastOutput = time.Now()
				r.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(exited)
		_, _ = proc.Wait() // how it ended does not matter, only that it did
	}()
	r.waitUp(sessionStarts, offset)
}

// waitUp answers the folder trust question and returns when the agent is ready for input.
// It never puts the screen in a message: the screen may name the account.
func (r *rig) waitUp(sessionStarts, offset int) {
	r.t.Helper()
	deadline := time.Now().Add(startTimeout)
	trusted := false
	for {
		if r.hooked && len(r.hooks("SessionStart")) > sessionStarts {
			break
		}
		if r.hasExited() {
			r.t.Fatal("rig: the agent ended while starting; run `claude` in a new folder and see what it says")
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("rig: the agent was not up after %s; run `claude` in a new folder and finish any question it asks", startTimeout)
		}
		if r.quietFor(700 * time.Millisecond) {
			shown := plain(r.screen()[offset:])
			asking := strings.Contains(shown, "trustthisfolder") || strings.Contains(shown, "Yes,proceed")
			switch {
			case asking && !trusted:
				trusted = r.trust(shown)
			case !r.hooked && shown != "" && r.quietFor(3*time.Second):
				r.waitQuiet(time.Second, 10*time.Second)
				return
			}
		}
		time.Sleep(rigPoll)
	}
	r.waitQuiet(time.Second, 10*time.Second)
}

var selectedOption = regexp.MustCompile(`[❯>](?:\d\.)?(Yes|No)`)

// trust picks "yes" in the two-option trust question, whichever option is selected, and
// reports whether it found the selection.
func (r *rig) trust(shown string) bool {
	r.t.Helper()
	matches := selectedOption.FindAllStringSubmatch(shown, -1)
	if len(matches) == 0 {
		return false
	}
	if matches[len(matches)-1][1] == "No" {
		r.keys([]byte("\x1b[B")) // down, to the other option
		time.Sleep(500 * time.Millisecond)
	}
	r.keys([]byte("\r"))
	return true
}

var escapes = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|.)`)

// plain drops escape sequences and all white space: the agent may move the cursor where a
// reader sees a space.
func plain(s string) string {
	return strings.Join(strings.Fields(escapes.ReplaceAllString(s, "")), "")
}

// prompt pastes text as one bracketed paste and presses Enter.
func (r *rig) prompt(text string) {
	r.t.Helper()
	r.keys([]byte("\x1b[200~" + text + "\x1b[201~"))
	time.Sleep(pasteGap)
	r.keys([]byte("\r"))
}

// keys writes b to the terminal as it is.
func (r *rig) keys(b []byte) {
	r.t.Helper()
	if _, err := r.proc.Write(b); err != nil {
		r.t.Fatalf("rig: write to the terminal: %v", err)
	}
}

// screen is every byte the terminal has printed so far, escape sequences included, across
// resumes. It may show the account name: search it, do not log it.
func (r *rig) screen() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.output.String()
}

func (r *rig) quietFor(d time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.lastOutput.IsZero() && time.Since(r.lastOutput) >= d
}

// waitQuiet returns when the terminal has printed nothing for d, or after limit.
func (r *rig) waitQuiet(d, limit time.Duration) {
	deadline := time.Now().Add(limit)
	for !r.quietFor(d) && time.Now().Before(deadline) {
		time.Sleep(rigPoll)
	}
}

// resize changes the terminal size.
func (r *rig) resize(cols, rows int) {
	r.t.Helper()
	if err := r.proc.Resize(cols, rows); err != nil {
		r.t.Fatalf("rig: resize: %v", err)
	}
	r.cols, r.rows = cols, rows
}

// hooks returns the calls recorded so far for the event, oldest first.
func (r *rig) hooks(name string) []hookCall {
	r.t.Helper()
	calls, err := readCalls(r.records)
	if err != nil {
		r.t.Fatalf("rig: read the hook records: %v", err)
	}
	return slices.DeleteFunc(calls, func(c hookCall) bool { return c.Name != name })
}

// waitHook returns the oldest call of the event that waitHook has not returned yet, and
// waits up to timeout for one. It fails the test when none arrives. A call is recorded when
// its hook starts, so a hook that is still waiting is returned too.
func (r *rig) waitHook(name string, timeout time.Duration) hookCall {
	r.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ended := r.hasExited() // read before the records, so that a last hook is not missed
		if calls := r.hooks(name); len(calls) > r.returned[name] {
			c := calls[r.returned[name]]
			r.returned[name]++
			return c
		}
		if ended {
			r.t.Fatalf("rig: the agent ended without a %s hook; arrived: %s", name, r.arrived())
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("rig: no %s hook within %s; arrived: %s", name, timeout, r.arrived())
		}
		time.Sleep(rigPoll)
	}
}

// arrived lists the recorded events with their counts.
func (r *rig) arrived() string {
	r.t.Helper()
	var parts []string
	for _, name := range hookEvents {
		if n := len(r.hooks(name)); n > 0 {
			parts = append(parts, name+"="+strconv.Itoa(n))
		}
	}
	if len(parts) == 0 {
		return "no hook at all"
	}
	return strings.Join(parts, " ")
}

func (r *rig) hasExited() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

// quit types /exit and waits for the agent to end.
func (r *rig) quit(timeout time.Duration) {
	r.t.Helper()
	r.keys([]byte("/exit"))
	time.Sleep(pasteGap)
	r.keys([]byte("\r"))
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-r.exited:
	case <-t.C:
		r.t.Fatalf("rig: the agent did not end within %s of /exit", timeout)
	}
}

// resume ends the agent if it still runs and starts it again on the same session with
// --resume. The next waitHook("SessionStart", ...) returns the start of the resumed agent
// if it arrived.
func (r *rig) resume() {
	r.t.Helper()
	r.stop()
	r.returned["SessionStart"] = len(r.hooks("SessionStart"))
	r.start("--resume", r.sessionID)
}

// stop ends the agent, everything it started in its terminal, and the rig's goroutines for
// it. It does nothing when no agent runs.
func (r *rig) stop() {
	if r.proc == nil {
		return
	}
	if err := r.proc.Close(); err != nil {
		r.t.Errorf("rig: close the terminal: %v", err)
	}
	t := time.NewTimer(closeTimeout)
	defer t.Stop()
	for _, done := range []chan struct{}{r.exited, r.read} {
		select {
		case <-done:
		case <-t.C:
			r.t.Errorf("rig: the agent's terminal did not end within %s", closeTimeout)
			return
		}
	}
	r.proc = nil
}

// close ends the session and every waiting hook. It is safe to call more than once; the
// records and screen() stay readable until the test ends.
func (r *rig) close() {
	r.closeOnce.Do(func() {
		// A hook may run outside the terminal's process group: this is what ends it.
		if err := os.WriteFile(filepath.Join(r.records, stopFile), nil, 0o600); err != nil {
			r.t.Errorf("rig: stop the hooks: %v", err)
		}
		if r.stopAnswers != nil {
			close(r.stopAnswers)
			<-r.answersDone
		}
		r.stop()
	})
}

// claudeInstall finds the agent once per test run and checks its version and sign-in.
var claudeInstall = sync.OnceValues(func() (string, error) {
	path, err := exec.LookPath("claude")
	if err != nil {
		return "", errors.New("claude is not on PATH: install Claude Code and run the tests again")
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", errors.New("claude has no absolute path: put its full folder on PATH and run the tests again")
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return "", errors.New("`claude --version` failed: repair or reinstall Claude Code and run the tests again")
	}
	if !newEnough(string(out)) {
		return "", fmt.Errorf("claude is older than %d.%d.%d: run `claude update` and run the tests again",
			minVersion[0], minVersion[1], minVersion[2])
	}
	// Only the exit code is used: the output names the account.
	if _, err := claudeAuthStatus(ctx, path); err != nil {
		return "", errors.New("claude is not signed in: run `claude auth login` and run the tests again")
	}
	return path, nil
})

func requireClaude(t testing.TB) string {
	t.Helper()
	path, err := claudeInstall()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// claudeAuthStatus runs `claude auth status`, which fails when nobody is signed in. The
// output names the account: never log it or put a value of it in a message.
func claudeAuthStatus(ctx context.Context, claude string) ([]byte, error) {
	return exec.CommandContext(ctx, claude, "auth", "status").Output()
}

var versionNumber = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

func newEnough(out string) bool {
	m := versionNumber.FindStringSubmatch(out)
	if m == nil {
		return false
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return false
		}
		v[i] = n
	}
	return slices.Compare(v[:], minVersion[:]) >= 0
}

// tempDir is t.TempDir with links resolved, so that it matches the paths the agent reports.
func tempDir(t testing.TB) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("rig: resolve a temporary folder: %v", err)
	}
	return dir
}

func initRepo(t testing.TB, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("A scratch repository.\n"), 0o600); err != nil {
		t.Fatalf("rig: write the first file: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "README.md"},
		{"-c", "user.name=rig", "-c", "user.email=rig@localhost", "-c", "commit.gpgsign=false",
			"commit", "-q", "--no-verify", "-m", "first"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		err := cmd.Run()
		cancel()
		if err != nil {
			t.Fatalf("rig: git failed (%v): install git, put it on PATH and run the tests again", err)
		}
	}
}

// copyProgram copies the executable into dir and returns the copy's path.
func copyProgram(t testing.TB, program, dir string) string {
	t.Helper()
	data, err := os.ReadFile(program)
	if err != nil {
		t.Fatalf("rig: read the test binary: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("rig: make the hook folder: %v", err)
	}
	path := filepath.Join(dir, filepath.Base(program))
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatalf("rig: copy the test binary: %v", err)
	}
	return path
}

// newUUID returns a random (version 4) UUID.
func newUUID(t testing.TB) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rig: make a session id: %v", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
