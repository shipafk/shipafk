package service

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
)

// No failure message here prints an env value or an environment.

const (
	testProject = "project-1"
	testMember  = "member-1"
	testSession = "session-1"
	testValue   = "fixture-value-0123456789"
	clashText   = "declared port is taken"
)

type testNotifier struct{}

func (testNotifier) Notify(context.Context, string, any, rpc.Audience) {}

type testCaller struct{}

func (testCaller) Pairing() bool                { return false }
func (testCaller) Role() rpc.Role               { return rpc.RoleMember }
func (testCaller) Revoked() bool                { return false }
func (testCaller) MemberID() string             { return testMember }
func (testCaller) DeviceID() string             { return "device-1" }
func (testCaller) HasProjectAccess(string) bool { return true }

type testPorts struct {
	mu   sync.Mutex
	own  map[int][]int // by pid
	busy map[int]bool  // by port
}

func (p *testPorts) tree(_ context.Context, pid int) ([]int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.own[pid]), nil
}

func (p *testPorts) taken(_ context.Context, port int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busy[port]
}

func (p *testPorts) set(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn()
}

type testLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *testLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type rig struct {
	t              *testing.T
	db             *sql.DB
	clk            *clock.Fake
	ids            *id.Generator
	repos          *gitops.Service
	main, worktree string

	spawner *terminal.FakeSpawner
	terms   *terminal.Manager
	svc     *Service
	ports   *testPorts
	log     *testLog
	actions map[string]action.Resolved
}

