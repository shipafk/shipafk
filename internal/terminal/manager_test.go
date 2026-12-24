package terminal_test

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/terminal"
)

// TestF09_A4_fakeSpawnerExitSetsStateAndExitCode: when the shell exits the terminal is
// "exited" with its exit code (the app shows "Exited with code N"), and it keeps its
// scrollback until it is closed.
func TestF09_A4_fakeSpawnerExitSetsStateAndExitCode(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	if info.State != terminal.StateRunning || info.ExitCode != nil || !info.ExitedAt.IsZero() {
		t.Fatalf("a new terminal = %+v, want running with no exit code", info)
	}
	if info.Kind != terminal.KindShell || info.MemberID != e.who["alice"].id || info.ProjectID != e.project ||
		info.Title != "term" || info.Cols != 80 || info.Rows != 24 || !info.CreatedAt.Equal(t0) {
		t.Fatalf("Open returned %+v", info)
	}
	if r, ok := e.row(info.ID); !ok || r.State != "running" || r.Pid.Int64 != int64(fp.Pid()) || r.Cols != 80 || r.Rows != 24 {
		t.Fatalf("running row = %+v (found %v), want state running, the process pid, 80x24", r, ok)
	}
	if err := fp.Output([]byte("last words\n")); err != nil {
		t.Fatal(err)
	}
	fp.Exit(3)
	got := e.waitExited("alice", info.ID)
	if got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("exit code = %v, want 3", got.ExitCode)
	}
	if !got.ExitedAt.Equal(t0) {
		t.Errorf("ExitedAt = %v, want the fake clock %v", got.ExitedAt, t0)
	}
	if r, _ := e.row(info.ID); r.State != "exited" || r.ExitCode.Int64 != 3 || !r.ExitCode.Valid || r.ExitedAt.Int64 != t0.UnixMilli() {
		t.Errorf("row after exit = %+v, want state exited, exit_code 3, exited_at %d", r, t0.UnixMilli())
	}
	if rp := e.replay("alice", info.ID); string(rp) != "last words\n" {
		t.Errorf("scrollback after exit = %q, want the output written before the exit", rp)
	}
	eventually(t, "the process to be released", fp.Closed)
}

// TestF23_AttachedCountsTheAttachments: an unknown terminal has none, and Close of an
// attachment takes it out of the count.
func TestF23_AttachedCountsTheAttachments(t *testing.T) {
	e := newEnv(t)
	if n := e.m.Attached("unknown"); n != 0 {
		t.Errorf("an unknown terminal has %d attachments, want 0", n)
	}
	info, _ := e.open("alice")
	if n := e.m.Attached(info.ID); n != 0 {
		t.Errorf("a new terminal has %d attachments, want 0", n)
	}
	first := e.attach("alice", info.ID, 80, 24, false)
	if n := e.m.Attached(info.ID); n != 1 {
		t.Errorf("after one attach: %d, want 1", n)
	}
	second := e.attach("alice", info.ID, 80, 24, false)
	if n := e.m.Attached(info.ID); n != 2 {
		t.Errorf("after two attaches: %d, want 2", n)
	}
	first.Close()
	if n := e.m.Attached(info.ID); n != 1 {
		t.Errorf("after one Close: %d, want 1", n)
	}
	second.Close()
	if n := e.m.Attached(info.ID); n != 0 {
		t.Errorf("after both Close: %d, want 0", n)
	}
}

// m26s2Spawner is the fake spawner with processes that name others, as a job object does.
type m26s2Spawner struct {
	*terminal.FakeSpawner
	more map[int][]int // by the pid of the first process
	errs map[int]error
}

func (s *m26s2Spawner) Start(ctx context.Context, spec terminal.SpawnSpec) (terminal.Process, error) {
	p, err := s.FakeSpawner.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	return m26s2Process{p, s}, nil
}

type m26s2Process struct {
	terminal.Process
	s *m26s2Spawner
}

func (p m26s2Process) Pids() ([]int, error) { return p.s.more[p.Pid()], p.s.errs[p.Pid()] }

