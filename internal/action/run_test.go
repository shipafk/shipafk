package action

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
	"github.com/shipafk/shipafk/internal/testkit"
)

const (
	s6Project = "s6-project"
	s6Session = "s6-session"
	s6Alice   = "s6-alice"
	s6Bob     = "s6-bob"
	s6Admin   = "s6-admin"
)

type s6Caller struct {
	member string
	role   rpc.Role
}

func (s6Caller) Pairing() bool                { return false }
func (c s6Caller) Role() rpc.Role             { return c.role }
func (s6Caller) Revoked() bool                { return false }
func (c s6Caller) MemberID() string           { return c.member }
func (c s6Caller) DeviceID() string           { return "device-of-" + c.member }
func (s6Caller) HasProjectAccess(string) bool { return true }

var (
	s6Starter = s6Caller{s6Alice, rpc.RoleMember}
	s6Other   = s6Caller{s6Bob, rpc.RoleMember}
	s6Boss    = s6Caller{s6Admin, rpc.RoleAdmin}
)

// s6Seen keeps the events and the pushes.
type s6Seen struct {
	mu     sync.Mutex
	events []string // the JSON of each action.finished
	pushes []push.Content
}

func (s *s6Seen) Notify(_ context.Context, event string, params any, _ rpc.Audience) {
	if event != "action.finished" {
		return
	}
	b, _ := json.Marshal(params)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, string(b))
}

func (s *s6Seen) pushCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pushes)
}

type s6Pusher struct{ seen *s6Seen }

func (p s6Pusher) Notify(_ context.Context, _ []string, category string, c push.Content) error {
	p.seen.mu.Lock()
	defer p.seen.mu.Unlock()
	if category == "action" {
		p.seen.pushes = append(p.seen.pushes, c)
	}
	return nil
}

// s6Buffer is a reader of a log that a test can look at while it is written.
type s6Buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *s6Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *s6Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type s6Rig struct {
	t              *testing.T
	svc            *Service
	db             *sql.DB
	clk            *clock.Fake
	terms          *terminal.Manager
	fake           *terminal.FakeSpawner
	seen           *s6Seen
	main, worktree string
}