func devAction() action.Resolved {
	return action.Resolved{ID: "dev", Label: "Dev server", Kind: "service", Command: "serve", Port: 3000}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, main: t.TempDir(), worktree: t.TempDir(), log: &testLog{},
		ports:   &testPorts{own: map[int][]int{}, busy: map[int]bool{}},
		actions: map[string]action.Resolved{"dev": devAction()}}
	db, err := store.Open(filepath.Join(t.TempDir(), brand.DatabaseFile))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	r.db = db
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'one', 'one', ?, 'main', 1)`,
		testProject, r.main)
	r.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'One', 'member', 1)`, testMember)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'agent', 'one', 'awaiting_input', ?, 1, 1, 1)`, testSession, testProject, testMember, r.worktree)

	r.clk = clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	r.ids = id.NewGenerator(r.clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: testNotifier{}, IDs: r.ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	r.repos, err = gitops.New(gitops.Config{
		DB: db, Clock: r.clk, IDs: r.ids, Jobs: jobs, Notifier: testNotifier{},
		Project: func(ctx context.Context, projectID string) (string, error) {
			var path string
			err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&path)
			return path, err
		},
		Env: func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	r.boot(true)
	return r
}

// boot starts the terminal manager and the service, as a start of the server does.
func (r *rig) boot(on bool) {
	r.t.Helper()
	r.spawner = terminal.NewFakeSpawner()
	terms, err := terminal.New(terminal.Config{DB: r.db, Clock: r.clk, IDs: r.ids, Spawner: r.spawner})
	if err != nil {
		r.t.Fatalf("terminal.New: %v", err)
	}
	r.terms = terms
	r.t.Cleanup(func() { _ = terms.Shutdown(context.Background()) })
	var names []string
	if on {
		names = []string{string(feature.Actions)}
	}
	svc, err := New(Config{
		DB: r.db, Clock: r.clk, IDs: r.ids, Logger: slog.New(slog.NewTextHandler(r.log, nil)),
		Features: feature.New(names, nil), Terminals: terms, Env: &env.Service{}, Git: r.repos,
		Audit: audit.New(r.db, r.clk), Actions: &action.Service{}, Notifier: testNotifier{},
	})
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	r.svc = svc
	r.t.Cleanup(func() { _ = svc.Close() })
	table := svc.sup.table()
	table.ports = r.ports
	table.resolve = func(_ context.Context, _, actionID string) (action.Resolved, error) {
		a, ok := r.actions[actionID]
		if !ok {
			return action.Resolved{}, errors.New("no such action")
		}
		return a, nil
	}
}

func (r *rig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(q, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) start(root string) Service {
	r.t.Helper()
	v, err := r.svc.Start(context.Background(), testCaller{}, r.actions["dev"], testProject, root)
	if err != nil {
		r.t.Fatalf("Start: %v", err)
	}
	return v
}

type view struct {
	state          string
	port, restarts int
	looks          int
	watching       bool
	waiting        time.Duration
	terminalID     string
}

// view is the unit of the dev service in dir as it is now.
func (r *rig) view(dir string) view {
	table := r.svc.sup.table()
	table.mu.Lock()
	defer table.mu.Unlock()
	u := table.units[place{testProject, "dev", dir}]
	if u == nil {
		return view{}
	}
	return view{u.state, u.port, u.restarts, u.looks, u.watching, u.waiting, u.terminalID}
}

func (r *rig) waitFor(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// look moves to the next look for ports of an early launch and waits until it is done.
func (r *rig) look(dir string) {
	r.t.Helper()
	r.waitFor("the launch to be watched", func() bool { return r.view(dir).watching })
	before := r.view(dir).looks
	r.clk.Advance(earlyLook)
	r.waitFor("a look for ports", func() bool { return r.view(dir).looks > before })
}

func (r *rig) listed(dir string) Service {
	r.t.Helper()
	all, err := r.svc.List(context.Background(), testProject)
	if err != nil {
		r.t.Fatalf("List: %v", err)
	}
	i := slices.IndexFunc(all, func(v Service) bool { return v.Workdir == dir })
	if i < 0 {
		r.t.Fatal("the service is not listed")
	}
	return all[i]
}

func TestF23_A2_devInAWorktreeIsListedWithPort3000(t *testing.T) {
	r := newRig(t)
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("API_TOKEN="+testValue+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	r.actions["dev"] = a
	r.ports.own[1000] = []int{3000}

	first := r.start(testSession)
	r.look(r.worktree)

	spec := r.spawner.Spec(0)
	if spec.Kind != terminal.KindService || spec.Cwd != r.worktree {
		t.Errorf("terminal of kind %q in %q, want a service terminal in the worktree", spec.Kind, spec.Cwd)
	}
	if !slices.Contains(spec.Env, "PORT=3000") || !slices.Contains(spec.Env, "API_TOKEN="+testValue) {
		t.Error("PORT or the value of the env file is missing from the environment")
	}
	running, err := r.svc.Running(context.Background(), testProject)
	if err != nil {
		t.Fatalf("Running: %v", err)
	}
	if len(running) != 1 || running[0].ID != first.ID || running[0].ActionID != "dev" ||
		running[0].Workdir != r.worktree || running[0].State != "running" || running[0].Port != 3000 {
		t.Errorf("Running = %+v, want dev in the worktree on port 3000", running)
	}

	if again := r.start(testSession); again.ID != first.ID || r.spawner.Count() != 1 {
		t.Errorf("starting a running service gave id %q and %d processes", again.ID, r.spawner.Count())
	}
	if strings.Contains(r.log.String(), testValue) {
		t.Error("an env value is in the log")
	}
}

func TestF23_portOfTheEnvFileIsKept(t *testing.T) {
	r := newRig(t)
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("PORT=4000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	r.actions["dev"] = a
	r.start("main")
	got := r.spawner.Spec(0).Env
	if !slices.Contains(got, "PORT=4000") || slices.Contains(got, "PORT=3000") {
		t.Error("the PORT of the env file was not kept alone")
	}
}

func TestF23_unreadableEnvFileStartsNothing(t *testing.T) {
	r := newRig(t)
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("A="+testValue+"\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	_, err := r.svc.Start(context.Background(), testCaller{}, a, testProject, "main")
	if !errors.Is(err, errEnvFile) || r.spawner.Count() != 0 {
		t.Errorf("an env file that cannot be read: %d processes, refused = %v", r.spawner.Count(), errors.Is(err, errEnvFile))
	}
	if strings.Contains(r.log.String(), testValue) {
		t.Error("an env value is in the log")
	}
}

func TestF23_aTaskIsNotStarted(t *testing.T) {
	r := newRig(t)
	a := devAction()
	a.Kind = "task"
	_, err := r.svc.Start(context.Background(), testCaller{}, a, testProject, "main")
	if !errors.Is(err, errNotService) || r.spawner.Count() != 0 {
		t.Errorf("Start of a task = %v with %d processes", err, r.spawner.Count())
	}
}

func TestF23_crashesEndInCrashedWithTheLog(t *testing.T) {
	r := newRig(t)
	r.start("main")
	waits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for i, wait := range waits {
		r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
		r.spawner.Proc(i).Exit(1)
		r.waitFor("the wait before a restart", func() bool { return r.view(r.main).waiting == wait })
		if v := r.view(r.main); v.restarts != i+1 || v.state != "running" {
			t.Fatalf("after crash %d: %d restarts, state %q", i+1, v.restarts, v.state)
		}
		r.clk.Advance(wait - time.Millisecond)
		if n := r.spawner.Count(); n != i+1 {
			t.Fatalf("%d processes before the wait of %v was over, want %d", n, wait, i+1)
		}
		r.clk.Advance(time.Millisecond)
		r.waitFor("the restart", func() bool { return r.spawner.Count() == i+2 && r.view(r.main).watching })
	}

	last := r.spawner.Proc(len(waits))
	if err := last.Output([]byte("last words\n")); err != nil {
		t.Fatal(err)
	}
	last.Exit(1)
	r.waitFor("the service to be crashed", func() bool { return r.view(r.main).state == "crashed" })
	terminalID := r.view(r.main).terminalID
	r.waitFor("the row to say crashed", func() bool { return r.listed(r.main).State == "crashed" })
	r.clk.Advance(time.Hour)
	if n := r.spawner.Count(); n != len(waits)+1 {
		t.Errorf("%d processes after crashed, want %d", n, len(waits)+1)
	}
	att, err := r.terms.Attach(context.Background(), callerFor(testMember, testProject), terminalID,
		terminal.AttachRequest{Cols: 80, Rows: 24, Replay: true})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer att.Close()
	if !bytes.Contains(att.Replay, []byte("last words")) {
		t.Error("the log of the last run is gone")
	}
}

func TestF23_tenQuietMinutesSetTheCounterToZero(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	r.spawner.Proc(0).Exit(0)
	r.waitFor("the wait", func() bool { return r.view(r.main).waiting == time.Second })
	r.clk.Advance(time.Second)
	r.waitFor("the restart", func() bool { return r.spawner.Count() == 2 && r.view(r.main).watching })
	r.clk.Advance(healthyAfter)
	r.waitFor("the counter to be 0", func() bool { return r.view(r.main).restarts == 0 })
	r.spawner.Proc(1).Exit(1)
	r.waitFor("the first wait again", func() bool { return r.view(r.main).waiting == time.Second })
}

func TestF23_stopDuringAWaitStopsForGood(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	r.spawner.Proc(0).Exit(1)
	r.waitFor("the wait", func() bool { return r.view(r.main).waiting == time.Second })
	v, err := r.svc.Stop(context.Background(), testCaller{}, testProject, "dev", "main")
	if err != nil || v.State != "stopped" {
		t.Fatalf("Stop = %+v, %v", v, err)
	}
	r.clk.Advance(time.Hour)
	if n := r.spawner.Count(); n != 1 {
		t.Errorf("%d processes after the stop, want 1", n)
	}
	if got := r.listed(r.main).State; got != "stopped" {
		t.Errorf("listed state %q, want stopped", got)
	}
}

func TestF23_stopInterruptsThenCloses(t *testing.T) {
	for _, ignores := range []bool{false, true} {
		t.Run("ignores="+strconv.FormatBool(ignores), func(t *testing.T) {
			r := newRig(t)
			r.start("main")
			r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
			proc := r.spawner.Proc(0)
			done := make(chan error, 1)
			go func() {
				_, err := r.svc.Stop(context.Background(), testCaller{}, testProject, "dev", "main")
				done <- err
			}()
			r.waitFor("the interrupt", func() bool {
				return bytes.Contains(proc.Input(), []byte{3}) && r.view(r.main).waiting == stopGrace
			})
			if ignores {
				r.clk.Advance(stopGrace)
			} else {
				proc.Exit(130)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Stop: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Stop did not return")
			}
			if !proc.Exited() || (len(proc.Signals()) > 0) != ignores {
				t.Errorf("exited %v with signals %v", proc.Exited(), proc.Signals())
			}
			if got := r.listed(r.main).State; got != "stopped" || r.spawner.Count() != 1 {
				t.Errorf("state %q with %d processes", got, r.spawner.Count())
			}
		})
	}
}

func TestF23_clashAndTheServiceListensElsewhere(t *testing.T) {
	r := newRig(t)
	r.ports.busy[3000] = true
	r.ports.own[1000] = []int{3005, 3001}
	if v := r.start("main"); v.State != "running" {
		t.Fatalf("state %q, want running", v.State)
	}
	r.look(r.main)
	r.look(r.main)
	if got := r.listed(r.main); got.State != "running" || got.Port != 3001 {
		t.Errorf("state %q port %d, want running on 3001", got.State, got.Port)
	}
	if !slices.Contains(r.spawner.Spec(0).Env, "PORT=3000") {
		t.Error("PORT is not the declared port")
	}
	if n := strings.Count(r.log.String(), clashText); n != 1 {
		t.Errorf("%d warnings of a clash, want 1", n)
	}
}

func TestF23_clashAndTheServiceListensOnNothing(t *testing.T) {
	r := newRig(t)
	r.ports.busy[3000] = true
	r.start("main")
	r.look(r.main)
	if got := r.listed(r.main); got.State != "running" || got.Port != 0 {
		t.Errorf("state %q port %d, want running with no port", got.State, got.Port)
	}
}

func TestF23_clashThatEndsGivesTheDeclaredPort(t *testing.T) {
	r := newRig(t)
	r.ports.busy[3000] = true
	r.start("main")
	r.look(r.main)
	r.ports.set(func() {
		r.ports.busy[3000] = false
		r.ports.own[1000] = []int{3000}
	})
	r.look(r.main)
	if got := r.listed(r.main).Port; got != 3000 {
		t.Errorf("port %d, want 3000", got)
	}
}

func TestF23_listenerOutsideTheTreeCountsWithoutAClash(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.look(r.main)
	if got := r.listed(r.main).Port; got != 0 {
		t.Fatalf("port %d before anything listens", got)
	}
	r.ports.set(func() { r.ports.busy[3000] = true })
	r.look(r.main)
	if got := r.listed(r.main).Port; got != 3000 {
		t.Errorf("port %d, want 3000", got)
	}
	if strings.Contains(r.log.String(), clashText) {
		t.Error("a clash was logged for a port that was free at the start")
	}
}

func TestF23_looksGetRarerAfterAMinute(t *testing.T) {
	for age, want := range map[time.Duration]time.Duration{
		0: 5 * time.Second, 55 * time.Second: 5 * time.Second,
		time.Minute: 30 * time.Second, time.Hour: 30 * time.Second,
	} {
		if got := lookEvery(age); got != want {
			t.Errorf("lookEvery(%v) = %v, want %v", age, got, want)
		}
	}
}

func TestF23_aRemovedFolderStopsItsServices(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.start(testSession)
	r.waitFor("the launches to be watched", func() bool {
		return r.view(r.main).watching && r.view(r.worktree).watching
	})
	proc := r.spawner.Proc(1)
	done := make(chan error, 1)
	go func() { done <- r.svc.StopWorkdir(context.Background(), testProject, r.worktree) }()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(proc.Input(), []byte{3}) })
	proc.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StopWorkdir: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StopWorkdir did not return")
	}
	if a, b := r.listed(r.worktree).State, r.listed(r.main).State; a != "stopped" || b != "running" {
		t.Errorf("worktree %q and main %q, want stopped and running", a, b)
	}
}

func TestF23_resumeStartsWhatWasRunning(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.start(testSession)
	gone := devAction()
	gone.ID = "gone"
	if _, err := r.svc.Start(context.Background(), testCaller{}, gone, testProject, "main"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// The server stops; the action "gone" is no longer in the project file afterwards.
	_ = r.svc.Close()
	_ = r.terms.Shutdown(context.Background())
	r.exec(`UPDATE services SET state = 'stopped' WHERE workdir = ?`, r.worktree)

	r.boot(true)
	if err := r.svc.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if n := r.spawner.Count(); n != 1 {
		t.Fatalf("%d processes after Resume, want 1", n)
	}
	all, err := r.svc.List(context.Background(), testProject)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]string{}
	for _, v := range all {
		got[v.ActionID+" "+v.Workdir] = v.State
	}
	for key, want := range map[string]string{
		"dev " + r.main: "running", "dev " + r.worktree: "stopped", "gone " + r.main: "crashed",
	} {
		if got[key] != want {
			t.Errorf("%s is %q, want %q", key, got[key], want)
		}
	}
}

func TestF23_resumeDoesNothingWithTheSwitchOff(t *testing.T) {
	r := newRig(t)
	r.start("main")
	_ = r.svc.Close()
	_ = r.terms.Shutdown(context.Background())
	r.boot(false)
	if err := r.svc.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if n := r.spawner.Count(); n != 0 {
		t.Errorf("%d processes with the switch off", n)
	}
}

const otherMember = "member-2"

type otherCaller struct{ testCaller }

func (otherCaller) MemberID() string { return otherMember }

func (r *rig) addOtherMember() {
	r.t.Helper()
	r.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Two', 'member', 1)`, otherMember)
}