// TestF25_ProcessesOfAProject: only the running terminals of the project count.
func TestF25_ProcessesOfAProject(t *testing.T) {
	processes := func(t *testing.T, e *env, project string) []int {
		t.Helper()
		got, err := e.m.Processes(project)
		if err != nil {
			t.Fatalf("Processes: %v", err)
		}
		return got
	}
	e := newEnv(t)
	other := e.ids.ULID()
	e.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		other, "other", "other", "/work/other", "main", t0.UnixMilli())
	_, mine := e.open("alice")
	_, theirs := e.open("owner", func(r *terminal.OpenRequest) { r.ProjectID = other })
	ended, gone := e.open("alice")
	e.open("alice", asKind(terminal.KindLogin)) // no project
	gone.Exit(0)
	e.waitExited("alice", ended.ID)

	if got, want := processes(t, e, e.project), []int{mine.Pid()}; !slices.Equal(got, want) {
		t.Errorf("Processes = %v, want %v", got, want)
	}
	if got, want := processes(t, e, other), []int{theirs.Pid()}; !slices.Equal(got, want) {
		t.Errorf("Processes of the other project = %v, want %v", got, want)
	}
	if got := processes(t, e, ""); len(got) != 0 {
		t.Errorf("Processes of no project = %v, want none", got)
	}
}

// TestF25_ProcessesAsksTheProcess: a process that knows others names them; one that closed
// meanwhile is skipped, and any other failure is returned.
func TestF25_ProcessesAsksTheProcess(t *testing.T) {
	sp := &m26s2Spawner{FakeSpawner: terminal.NewFakeSpawner(), more: map[int][]int{}, errs: map[int]error{}}
	e := newEnv(t, func(c *terminal.Config) { c.Spawner = sp })
	e.sp = sp.FakeSpawner
	_, first := e.open("alice")
	_, second := e.open("alice")
	sp.more[first.Pid()] = []int{first.Pid(), 7}
	sp.errs[second.Pid()] = os.ErrClosed

	got, err := e.m.Processes(e.project)
	if want := []int{7, first.Pid()}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("Processes = %v, %v; want %v", got, err, want)
	}
	broken := errors.New("no list")
	sp.errs[second.Pid()] = broken
	if got, err := e.m.Processes(e.project); !errors.Is(err, broken) || got != nil {
		t.Fatalf("Processes = %v, %v; want the error", got, err)
	}
}

// TestF09_A4_signalExitIs128PlusSig: death by signal N is exit code 128+N.
func TestF09_A4_signalExitIs128PlusSig(t *testing.T) {
	for _, sig := range []int{int(syscall.SIGKILL), int(syscall.SIGTERM), int(syscall.SIGHUP)} {
		e := newEnv(t)
		info, fp := e.open("alice")
		fp.ExitSignal(sig)
		got := e.waitExited("alice", info.ID)
		if got.ExitCode == nil || *got.ExitCode != 128+sig {
			t.Errorf("exit by signal %d: exit code = %v, want %d", sig, got.ExitCode, 128+sig)
		}
		if r, _ := e.row(info.ID); r.ExitCode.Int64 != int64(128+sig) {
			t.Errorf("exit by signal %d: row exit_code = %d, want %d", sig, r.ExitCode.Int64, 128+sig)
		}
	}
}

// TestF09_A4_inputIgnoredAfterExit: once the shell exited, input is dropped silently.
func TestF09_A4_inputIgnoredAfterExit(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	live := e.attach("alice", info.ID, 80, 24, false)
	fp.Exit(0)
	e.waitExited("alice", info.ID)
	before := len(fp.Input())
	if err := live.Write([]byte("ls\n")); err != nil {
		t.Errorf("Write on an attachment of an exited terminal = %v, want nil (input is ignored)", err)
	}
	late := e.attach("alice", info.ID, 80, 24, true)
	if err := late.Write([]byte("pwd\n")); err != nil {
		t.Errorf("Write on a new attachment of an exited terminal = %v, want nil", err)
	}
	if err := late.Resize(100, 30); err != nil {
		t.Errorf("Resize on an exited terminal = %v, want nil", err)
	}
	if after := len(fp.Input()); after != before {
		t.Errorf("%d input bytes reached the exited process", after-before)
	}
	if n := len(fp.Sizes()); n != 1 {
		t.Errorf("the exited process was resized (%d sizes), want only the spawn size", n)
	}
}