func s6Eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *s6Rig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// newS6Rig is a service over a fake spawner, or over spawner with the real clock of the
// terminals when one is given.
func newS6Rig(t *testing.T, spawner terminal.Spawner) *s6Rig {
	t.Helper()
	r := &s6Rig{
		t: t, clk: clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		fake: terminal.NewFakeSpawner(), seen: &s6Seen{}, main: t.TempDir(), worktree: t.TempDir(),
	}
	db, err := store.Open(filepath.Join(t.TempDir(), brand.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r.db = db
	for i, m := range [][2]string{{s6Alice, "member"}, {s6Bob, "member"}, {s6Admin, "admin"}} {
		r.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?,?,?,1)`, m[0], m[0], m[1])
		r.exec(`INSERT INTO devices(id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
			VALUES (?,?,'phone','ios',?,x'01',x'02',1)`, "device-of-"+m[0], m[0], bytes.Repeat([]byte{byte(i + 1)}, 32))
	}
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,'demo','Demo',?,'main',1)`,
		s6Project, r.main)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?,?,?,'stub','s','ended',?,1,1,1)`, s6Session, s6Project, s6Alice, r.worktree)
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = r.main
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v", args[0], err)
		}
	}

	ids := id.NewGenerator(r.clk.Now)
	tc := terminal.Config{DB: db, Clock: r.clk, IDs: ids, Spawner: r.fake}
	if spawner != nil {
		tc.Spawner, tc.Clock, tc.CloseGrace = spawner, clock.Real{}, 200*time.Millisecond
	}
	if r.terms, err = terminal.New(tc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.terms.Shutdown(context.Background()) })

	lookup := func(ctx context.Context, projectID string) (string, error) {
		var dir string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		return dir, err
	}
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: r.seen, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: r.clk, IDs: ids, Jobs: jobs, Notifier: r.seen, Project: lookup,
		Env: func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.svc, err = New(Config{
		DB: db, Clock: r.clk, IDs: ids, Features: feature.New([]string{string(feature.Actions)}, nil),
		Terminals: r.terms, Env: &env.Service{}, Git: repos, Audit: audit.New(db, r.clk), Project: lookup,
		Notifier: r.seen, Push: s6Pusher{r.seen}, Masker: redact.New(), DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.svc.Close() })
	return r
}

func s6Action() Resolved {
	return Resolved{ID: "deploy", Label: "Deploy", Kind: "task", Command: "make deploy"}
}

func (r *s6Rig) start(a Resolved, root string) (Run, *terminal.FakeProcess) {
	r.t.Helper()
	run, err := r.svc.Start(context.Background(), s6Starter, a, s6Project, root)
	if err != nil {
		r.t.Fatalf("Start: %v", err)
	}
	return run, r.fake.Proc(r.fake.Count() - 1)
}

func (r *s6Rig) output(p *terminal.FakeProcess, text string) {
	r.t.Helper()
	if err := p.Output([]byte(text)); err != nil {
		r.t.Fatal(err)
	}
}

// wait returns once nothing more happens with the run.
func (r *s6Rig) wait(runID string) {
	r.t.Helper()
	h := r.svc.hub()
	s6Eventually(r.t, "the run to end", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.runs[runID] == nil
	})
}

func (r *s6Rig) row(runID string) (state string, code sql.NullInt64) {
	r.t.Helper()
	if err := r.db.QueryRow(`SELECT state, exit_code FROM action_runs WHERE id = ?`, runID).Scan(&state, &code); err != nil {
		r.t.Fatal(err)
	}
	return state, code
}

func (r *s6Rig) log(runID string) string {
	r.t.Helper()
	var b bytes.Buffer
	if err := r.svc.SendLog(context.Background(), s6Alice, runID, &b); err != nil {
		r.t.Fatalf("SendLog: %v", err)
	}
	return b.String()
}

// followLog starts a SendLog of member and returns once it is counted as a reader.
func (r *s6Rig) followLog(ctx context.Context, member, runID string) (*s6Buffer, <-chan error) {
	r.t.Helper()
	h := r.svc.hub()
	count := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		if run := h.runs[runID]; run != nil {
			return run.readers[member]
		}
		return 0
	}
	before := count()
	buf, done := &s6Buffer{}, make(chan error, 1)
	go func() { done <- r.svc.SendLog(ctx, member, runID, buf) }()
	s6Eventually(r.t, "the reader", func() bool { return count() > before })
	return buf, done
}

func s6Result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("SendLog did not return")
		return nil
	}
}

func s6Refused(t *testing.T, err error, code string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != code {
		t.Errorf("error = %v, want %s", err, code)
	}
}

func TestF23_1_OutputStreamsTheExitCodeIsStoredAndASecondDeviceReadsTheSameLog(t *testing.T) {
	r := newS6Rig(t, nil)
	run, p := r.start(s6Action(), "main")
	if state, _ := r.row(run.ID); state != "running" || run.State != "running" || run.Commit == "" || run.TerminalID == "" {
		t.Errorf("after the start: row %q, run %+v", state, run)
	}
	first, firstDone := r.followLog(context.Background(), s6Alice, run.ID)
	second, secondDone := r.followLog(context.Background(), s6Bob, run.ID)
	r.output(p, "one\r\n")
	for _, b := range []*s6Buffer{first, second} {
		s6Eventually(t, "the first line while the run goes on", func() bool { return strings.Contains(b.String(), "one") })
	}
	r.output(p, "two\r\nlast, with no line end")
	p.Exit(0)
	if err := errors.Join(s6Result(t, firstDone), s6Result(t, secondDone)); err != nil {
		t.Fatal(err)
	}
	r.wait(run.ID)
	const want = "one\r\ntwo\r\nlast, with no line end"
	if first.String() != want || second.String() != want || r.log(run.ID) != want {
		t.Errorf("the readers got %q and %q, want %q", first.String(), second.String(), want)
	}
	if state, code := r.row(run.ID); state != "succeeded" || !code.Valid || code.Int64 != 0 {
		t.Errorf("row = %q, %v; want succeeded, 0", state, code)
	}
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	if len(r.seen.events) != 1 || !strings.Contains(r.seen.events[0], `"state":"succeeded"`) {
		t.Errorf("events = %v", r.seen.events)
	}
}

func TestF23_ANonZeroExitIsFailed(t *testing.T) {
	r := newS6Rig(t, nil)
	run, p := r.start(s6Action(), "main")
	p.Exit(3)
	r.wait(run.ID)
	if state, code := r.row(run.ID); state != "failed" || code.Int64 != 3 {
		t.Errorf("row = %q, %v; want failed, 3", state, code)
	}
}

func TestF23_CancelInterruptsAndClosesAfterTenSeconds(t *testing.T) {
	r := newS6Rig(t, nil)
	run, p := r.start(s6Action(), "main")
	p.IgnoreAllButKill()
	s6Refused(t, r.svc.Cancel(context.Background(), s6Other, run.ID), "permission_denied")
	if len(p.Input()) != 0 {
		t.Fatal("a refused cancel typed into the terminal")
	}
	if err := r.svc.Cancel(context.Background(), s6Starter, run.ID); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p.Input(), []byte{0x03}) {
		t.Fatalf("input = %q, want one Ctrl-C", p.Input())
	}
	r.clk.Advance(9 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if len(p.Signals()) != 0 {
		t.Fatal("the terminal was closed before 10 seconds")
	}
	// The close arms the grace timer of the terminals, so the clock keeps moving.
	s6Eventually(t, "the kill", func() bool {
		r.clk.Advance(time.Second)
		return p.Exited()
	})
	r.wait(run.ID)
	if state, _ := r.row(run.ID); state != "cancelled" {
		t.Errorf("state = %q, want cancelled", state)
	}
	if signals := p.Signals(); !slices.Contains(signals, os.Signal(syscall.SIGHUP)) || !slices.Contains(signals, os.Kill) {
		t.Errorf("signals = %v", signals)
	}
	s6Refused(t, r.svc.Cancel(context.Background(), s6Starter, run.ID), "failed_precondition")
	s6Refused(t, r.svc.Cancel(context.Background(), s6Starter, "no-such-run"), "not_found")
}

// A real shell that ignores the interrupt, with a child that writes to a file.
func TestF23_CancelStopsAStubbornCommandWithItsChildren(t *testing.T) {
	var spawner terminal.Spawner = ptyunix.New()
	a := s6Action()
	a.Shell = "bash"
	a.Command = `trap '' INT HUP TERM; (while :; do echo x >> beat; sleep 0.1; done) & while :; do sleep 0.1; done`
	if runtime.GOOS == "windows" {
		spawner = conpty.New()
		a.Shell = "pwsh"
		a.Command = `[Console]::TreatControlCAsInput = $true; ` +
			`$a = '-NoProfile -Command while($true){Add-Content beat x; Start-Sleep -Milliseconds 100}'; ` +
			`Start-Process -NoNewWindow -FilePath (Get-Process -Id $PID).Path -ArgumentList $a; ` +
			`while($true){Start-Sleep -Milliseconds 100}`
	}
	r := newS6Rig(t, spawner)
	run, err := r.svc.Start(context.Background(), s6Starter, a, s6Project, "main")
	if err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		st, err := os.Stat(filepath.Join(r.main, "beat"))
		if err != nil {
			return 0
		}
		return st.Size()
	}
	s6Eventually(t, "the child", func() bool { return size() > 0 })
	if err := r.svc.Cancel(context.Background(), s6Boss, run.ID); err != nil {
		t.Fatal(err)
	}
	after := size()
	s6Eventually(t, "the child to go on after the interrupt", func() bool { return size() > after })
	r.clk.Advance(10 * time.Second)
	r.wait(run.ID)
	if state, _ := r.row(run.ID); state != "cancelled" {
		t.Errorf("state = %q, want cancelled", state)
	}
	s6Eventually(t, "the child to stop", func() bool {
		before := size()
		time.Sleep(500 * time.Millisecond)
		return size() == before
	})
}

func TestF23_TheEnvFileOfTheMainCheckoutIsUsedAndItsSecretIsNotLogged(t *testing.T) {
	r := newS6Rig(t, nil)
	secrets := testkit.NewSecrets()
	value, other := secrets.New(t, "main value"), secrets.New(t, "worktree value")
	for dir, content := range map[string]string{
		r.main:     "TOKEN=old\nTOKEN=" + value + "\n",
		r.worktree: "TOKEN=" + other + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, ".env.staging"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := s6Action()
	a.Environment, a.EnvFile = "staging", ".env.staging"
	run, p := r.start(a, s6Session)

	spec := r.fake.Spec(0)
	if spec.Cwd != r.worktree || spec.Kind != terminal.KindAction {
		t.Errorf("kind %q in the wrong folder or of the wrong kind", spec.Kind)
	}
	if !slices.Contains(spec.Env, "TOKEN="+value) || slices.Contains(spec.Env, "TOKEN="+other) {
		t.Error("the process did not get the value of the main checkout's file")
	}
	// A later change of the file does not matter, also to the masking.
	if err := os.WriteFile(filepath.Join(r.main, ".env.staging"), []byte("TOKEN=changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.output(p, "token is "+value[:10])
	r.output(p, value[10:]+" end\r\n")
	p.Exit(0)
	r.wait(run.ID)

	text := r.log(run.ID)
	secrets.AssertAbsent(t, "run log", []byte(text))
	if !strings.Contains(text, "token is ") || !strings.Contains(text, " end") {
		t.Error("the line around the secret is missing")
	}

	var member, device, target, detail string
	if err := r.db.QueryRow(`SELECT member_id, device_id, target, detail FROM audit_log WHERE action = 'action.run'`).
		Scan(&member, &device, &target, &detail); err != nil {
		t.Fatal(err)
	}
	secrets.AssertAbsent(t, "audit entry", []byte(detail))
	var d map[string]string
	if err := json.Unmarshal([]byte(detail), &d); err != nil {
		t.Fatal(err)
	}
	if member != s6Alice || device != "device-of-"+s6Alice || target != "deploy" ||
		d["action"] != "deploy" || d["environment"] != "staging" || d["commit"] != run.Commit {
		t.Errorf("audit entry = %s %s %s %v", member, device, target, d)
	}

	runs, err := r.svc.Runs(context.Background(), s6Project, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Root != s6Session || runs[0].Environment != "staging" || runs[0].State != "succeeded" ||
		runs[0].FinishedAt == nil {
		t.Errorf("runs = %+v", runs)
	}
}

func TestF23_AnEnvFileThatCannotBeReadRefusesTheRun(t *testing.T) {
	r := newS6Rig(t, nil)
	if err := os.WriteFile(filepath.Join(r.main, ".env.bad"), []byte{'A', '=', 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	// The worktree's file must not stand in for a missing one.
	if err := os.WriteFile(filepath.Join(r.worktree, ".env.none"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env.none", ".env.bad", "../.env"} {
		a := s6Action()
		a.Environment, a.EnvFile = "staging", name
		_, err := r.svc.Start(context.Background(), s6Starter, a, s6Project, s6Session)
		s6Refused(t, err, "failed_precondition")
		if err == nil || !strings.Contains(s6Message(err), name) {
			t.Errorf("%s: the refusal does not name the file", name)
		}
	}
	var rows int
	if err := r.db.QueryRow(`SELECT count(*) FROM action_runs`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 || r.fake.Count() != 0 {
		t.Errorf("%d rows and %d processes, want none", rows, r.fake.Count())
	}
}

// s6Message is the message of an *rpc.Error.
func s6Message(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return ""
}

func TestF23_AStartThatFailsLeavesAFailedRun(t *testing.T) {
	r := newS6Rig(t, nil)
	r.fake.FailWith(errors.New("no pty"))
	_, err := r.svc.Start(context.Background(), s6Starter, s6Action(), s6Project, "main")
	s6Refused(t, err, "failed_precondition")
	var state string
	if err := r.db.QueryRow(`SELECT state FROM action_runs`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Errorf("state = %q, want failed", state)
	}
}

func TestF23_ThePushDependsOnWhetherTheMemberWatches(t *testing.T) {
	end := func(r *s6Rig, run Run, p *terminal.FakeProcess, want int) {
		r.t.Helper()
		p.Exit(0)
		r.wait(run.ID)
		if got := r.seen.pushCount(); got != want {
			r.t.Errorf("%d pushes, want %d", got, want)
		}
	}
	t.Run("no viewer", func(t *testing.T) {
		r := newS6Rig(t, nil)
		run, p := r.start(s6Action(), "main")
		end(r, run, p, 1)
	})
	t.Run("the member's terminal is attached", func(t *testing.T) {
		r := newS6Rig(t, nil)
		run, p := r.start(s6Action(), "main")
		a, err := r.terms.Attach(context.Background(), callerOf(s6Alice, s6Project), run.TerminalID,
			terminal.AttachRequest{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		end(r, run, p, 0)
	})
	t.Run("the member follows the log", func(t *testing.T) {
		r := newS6Rig(t, nil)
		run, p := r.start(s6Action(), "main")
		_, done := r.followLog(context.Background(), s6Alice, run.ID)
		end(r, run, p, 0)
		if err := s6Result(t, done); err != nil {
			t.Error(err)
		}
	})
	t.Run("only another member follows", func(t *testing.T) {
		r := newS6Rig(t, nil)
		run, p := r.start(s6Action(), "main")
		_, done := r.followLog(context.Background(), s6Bob, run.ID)
		end(r, run, p, 1)
		if err := s6Result(t, done); err != nil {
			t.Error(err)
		}
	})
	t.Run("the member stopped looking", func(t *testing.T) {
		r := newS6Rig(t, nil)
		run, p := r.start(s6Action(), "main")
		ctx, cancel := context.WithCancel(context.Background())
		_, done := r.followLog(ctx, s6Alice, run.ID)
		cancel()
		if err := s6Result(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled SendLog returned %v", err)
		}
		r.clk.Advance(31 * time.Second)
		end(r, run, p, 1)
	})
}

func TestF23_SendLogRefusesUnknownOldAndDeletedRuns(t *testing.T) {
	r := newS6Rig(t, nil)
	run, p := r.start(s6Action(), "main")
	r.output(p, "hello\r\n")
	p.Exit(0)
	r.wait(run.ID)

	var b bytes.Buffer
	for _, unknown := range []string{"no-such-run", "../" + run.ID} {
		s6Refused(t, r.svc.SendLog(context.Background(), s6Alice, unknown, &b), "not_found")
	}
	r.clk.Advance(31 * 24 * time.Hour)
	s6Refused(t, r.svc.SendLog(context.Background(), s6Alice, run.ID, &b), "not_found")
	if b.Len() != 0 {
		t.Errorf("a refused call wrote %q", b.String())
	}
	if err := r.svc.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.svc.logPath(run.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old log is still there: %v", err)
	}

	other, p := r.start(s6Action(), "main")
	p.Exit(0)
	r.wait(other.ID)
	if err := os.Remove(r.svc.logPath(other.ID)); err != nil {
		t.Fatal(err)
	}
	s6Refused(t, r.svc.SendLog(context.Background(), s6Alice, other.ID, &b), "not_found")
}

func TestF23_ARestartFailsTheRunsThatWereCutOff(t *testing.T) {
	r := newS6Rig(t, nil)
	r.exec(`INSERT INTO action_runs(id, project_id, action_id, member_id, workdir, state, started_at)
		VALUES ('cut',?,'deploy',?,?,'running',?)`, s6Project, s6Alice, r.main, r.clk.Now().UnixMilli())
	file, err := r.svc.createLog("cut")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("half"); err != nil {
		t.Fatal(err)
	}
	file.Close()

	on := r.svc.cfg.Features
	r.svc.cfg.Features = feature.New(nil, nil)
	if err := r.svc.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, _ := r.row("cut"); state != "running" {
		t.Errorf("with the switch off the state is %q", state)
	}
	s6Refused(t, r.svc.SendLog(context.Background(), s6Alice, "cut", &bytes.Buffer{}), "unavailable")

	r.svc.cfg.Features = on
	if err := r.svc.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, code := r.row("cut"); state != "failed" || code.Valid {
		t.Errorf("row = %q, %v; want failed with no exit code", state, code)
	}
	if got := r.log("cut"); got != "half\nThe server restarted.\n" {
		t.Errorf("log = %q", got)
	}
}

func TestF23_TheLogHasALimitAndDropsALineThatIsTooLong(t *testing.T) {
	write := func(room int, chunks ...string) string {
		t.Helper()
		file, err := os.Create(filepath.Join(t.TempDir(), "log"))
		if err != nil {
			t.Fatal(err)
		}
		l := &runLog{mask: func(p []byte) []byte { return p }, file: file, room: room, changed: make(chan struct{})}
		for _, c := range chunks {
			l.write([]byte(c))
		}
		l.flush()
		l.close(false)
		b, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := write(10, "0123456789abcdef\n", "more\n"); got != "0123456789"+noteFull {
		t.Errorf("at the limit: %q", got)
	}
	long := strings.Repeat("a", maxLineBytes+1)
	if got := write(maxLogBytes, long, "still the same line", " end\nafter\n"); got != noteLongLine+"after\n" {
		t.Errorf("a long line: %d bytes", len(got))
	}
}

func TestF23_ArgumentsReachTheShellQuoted(t *testing.T) {
	t.Setenv("WSLENV", "")
	variable := brand.EnvPrefix + "ACTION_COMMAND"
	cases := []struct {
		name, goos, shell string
		args, vars        []string
		argv, env         []string
		refused           bool
	}{
		{name: "posix", goos: "linux", shell: "bash", args: []string{"a b", "it's; rm x"},
			argv: []string{"/s", "-c", `deploy 'a b' 'it'\''s; rm x'`}},
		{name: "fish", goos: "linux", shell: "fish", args: []string{`x\`}, argv: []string{"/s", "-c", `deploy 'x\\'`}},
		{name: "unknown shell", goos: "linux", shell: "nu", args: []string{"a"}, refused: true},
		{name: "unknown shell, no args", goos: "linux", shell: "nu", argv: []string{"/s", "-c", "deploy"}},
		{name: "cmd", goos: "windows", shell: "cmd", argv: []string{"/s", "/d", "/s", "/c", "deploy"}},
		{name: "cmd with args", goos: "windows", shell: "cmd", args: []string{"a&b"},
			argv: []string{"/s", "/d", "/c", "%" + variable + "%"}, env: []string{variable + `=deploy "a&b"`}},
		{name: "cmd quote", goos: "windows", shell: "cmd", args: []string{`a"b`}, refused: true},
		{name: "powershell", goos: "windows", shell: "pwsh", args: []string{"a’b"},
			argv: []string{"/s", "-NoProfile", "-Command",
				"deploy 'a’’b'\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }"}},
		{name: "wsl", goos: "windows", shell: "wsl:Ubuntu", vars: []string{"A=1", "B=2"},
			argv: []string{"/s", "--exec", "sh", "-c", "deploy"}, env: []string{"A=1", "B=2", "WSLENV=A:B"}},
	}
	for _, c := range cases {
		argv, extra, err := shellCommand(c.goos, terminal.Resolved{ID: c.shell, Path: "/s"}, "deploy\n", c.args, c.vars)
		if c.refused {
			s6Refused(t, err, "failed_precondition")
			continue
		}
		if err != nil || !slices.Equal(argv, c.argv) || !slices.Equal(extra, c.env) {
			t.Errorf("%s: argv %q, env %q, error %v", c.name, argv, extra, err)
		}
	}
}