// stopMember runs StopMember and ends the process that it interrupts.
func (r *rig) stopMember(memberID string, proc *terminal.FakeProcess) {
	r.t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.svc.StopMember(context.Background(), memberID) }()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(proc.Input(), []byte{3}) })
	proc.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			r.t.Fatalf("StopMember: %v", err)
		}
	case <-time.After(10 * time.Second):
		r.t.Fatal("StopMember did not return")
	}
}

func TestF27_stopMemberStopsOnlyThatMembersServices(t *testing.T) {
	r := newRig(t)
	r.addOtherMember()
	r.start("main")
	if _, err := r.svc.Start(context.Background(), otherCaller{}, r.actions["dev"], testProject, testSession); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.waitFor("the launches to be watched", func() bool {
		return r.view(r.main).watching && r.view(r.worktree).watching
	})

	r.stopMember(testMember, r.spawner.Proc(0))
	if a, b := r.listed(r.main).State, r.listed(r.worktree).State; a != "stopped" || b != "running" {
		t.Errorf("the member's is %q and the other's %q, want stopped and running", a, b)
	}
	if r.spawner.Proc(1).Exited() {
		t.Error("the other member's process ended")
	}
}

func TestF27_stopMemberLeavesAServiceThatAnotherMemberRestarted(t *testing.T) {
	r := newRig(t)
	r.addOtherMember()
	r.start("main")
	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	first := r.spawner.Proc(0)
	done := make(chan error, 1)
	go func() {
		_, err := r.svc.Restart(context.Background(), otherCaller{}, r.actions["dev"], testProject, "main")
		done <- err
	}()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(first.Input(), []byte{3}) })
	first.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Restart did not return")
	}

	if err := r.svc.StopMember(context.Background(), testMember); err != nil {
		t.Fatalf("StopMember: %v", err)
	}
	if got := r.listed(r.main).State; got != "running" || r.spawner.Proc(1).Exited() {
		t.Errorf("state %q, want the other member's service running", got)
	}
}