// TestF09_A4_exitClosesAttachmentsAfterTheLastByte: the live stream ends when the terminal
// does, with all output delivered.
func TestF09_A4_exitClosesAttachmentsAfterTheLastByte(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	a := e.attach("alice", info.ID, 80, 24, false)
	go func() {
		fp.Output([]byte("one\n"))
		fp.Output([]byte("two\n"))
		fp.Exit(0)
	}()
	if got := string(drain(t, a)); got != "one\ntwo\n" {
		t.Fatalf("live output = %q, want %q", got, "one\ntwo\n")
	}
}

// TestF09_A4_orphanRunningRowsFixedAtStart: a row still 'running' after a daemon restart
// has no process any more; at start it becomes 'exited'.
func TestF09_A4_orphanRunningRowsFixedAtStart(t *testing.T) {
	e := newEnv(t)
	orphan1, orphan2, done := e.ids.ULID(), e.ids.ULID(), e.ids.ULID()
	e.insertRow(orphan1, "alice", "shell", "running", nil, nil)
	e.insertRow(orphan2, "bob", "agent", "running", nil, nil)
	e.insertRow(done, "alice", "shell", "exited", 7, t0.UnixMilli()-1000)
	e.clk.Advance(time.Minute)
	e.restart()
	for _, tid := range []string{orphan1, orphan2} {
		r, ok := e.row(tid)
		if !ok || r.State != "exited" || !r.ExitedAt.Valid || r.ExitedAt.Int64 != e.clk.Now().UnixMilli() {
			t.Errorf("orphan %s = %+v (found %v), want exited with exited_at = start time", tid, r, ok)
		}
	}
	if r, _ := e.row(done); r.State != "exited" || r.ExitCode.Int64 != 7 || r.ExitedAt.Int64 != t0.UnixMilli()-1000 {
		t.Errorf("an already exited row changed: %+v", r)
	}
	if i, ok := e.info("alice", orphan1); !ok || i.State != terminal.StateExited {
		t.Errorf("List shows the orphan as %+v (found %v), want exited", i, ok)
	}
	if n := e.sp.Count(); n != 0 {
		t.Errorf("start spawned %d processes", n)
	}
	// Dead rows do not use up the running limit.
	for i := 0; i < 50; i++ {
		e.open("alice")
	}
}

// TestF09_B_limit50ResourceExhausted: 50 running terminals of any kind; the 51st is
// resource_exhausted; an exit frees a slot.
func TestF09_B_limit50ResourceExhausted(t *testing.T) {
	e := newEnv(t)
	kinds := []terminal.Kind{terminal.KindShell, terminal.KindAgent, terminal.KindLogin, terminal.KindAction, terminal.KindService}
	var first terminal.Info
	for i := 0; i < 50; i++ {
		who := []string{"alice", "bob"}[i%2]
		info, _ := e.open(who, asKind(kinds[i%len(kinds)]))
		if i == 0 {
			first = info
		}
	}
	for _, k := range kinds {
		if _, err := e.tryOpen("alice", asKind(k)); !errors.Is(err, terminal.ErrResourceExhausted) {
			t.Errorf("the 51st terminal (kind %s): %v, want resource_exhausted", k, err)
		}
	}
	if n := e.sp.Count(); n != 50 {
		t.Fatalf("%d processes started, want 50", n)
	}
	e.sp.Proc(0).Exit(0)
	e.waitExited("alice", first.ID)
	e.open("bob")
	if _, err := e.tryOpen("alice"); !errors.Is(err, terminal.ErrResourceExhausted) {
		t.Errorf("after the freed slot was used again: %v, want resource_exhausted", err)
	}
}