func TestF27_resumeLeavesARemovedMembersServiceForStopMember(t *testing.T) {
	r := newRig(t)
	r.start("main")
	_ = r.svc.Close()
	_ = r.terms.Shutdown(context.Background())
	r.exec(`UPDATE members SET removed_at = 1 WHERE id = ?`, testMember)

	r.boot(true)
	if err := r.svc.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if n := r.spawner.Count(); n != 0 {
		t.Fatalf("%d processes of a removed member were started", n)
	}
	if got := r.listed(r.main).State; got != "running" {
		t.Errorf("state %q after Resume, want running, not crashed", got)
	}
	if err := r.svc.StopMember(context.Background(), testMember); err != nil {
		t.Fatalf("StopMember: %v", err)
	}
	if got := r.listed(r.main).State; got != "stopped" {
		t.Errorf("state %q after StopMember, want stopped", got)
	}
}

func TestF27_stopMemberDoesNothingWithTheSwitchOff(t *testing.T) {
	r := newRig(t)
	r.start("main")
	_ = r.svc.Close()
	_ = r.terms.Shutdown(context.Background())
	r.boot(false)
	if err := r.svc.StopMember(context.Background(), testMember); err != nil {
		t.Fatalf("StopMember: %v", err)
	}
	if got := r.listed(r.main).State; got != "running" {
		t.Errorf("state %q with the switch off, want it unchanged", got)
	}
}

func TestF23_argumentsStayApart(t *testing.T) {
	cases := []struct {
		goos, shell, want string
	}{
		{"linux", "sh", `run 'a b' 'it'\''s'`},
		{"windows", "pwsh", `run 'a b' 'it''s'`},
		{"windows", "git-bash", `run 'a b' 'it'\''s'`},
	}
	for _, c := range cases {
		got, err := commandArgs(c.goos, terminal.Resolved{ID: c.shell}, "run", []string{"a b", "it's"})
		if err != nil || got[len(got)-1] != c.want {
			t.Errorf("%s on %s: %q, %v; want the script %q", c.shell, c.goos, got, err, c.want)
		}
	}
	if _, err := commandArgs("windows", terminal.Resolved{ID: "cmd"}, "run", []string{"a&b"}); !errors.Is(err, errArgs) {
		t.Errorf("cmd with a special character = %v, want a refusal", err)
	}
}

// testDatabases is a Databases that counts its uses. No failure message prints its values.
type testDatabases struct {
	mu               sync.Mutex
	env              map[string]string
	startErr, envErr error
	used, released   int
}

func (d *testDatabases) Use(string) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.used++
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.released++
	}
}

func (d *testDatabases) StartProject(context.Context, string) error { return d.startErr }

func (d *testDatabases) LocalEnv(context.Context, string) (map[string]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.env), d.envErr
}