// TestF09_B_perMemberLimitWhenConfigured: MaxPerMember bounds one member's running
// terminals without touching the others (SPEC gives no number; the mechanism is tested).
func TestF09_B_perMemberLimitWhenConfigured(t *testing.T) {
	e := newEnv(t, func(c *terminal.Config) { c.MaxPerMember = 2 })
	a1, fp1 := e.open("alice")
	e.open("alice", asKind(terminal.KindAgent))
	if _, err := e.tryOpen("alice"); !errors.Is(err, terminal.ErrResourceExhausted) {
		t.Fatalf("alice's third terminal: %v, want resource_exhausted", err)
	}
	e.open("bob")
	fp1.Exit(0)
	e.waitExited("alice", a1.ID)
	e.open("alice")
}

// TestF09_B_spawnFailureLeavesNoRowAndNoSlot: a failed start leaves nothing behind.
func TestF09_B_spawnFailureLeavesNoRowAndNoSlot(t *testing.T) {
	e := newEnv(t, func(c *terminal.Config) { c.MaxRunning = 1 })
	e.sp.FailWith(errors.New("cannot fork"))
	_, err := e.tryOpen("alice")
	if err == nil || errors.Is(err, terminal.ErrInvalidArgument) || errors.Is(err, terminal.ErrPermissionDenied) {
		t.Fatalf("Open with a failing spawner = %v, want a start error", err)
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM terminals`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("terminals rows after a failed start = %d (%v), want 0", n, err)
	}
	e.sp.FailWith(nil)
	e.open("alice")
}

// TestF09_B_openRejectsBadArguments: kind and size are validated before anything starts.
func TestF09_B_openRejectsBadArguments(t *testing.T) {
	e := newEnv(t)
	bad := map[string]func(*terminal.OpenRequest){
		"unknown kind":  func(r *terminal.OpenRequest) { r.Kind = "bogus" },
		"cols 0":        func(r *terminal.OpenRequest) { r.Cols = 0 },
		"rows 0":        func(r *terminal.OpenRequest) { r.Rows = 0 },
		"cols 65536":    func(r *terminal.OpenRequest) { r.Cols = 65536 },
		"rows 65536":    func(r *terminal.OpenRequest) { r.Rows = 65536 },
		"negative cols": func(r *terminal.OpenRequest) { r.Cols = -1 },
	}
	for name, mod := range bad {
		if _, err := e.tryOpen("alice", mod); !errors.Is(err, terminal.ErrInvalidArgument) {
			t.Errorf("Open with %s: %v, want invalid_argument", name, err)
		}
	}
	if n := e.sp.Count(); n != 0 {
		t.Errorf("%d processes started for invalid requests", n)
	}
	for _, size := range [][2]int{{1, 1}, {65535, 65535}} {
		size := size
		info, fp := e.open("alice", func(r *terminal.OpenRequest) { r.Cols, r.Rows = size[0], size[1] })
		if c, r := fp.Size(); c != size[0] || r != size[1] || info.Cols != size[0] || info.Rows != size[1] {
			t.Errorf("Open %dx%d: process %dx%d, info %dx%d", size[0], size[1], c, r, info.Cols, info.Rows)
		}
	}
	// Other kinds run their own command and carry no shell id.
	info, _ := e.open("alice", asKind(terminal.KindAgent))
	if sp := e.sp.Spec(e.sp.Count() - 1); sp.Kind != terminal.KindAgent || len(sp.Argv) != 1 || sp.Argv[0] != "run-agent" || sp.Cwd != "/work/proj" {
		t.Errorf("agent SpawnSpec = %+v", sp)
	}
	if info.Shell != "" || info.Kind != terminal.KindAgent {
		t.Errorf("agent terminal = %+v, want kind agent and no shell id", info)
	}
}

// TestF09_B_closeKillsThenIsIdempotent: Close ends a running process and is a no-op on an
// ended terminal; an unknown id is not_found.
func TestF09_B_closeKillsThenIsIdempotent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := e.caller("alice")
	info, fp := e.open("alice")
	a := e.attach("alice", info.ID, 80, 24, false)
	if err := e.m.Close(ctx, alice, info.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fp.Exited() || len(fp.Signals()) == 0 {
		t.Errorf("after Close: exited %v, signals %v; want the process signalled and ended", fp.Exited(), fp.Signals())
	}
	eventually(t, "the process to be released", fp.Closed)
	drain(t, a) // the attachment ends with the terminal
	if err := e.m.Close(ctx, alice, info.ID); err != nil {
		t.Errorf("second Close = %v, want nil (idempotent)", err)
	}

	exited, fp2 := e.open("alice")
	fp2.Exit(1)
	e.waitExited("alice", exited.ID)
	for i := 0; i < 2; i++ {
		if err := e.m.Close(ctx, alice, exited.ID); err != nil {
			t.Errorf("Close #%d of an exited terminal = %v, want nil", i+1, err)
		}
	}
	if err := e.m.Close(ctx, alice, e.ids.ULID()); !errors.Is(err, terminal.ErrNotFound) {
		t.Errorf("Close of an unknown id = %v, want not_found", err)
	}
}

// TestF09_B_closeEscalatesToKillAfterGrace: a child that ignores the first signal is
// killed once the grace period (injected clock) has passed.
func TestF09_B_closeEscalatesToKillAfterGrace(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	fp.IgnoreAllButKill()
	closed := make(chan error, 1)
	go func() { closed <- e.m.Close(context.Background(), e.caller("alice"), info.ID) }()
	eventually(t, "Close to arm its grace timer", func() bool { return e.clk.Pending() > 0 && len(fp.Signals()) > 0 })
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v before the grace period passed", err)
	default:
	}
	if fp.Exited() {
		t.Fatal("the process ended although it ignores the first signal")
	}
	e.clk.Advance(10 * time.Minute)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return after the grace period")
	}
	sigs := fp.Signals()
	if last := sigs[len(sigs)-1]; last != os.Kill {
		t.Errorf("last signal = %v, want os.Kill; all: %v", last, sigs)
	}
}

// envProv is a test EnvProvider.
type envProv struct {
	mu    sync.Mutex
	calls []string
	env   []string
	err   error
}

func (p *envProv) Env(_ context.Context, memberID string, kind terminal.Kind) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, memberID+"/"+string(kind))
	return p.env, p.err
}

// TestF09_B_envProviderValuesReachTheSpawner: the per-member environment (S54) is asked
// per terminal for the opening member and handed to the spawner; its failure opens nothing.
func TestF09_B_envProviderValuesReachTheSpawner(t *testing.T) {
	prov := &envProv{}
	e := newEnv(t, func(c *terminal.Config) { c.Env = prov })
	token := e.secrets.New(t, "member token")
	prov.env = []string{"MEMBER_TOKEN=" + token, "GH_CONFIG_DIR=/members/alice/gh"}
	e.open("alice")
	e.open("bob", asKind(terminal.KindLogin))
	spec := e.sp.Spec(0)
	if len(spec.Env) != 2 || spec.Env[0] != "MEMBER_TOKEN="+token || spec.Env[1] != "GH_CONFIG_DIR=/members/alice/gh" {
		t.Errorf("SpawnSpec.Env = %q, want the provider's two entries", spec.Env)
	}
	if want := []string{e.who["alice"].id + "/shell", e.who["bob"].id + "/login"}; len(prov.calls) != 2 || prov.calls[0] != want[0] || prov.calls[1] != want[1] {
		t.Errorf("provider calls = %v, want %v", prov.calls, want)
	}

	prov.err = errors.New("vault locked")
	n := e.sp.Count()
	_, err := e.tryOpen("alice")
	if err == nil {
		t.Fatal("Open succeeded although the env provider failed")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("Open's error carries a secret: %v", err)
	}
	if e.sp.Count() != n {
		t.Error("a process started although the env provider failed")
	}
}

// TestF09_B_noTerminalBytesOrEnvInLogsOrErrors: terminal output and member environment
// are secrets; nothing the manager logs or returns carries them (Capture is checked at cleanup too).
func TestF09_B_noTerminalBytesOrEnvInLogsOrErrors(t *testing.T) {
	prov := &envProv{}
	e := newEnv(t, func(c *terminal.Config) { c.Env = prov })
	outSecret := e.secrets.New(t, "terminal output")
	envSecret := e.secrets.New(t, "member env")
	prov.env = []string{"TOKEN=" + envSecret}
	info, fp := e.open("alice")
	a := e.attach("alice", info.ID, 80, 24, true)
	if err := fp.Output([]byte("export KEY=" + outSecret + "\n")); err != nil {
		t.Fatal(err)
	}
	e.waitReplay("alice", info.ID, "the output in the ring", func(b []byte) bool { return strings.Contains(string(b), outSecret) })
	if err := a.Write([]byte("echo " + outSecret + "\n")); err != nil {
		t.Fatal(err)
	}
	_, _ = e.tryAttach("alice", e.ids.ULID(), 80, 24, true)
	e.sp.FailWith(errors.New("start failed"))
	if _, err := e.tryOpen("alice"); err != nil && (strings.Contains(err.Error(), envSecret) || strings.Contains(err.Error(), outSecret)) {
		t.Errorf("Open's error carries a secret: %v", err)
	}
	fp.Exit(2)
	e.waitExited("alice", info.ID)
	if err := e.m.Close(context.Background(), e.caller("alice"), info.ID); err != nil {
		t.Fatal(err)
	}
	e.logs.AssertNoSecrets(t)
}

// TestF09_B_prunesEndedRowsAfterSevenDays: ended rows are kept 7 days on the injected
// clock; running terminals are never pruned.
func TestF09_B_prunesEndedRowsAfterSevenDays(t *testing.T) {
	e := newEnv(t)
	orphan := e.ids.ULID()
	e.insertRow(orphan, "alice", "shell", "running", nil, nil)
	e.restart() // the row is now exited at t0
	live, _ := e.open("bob")
	const day = 24 * time.Hour
	e.clk.Advance(6 * day)
	if n, err := e.m.Prune(context.Background()); err != nil || n != 0 {
		t.Fatalf("Prune after 6 days = %d, %v; want 0", n, err)
	}
	if _, ok := e.row(orphan); !ok {
		t.Fatal("the ended row was deleted after 6 days")
	}
	e.clk.Advance(2 * day)
	if n, err := e.m.Prune(context.Background()); err != nil || n != 1 {
		t.Fatalf("Prune after 8 days = %d, %v; want 1", n, err)
	}
	if _, ok := e.row(orphan); ok {
		t.Error("the ended row is still there after 8 days")
	}
	if r, ok := e.row(live.ID); !ok || r.State != "running" {
		t.Errorf("a running terminal's row = %+v (found %v), want it untouched", r, ok)
	}
}

// TestF09_B_noGoroutineLeakAfterExit: ended terminals, closed attachments and Shutdown
// leave no goroutine behind, and every process is released.
func TestF09_B_noGoroutineLeakAfterExit(t *testing.T) {
	e := newEnv(t)
	runtime.GC()
	base := runtime.NumGoroutine()
	var procs []*terminal.FakeProcess
	for i := 0; i < 6; i++ {
		info, fp := e.open("alice")
		procs = append(procs, fp)
		a := e.attach("alice", info.ID, 80, 24, true)
		fp.Output([]byte("hello\n"))
		switch i % 3 {
		case 0:
			fp.Exit(0)
		case 1:
			if err := e.m.Close(context.Background(), e.caller("alice"), info.ID); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 2 {
			a.Close()
		}
	}
	if err := e.m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for i, fp := range procs {
		if !fp.Exited() {
			t.Errorf("process %d still running after Shutdown", i)
		}
		eventually(t, "process to be released", fp.Closed)
	}
	eventually(t, "goroutines to end", func() bool { runtime.GC(); return runtime.NumGoroutine() <= base })
}