func (d *testDatabases) set(name, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.env[name] = value
}

func (d *testDatabases) counts() (used, released int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used, d.released
}

func (d *testDatabases) want(t *testing.T, when string, used, released int) {
	t.Helper()
	if u, r := d.counts(); u != used || r != released {
		t.Errorf("%s: %d uses and %d releases, want %d and %d", when, u, r, used, released)
	}
}

func databaseRig(t *testing.T) (*rig, *testDatabases) {
	t.Helper()
	r := newRig(t)
	d := &testDatabases{env: map[string]string{"DATABASE_URL": "postgres://" + testValue + "@127.0.0.1:5432/db"}}
	r.svc.SetDatabases(d)
	return r, d
}

// lastEnv is the value of name that counts: the last entry.
func lastEnv(entries []string, name string) (value string) {
	for _, kv := range entries {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

func TestF26_aServiceGetsTheDatabaseVariablesAndTheEnvFileWins(t *testing.T) {
	r, d := databaseRig(t)
	d.set("OTHER_URL", "from-the-database")
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("OTHER_URL=from-the-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	r.actions["dev"] = a
	r.start("main")
	got := r.spawner.Spec(0).Env
	if !strings.Contains(lastEnv(got, "DATABASE_URL"), testValue) {
		t.Error("the database variable is missing")
	}
	if lastEnv(got, "OTHER_URL") != "from-the-file" {
		t.Error("the env file did not win over the database variable")
	}
	if lastEnv(got, "PORT") != "3000" {
		t.Error("PORT is not the declared port")
	}
}

func TestF26_aServiceKeepsItsDatabaseThroughARestartAndReleasesItAtTheStop(t *testing.T) {
	r, d := databaseRig(t)
	r.start("main")
	d.want(t, "running", 1, 0)

	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	r.spawner.Proc(0).Exit(1)
	r.waitFor("the wait", func() bool { return r.view(r.main).waiting == time.Second })
	d.want(t, "waiting for the restart", 1, 0)
	d.set("DATABASE_URL", "postgres://127.0.0.1:5433/db")
	r.clk.Advance(time.Second)
	r.waitFor("the restart", func() bool { return r.spawner.Count() == 2 && r.view(r.main).watching })
	if lastEnv(r.spawner.Spec(1).Env, "DATABASE_URL") != "postgres://127.0.0.1:5433/db" {
		t.Error("the restart did not get the changed port")
	}
	d.want(t, "restarted", 1, 0)

	proc := r.spawner.Proc(1)
	done := make(chan error, 1)
	go func() {
		_, err := r.svc.Stop(context.Background(), testCaller{}, testProject, "dev", "main")
		done <- err
	}()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(proc.Input(), []byte{3}) })
	proc.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
	d.want(t, "stopped", 1, 1)
}

func TestF26_aCrashedServiceReleasesItsDatabaseOnce(t *testing.T) {
	r, d := databaseRig(t)
	r.start("main")
	for i, wait := range backoffs {
		r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
		r.spawner.Proc(i).Exit(1)
		r.waitFor("the wait", func() bool { return r.view(r.main).waiting == wait })
		r.clk.Advance(wait)
		r.waitFor("the restart", func() bool { return r.spawner.Count() == i+2 && r.view(r.main).watching })
	}
	d.want(t, "before the last crash", 1, 0)
	r.spawner.Proc(len(backoffs)).Exit(1)
	r.waitFor("the use to end", func() bool { _, released := d.counts(); return released > 0 })
	d.want(t, "crashed", 1, 1)
}

func TestF26_aFailedLaunchReleasesTheDatabase(t *testing.T) {
	r, d := databaseRig(t)
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("A=\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	if _, err := r.svc.Start(context.Background(), testCaller{}, a, testProject, "main"); !errors.Is(err, errEnvFile) {
		t.Fatalf("Start = %v, want a refusal of the env file", err)
	}
	d.want(t, "failed launch", 1, 1)
}

func TestF26_aDatabaseThatDoesNotStartLeavesTheServiceRunning(t *testing.T) {
	r, d := databaseRig(t)
	d.startErr, d.envErr = errors.New(testValue), errors.New(testValue)
	if v := r.start("main"); v.State != "running" || r.spawner.Count() != 1 {
		t.Errorf("state %q with %d processes, want running with 1", v.State, r.spawner.Count())
	}
	if !strings.Contains(r.log.String(), "did not start") {
		t.Error("there is no warning")
	}
	if strings.Contains(r.log.String(), testValue) {
		t.Error("a value is in the log")
	}
}

func TestF26_withoutDatabasesTheEnvironmentIsUnchanged(t *testing.T) {
	r := newRig(t)
	got, err := r.svc.sup.environment(context.Background(), testProject, terminal.Resolved{ID: "sh"}, devAction(),
		r.svc.sup.databaseEnv(context.Background(), testProject))
	if err != nil || !slices.Equal(got, []string{"PORT=3000"}) {
		t.Errorf("the environment has %d entries (%v), want PORT alone", len(got), err)
	}
}

func TestF26_databaseVariablesAreNamedOnceForWSL(t *testing.T) {
	t.Setenv("WSLENV", "")
	r := newRig(t)
	if err := os.WriteFile(filepath.Join(r.main, ".env"), []byte("B_URL=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := devAction()
	a.EnvFile = ".env"
	got, err := r.svc.sup.environment(context.Background(), testProject, terminal.Resolved{ID: "wsl:distro"}, a,
		[]string{"A_URL=database", "B_URL=database"})
	if err != nil {
		t.Fatalf("environment: %v", err)
	}
	if lastEnv(got, "WSLENV") != "A_URL/u:B_URL/u:PORT/u" {
		t.Error("WSLENV does not name each variable once")
	}
}

// helperVar makes TestF23_listenHelper a process that listens until its input ends.
const helperVar = "SERVICE_TEST_LISTEN"

func TestF23_listenHelper(t *testing.T) {
	if os.Getenv(helperVar) != "1" {
		return
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	fmt.Printf("PORT=%d\n", l.Addr().(*net.TCPAddr).Port)
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestF23_portOfAChildProcessIsFound(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestF23_listenHelper$")
	cmd.Env = append(os.Environ(), helperVar+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stuck := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
		stuck.Stop()
	})
	port := 0
	for output := bufio.NewScanner(out); port == 0 && output.Scan(); {
		if v, ok := strings.CutPrefix(output.Text(), "PORT="); ok {
			port, _ = strconv.Atoi(v)
		}
	}
	if port == 0 {
		t.Fatal("the child did not say its port")
	}
	got, err := Listening(os.Getpid())
	if err != nil {
		t.Fatalf("Listening: %v", err)
	}
	if !slices.Contains(got, port) {
		t.Errorf("Listening = %v, without the port %d of the child", got, port)
	}
}
