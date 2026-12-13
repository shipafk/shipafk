package update_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/update"
)

// Run-dir files of the hand-off (SPEC 5.3, D-56).
const (
	jobFile       = "update-job.json"
	claimedFile   = "update-job.claimed"
	cancelledFile = "update-job.cancelled"
	goFile        = "update-go"
	resultFile    = "update-result.json"
)

// hfix is the S38a fixture with v1.3.0 published and a run dir for the hand-off.
type hfix struct {
	*fixture
	runDir string
	rel    update.Release
	wg     sync.WaitGroup
	mu     sync.Mutex
	codes  []int // exit codes of the supervisors the detach hook started
}

func newHandoff(t *testing.T, newDaemon []byte) *hfix {
	t.Helper()
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), newDaemon))
	h := &hfix{fixture: f, runDir: filepath.Join(t.TempDir(), "run"), rel: update.Release{Tag: newTag}}
	f.u.RunDir = h.runDir
	f.u.Ctl = "ctl-endpoint-under-test"
	return h
}

func (h *hfix) jobPath() string { return filepath.Join(h.runDir, jobFile) }

func (h *hfix) deps() update.SuperviseDeps {
	return update.SuperviseDeps{
		Exe:         h.dmn,
		Current:     oldVersion,
		ServiceName: h.u.ServiceName,
		Service:     h.svc,
		Health: func(ctx context.Context, endpoint string) (string, error) {
			if endpoint != h.u.Ctl {
				return "", fmt.Errorf("health asked %q, want the job's endpoint", endpoint)
			}
			return h.svc.health(ctx)
		},
		Clock: h.clk,
		Log:   slog.New(slog.DiscardHandler),
	}
}

// superviseOnDetach makes the fake detacher run Supervise in a goroutine, as the real one
// starts the helper process; before runs first, inside StartDetached.
func (h *hfix) superviseOnDetach(d update.SuperviseDeps, before func(platform.DetachSpec)) {
	h.svc.FakeServiceManager.OnDetach(func(spec platform.DetachSpec) error {
		if before != nil {
			before(spec)
		}
		if len(spec.Args) != 2 {
			return fmt.Errorf("detach args = %q", spec.Args)
		}
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			code := update.Supervise(context.Background(), spec.Args[1], d)
			h.mu.Lock()
			h.codes = append(h.codes, code)
			h.mu.Unlock()
		}()
		return nil
	})
}

// handoff runs Handoff, then waits for every supervisor, while fake time runs.
func (h *hfix) handoff(t *testing.T) error {
	t.Helper()
	var err error
	h.fixture.run(t, func() {
		err = h.u.Handoff(context.Background(), h.rel)
		h.wg.Wait()
	})
	return err
}

func (h *hfix) exitCodes() []int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]int(nil), h.codes...)
}

func (h *hfix) stageDirs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".update-") {
			out = append(out, filepath.Join(h.dir, e.Name()))
		}
	}
	return out
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (h *hfix) assertGone(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if exists(filepath.Join(h.runDir, n)) {
			t.Errorf("%s left in the run dir", n)
		}
	}
}

func (h *hfix) wantResult(t *testing.T, state string) update.Progress {
	t.Helper()
	p, ok := update.ReadProgress(h.runDir)
	if !ok || p.State != state {
		t.Errorf("update-result.json = %+v (found %v), want state %q", p, ok, state)
	}
	return p
}

func (h *hfix) assertNoRestart(t *testing.T) {
	t.Helper()
	for _, c := range h.svc.Calls() {
		if c.Op != "install" && c.Op != "start" {
			t.Errorf("service call %+v, want none beyond the fixture's install and start", c)
		}
	}
}

func (h *hfix) assertNoStage(t *testing.T) {
	t.Helper()
	if s := h.stageDirs(t); len(s) != 0 {
		t.Errorf("stage dirs left: %v", s)
	}
}

type parkFunc func(context.Context) (int, error)

func (p parkFunc) Park(ctx context.Context) (int, error) { return p(ctx) }

// probeService runs before ahead of every Restart of the wrapped service.
type probeService struct {
	platform.ServiceManager
	before func()
}

func (p probeService) Restart(name string) error {
	p.before()
	return p.ServiceManager.Restart(name)
}

// plainService is a service manager that cannot start a detached helper.
type plainService struct{ platform.ServiceManager }

func TestF05_C_commitOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		newDaemon    []byte
		failRestarts int
		healthyAfter time.Duration
		removeCLI    bool
		want         string
		check        func(t *testing.T, f *fixture, err error)
	}{
		{name: "done", newDaemon: daemonBody(newVersion), want: update.StateDone, check: func(t *testing.T, f *fixture, err error) {
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			f.assertBinaries(t, newVersion)
			if got := f.log.all(); !reflect.DeepEqual(got, []string{"restart"}) {
				t.Errorf("calls = %v, want only the restart (Stage and Commit never park)", got)
			}
		}},
		{name: "unhealthy new daemon", newDaemon: []byte("broken\n"), want: update.StateRolledBack, check: func(t *testing.T, f *fixture, err error) {
			if !errors.Is(err, update.ErrRolledBack) || errors.Is(err, update.ErrRollbackUnhealthy) {
				t.Errorf("err = %v, want ErrRolledBack only", err)
			}
			f.assertBinaries(t, oldVersion)
		}},
		{name: "restart failure old answers", newDaemon: daemonBody(newVersion), failRestarts: 1, want: update.StateRolledBack, check: func(t *testing.T, f *fixture, err error) {
			if err == nil || !strings.Contains(err.Error(), "service restart failed, previous version restored") {
				t.Errorf("err = %v, want today's restart-failure message", err)
			}
			f.assertBinaries(t, oldVersion)
		}},
		{name: "old silent for 30 s", newDaemon: daemonBody(newVersion), healthyAfter: 31 * time.Second, want: update.StateRollbackUnhealthy, check: func(t *testing.T, f *fixture, err error) {
			if !errors.Is(err, update.ErrRolledBack) || !errors.Is(err, update.ErrRollbackUnhealthy) {
				t.Errorf("err = %v, want both ErrRolledBack and ErrRollbackUnhealthy", err)
			}
			f.assertBinaries(t, oldVersion)
		}},
		{name: "restore restart fails", newDaemon: daemonBody(newVersion), failRestarts: 2, want: update.StateRollbackUnhealthy, check: func(t *testing.T, f *fixture, err error) {
			if err == nil {
				t.Error("err = nil")
			}
			f.assertBinaries(t, oldVersion)
		}},
		{name: "swap fails and is undone", newDaemon: daemonBody(newVersion), removeCLI: true, want: update.StateFailed, check: func(t *testing.T, f *fixture, err error) {
			if err == nil {
				t.Error("err = nil")
			}
			if got := readFile(t, f.dmn); !bytes.Equal(got, daemonBody(oldVersion)) {
				t.Errorf("daemon holds %q, want the old one put back", got)
			}
			if got := f.log.all(); len(got) != 0 {
				t.Errorf("calls = %v, want no restart", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), tc.newDaemon))
			f.svc.failRestarts, f.svc.healthyAfter = tc.failRestarts, tc.healthyAfter
			var res update.Result
			var err error
			f.run(t, func() {
				ctx := context.Background()
				s, serr := f.u.Stage(ctx, update.Release{Tag: newTag})
				if serr != nil {
					err = serr
					return
				}
				defer s.Discard()
				if tc.removeCLI {
					os.Remove(f.cli)
				}
				res, err = f.u.Commit(ctx, s, newTag)
			})
			if res.Outcome != tc.want {
				t.Fatalf("Outcome = %q (err %v), want %q", res.Outcome, err, tc.want)
			}
			tc.check(t, f, err)
		})
	}
}

func TestF05_C_healthWindowFieldOverridesTheDefault(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	f.u.HealthWindow = 2 * time.Second
	f.svc.healthyAfter = 3 * time.Second
	if _, err := f.update(t); !errors.Is(err, update.ErrRolledBack) {
		t.Fatalf("err = %v, want ErrRolledBack with a 2 s window and a daemon healthy after 3 s", err)
	}
	f.assertBinaries(t, oldVersion)
}

func TestF05_C_handoffOrder(t *testing.T) {
	h := newHandoff(t, daemonBody(newVersion))
	var spec platform.DetachSpec
	h.u.Parker = parkFunc(func(context.Context) (int, error) {
		p, ok := update.ReadProgress(h.runDir)
		if ok && p.State == update.StateClaimed && !exists(filepath.Join(h.runDir, goFile)) {
			h.log.add("park after claim")
		} else {
			h.log.add(fmt.Sprintf("park state=%q go=%v", p.State, exists(filepath.Join(h.runDir, goFile))))
		}
		return 0, nil
	})
	d := h.deps()
	d.Service = probeService{ServiceManager: h.svc, before: func() {
		p, _ := update.ReadProgress(h.runDir)
		g, _ := os.ReadFile(filepath.Join(h.runDir, goFile))
		h.log.add(fmt.Sprintf("go=%s state=%s", strings.TrimSpace(string(g)), p.State))
	}}
	h.superviseOnDetach(d, func(s platform.DetachSpec) {
		spec = s
		stages := h.stageDirs(t)
		if len(stages) != 1 {
			t.Errorf("stage dirs at spawn = %v, want one", stages)
		} else {
			cliName, daemonName := binNames()
			for _, n := range []string{cliName, daemonName} {
				if !exists(filepath.Join(stages[0], "new", n)) {
					t.Errorf("new/%s not staged before the spawn", n)
				}
			}
			var j update.Job
			if b, err := os.ReadFile(h.jobPath()); err != nil {
				t.Errorf("job at spawn: %v", err)
			} else if err := json.Unmarshal(b, &j); err != nil {
				t.Errorf("job %s: %v", b, err)
			} else if j.V != 1 || j.Tag != newTag || j.Stage != stages[0] || j.Ctl != h.u.Ctl || !j.Deadline.After(h.clk.Now()) {
				t.Errorf("job = %+v, want v1, %s, stage %s, ctl %s, a future deadline", j, newTag, stages[0], h.u.Ctl)
			}
		}
		h.log.add("spawn")
	})
	if err := h.handoff(t); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	want := []string{"spawn", "park after claim", "go=go state=" + update.StateRunning, "restart"}
	if got := h.log.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("order = %q, want %q", got, want)
	}
	wantSpec := platform.DetachSpec{Name: platform.UpdateHelperName(runtime.GOOS), Program: h.dmn, Args: []string{update.SuperviseArg, h.jobPath()}}
	if !reflect.DeepEqual(spec, wantSpec) {
		t.Errorf("spec = %+v, want %+v", spec, wantSpec)
	}
	if got := h.svc.FakeServiceManager.Detached(); !reflect.DeepEqual(got, []platform.DetachSpec{wantSpec}) {
		t.Errorf("Detached() = %+v, want the one spec", got)
	}
	if got := h.exitCodes(); !reflect.DeepEqual(got, []int{0}) {
		t.Errorf("supervisor exit codes = %v, want [0]", got)
	}
	h.wantResult(t, update.StateDone)
	h.assertBinaries(t, newVersion)
	h.assertGone(t, jobFile, claimedFile, goFile)
	if runtime.GOOS != "windows" {
		h.assertNoStage(t)
	}
}

func TestF05_C_handoffSpawnFailureCleansUpAndParksNothing(t *testing.T) {
	h := newHandoff(t, daemonBody(newVersion))
	h.svc.FakeServiceManager.OnDetach(func(platform.DetachSpec) error { return errors.New("spawn refused") })
	if err := h.handoff(t); err == nil {
		t.Fatal("Handoff succeeded although the helper could not start")
	}
	h.assertGone(t, jobFile, claimedFile, goFile)
	h.assertNoStage(t)
	h.assertUntouched(t)
	h.assertNoRestart(t)
	h.wantResult(t, update.StateFailed)
}

func TestF05_C_handoffNoSupervisorWithin20sCancels(t *testing.T) {
	h := newHandoff(t, daemonBody(newVersion))
	h.svc.FakeServiceManager.OnDetach(func(platform.DetachSpec) error { return nil })
	begin := h.clk.Now()
	if err := h.handoff(t); err == nil {
		t.Fatal("Handoff succeeded with no supervisor")
	}
	if waited := h.clk.Now().Sub(begin); waited < 20*time.Second {
		t.Errorf("Handoff gave up after %v, want 20 s", waited)
	}
	if !exists(filepath.Join(h.runDir, cancelledFile)) {
		t.Errorf("%s missing", cancelledFile)
	}
	h.assertGone(t, jobFile, claimedFile, goFile)
	h.assertNoStage(t)
	h.assertUntouched(t)
	h.wantResult(t, update.StateFailed)

	var code int
	h.fixture.run(t, func() { code = update.Supervise(context.Background(), h.jobPath(), h.deps()) })
	if code == 0 {
		t.Error("the late supervisor exited 0")
	}
	h.assertUntouched(t)
	h.assertNoRestart(t)
	h.wantResult(t, update.StateFailed)
}

func TestF05_C_handoffClaimWonByTheSupervisorIsNeverRaced(t *testing.T) {
	h := newHandoff(t, daemonBody(newVersion))
	h.svc.FakeServiceManager.OnDetach(func(platform.DetachSpec) error {
		// a supervisor that claimed the job and never wrote a result
		return os.Rename(h.jobPath(), filepath.Join(h.runDir, claimedFile))
	})
	begin := h.clk.Now()
	if err := h.handoff(t); err == nil {
		t.Fatal("Handoff succeeded although no result ever came")
	}
	if waited := h.clk.Now().Sub(begin); waited < 20*time.Second {
		t.Errorf("Handoff gave up after %v, want at least the 20 s handshake", waited)
	}
	if s := h.stageDirs(t); len(s) != 1 {
		t.Errorf("stage dirs = %v, want the claimed stage left alone", s)
	}
	if exists(filepath.Join(h.runDir, cancelledFile)) {
		t.Errorf("%s exists although the supervisor claimed first", cancelledFile)
	}
	h.assertBinaries(t, oldVersion)
	if got := h.log.all(); len(got) != 0 {
		t.Errorf("calls = %v, want no park and no restart", got)
	}
}

func TestF05_C_handoffParkFailureAfterClaimAborts(t *testing.T) {
	h := newHandoff(t, daemonBody(newVersion))
	parkErr := errors.New("parker refused")
	h.park.err = parkErr
	h.superviseOnDetach(h.deps(), nil)
	if err := h.handoff(t); !errors.Is(err, parkErr) {
		t.Fatalf("Handoff = %v, want the park error", err)
	}
	if got := h.exitCodes(); !reflect.DeepEqual(got, []int{0}) {
		t.Errorf("supervisor exit codes = %v, want [0] (cancelled)", got)
	}
	h.wantResult(t, update.StateCancelled)
	if got := h.log.all(); !reflect.DeepEqual(got, []string{"park"}) {
		t.Errorf("calls = %v, want only the failed park", got)
	}
	h.assertBinaries(t, oldVersion)
	h.assertOnlyBinaries(t)
	h.assertGone(t, jobFile, claimedFile, goFile)
}

func TestF05_C_handoffRefusedBeforeAnyDownloadWithoutADetacher(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(h *hfix)
	}{
		{"service without StartDetached", func(h *hfix) { h.u.Service = plainService{h.svc} }},
		{"no run dir", func(h *hfix) { h.u.RunDir = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandoff(t, daemonBody(newVersion))
			tc.prep(h)
			var err error
			h.fixture.run(t, func() {
				ctx := context.Background()
				rel, lerr := h.u.Latest(ctx)
				if lerr != nil {
					err = lerr
					return
				}
				err = h.u.Handoff(ctx, rel)
			})
			if err == nil {
				t.Fatal("Handoff succeeded")
			}
			for _, r := range h.host.requests() {
				if strings.HasPrefix(r, brand.ReleaseDownloadURL) {
					t.Errorf("downloaded %s before refusing", r)
				}
			}
			h.assertUntouched(t)
			if entries, _ := os.ReadDir(h.runDir); len(entries) != 0 {
				t.Errorf("run dir holds %d files, want none", len(entries))
			}
		})
	}
}

func TestF05_C_superviseRunsCommitFromAJobReadFromDisk(t *testing.T) {
	for _, tc := range []struct {
		name         string
		newDaemon    []byte
		failRestarts int
		healthyAfter time.Duration
		state        string
		code         int
		binaries     string
	}{
		{"done", daemonBody(newVersion), 0, 0, update.StateDone, 0, newVersion},
		{"restart failure", daemonBody(newVersion), 1, 0, update.StateRolledBack, 0, oldVersion},
		{"unhealthy", []byte("broken\n"), 0, 0, update.StateRolledBack, 0, oldVersion},
		{"rollback unhealthy", daemonBody(newVersion), 0, 31 * time.Second, update.StateRollbackUnhealthy, 1, oldVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandoff(t, tc.newDaemon)
			h.svc.failRestarts, h.svc.healthyAfter = tc.failRestarts, tc.healthyAfter
			d := h.deps()
			data := t.TempDir()
			d.DBPath = filepath.Join(data, "store.db")
			for _, n := range []string{"store.db", "store.db.bak-3"} {
				if err := os.WriteFile(filepath.Join(data, n), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h.superviseOnDetach(d, nil)
			if err := h.handoff(t); err != nil {
				t.Fatalf("Handoff: %v", err)
			}
			if got := h.exitCodes(); !reflect.DeepEqual(got, []int{tc.code}) {
				t.Errorf("exit codes = %v, want [%d]", got, tc.code)
			}
			p := h.wantResult(t, tc.state)
			if tc.state != update.StateDone && (p.Error == "" || len(p.Error) > 500) {
				t.Errorf("result error = %q, want a short reason", p.Error)
			}
			if tc.state == update.StateRollbackUnhealthy && !strings.Contains(p.Error, "store.db.bak-3") {
				t.Errorf("result error = %q, want it to name the database backup", p.Error)
			}
			h.assertBinaries(t, tc.binaries)
			h.assertGone(t, jobFile, claimedFile, goFile)
			if runtime.GOOS != "windows" {
				h.assertNoStage(t)
			}
		})
	}
}

// forgery is a valid hand-off laid out by hand: a stage beside the binaries and a job.
type forgery struct {
	h     *hfix
	stage string
	job   map[string]any
	mode  os.FileMode
}

func makeStage(t *testing.T, parent, pattern string) string {
	t.Helper()
	stage, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		t.Fatal(err)
	}
	cliName, daemonName := binNames()
	for _, d := range []string{"new", "old"} {
		if err := os.Mkdir(filepath.Join(stage, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for n, b := range map[string][]byte{cliName: cliBody(newVersion), daemonName: daemonBody(newVersion)} {
		if err := os.WriteFile(filepath.Join(stage, "new", n), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return stage
}

func (g *forgery) write(t *testing.T, name string) string {
	t.Helper()
	if err := os.MkdirAll(g.h.runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(g.job)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(g.h.runDir, name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, g.mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestF05_C_superviseRefusesForgedJobs(t *testing.T) {
	type tc struct {
		name   string
		forge  func(t *testing.T, g *forgery) // returns nothing; sets g.stage to the offending path
		offend func(g *forgery) string
	}
	stageOf := func(g *forgery) string { return g.stage }
	cases := []tc{
		{"stage outside the bin dir", func(t *testing.T, g *forgery) {
			g.stage = makeStage(t, t.TempDir(), ".update-")
			g.job["stage"] = g.stage
		}, stageOf},
		{"stage not named .update-", func(t *testing.T, g *forgery) {
			os.RemoveAll(g.stage)
			g.stage = makeStage(t, g.h.dir, "staged-")
			g.job["stage"] = g.stage
		}, stageOf},
		{"bad tag", func(t *testing.T, g *forgery) { g.job["tag"] = "1.3" }, stageOf},
		{"downgrade tag", func(t *testing.T, g *forgery) { g.job["tag"] = "v1.1.0" }, stageOf},
		{"v is not 1", func(t *testing.T, g *forgery) { g.job["v"] = 2 }, stageOf},
		{"unknown JSON field", func(t *testing.T, g *forgery) { g.job["extra"] = true }, stageOf},
		{"claim deadline passed", func(t *testing.T, g *forgery) {
			g.job["deadline"] = g.h.clk.Now().Add(-time.Second).Format(time.RFC3339Nano)
		}, stageOf},
		{"new missing one binary", func(t *testing.T, g *forgery) {
			cliName, _ := binNames()
			os.Remove(filepath.Join(g.stage, "new", cliName))
		}, stageOf},
		{"job larger than 64 KiB", func(t *testing.T, g *forgery) { g.job["ctl"] = strings.Repeat("a", 70<<10) }, stageOf},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases,
			tc{"stage is a symlink", func(t *testing.T, g *forgery) {
				target := makeStage(t, t.TempDir(), ".update-")
				link := filepath.Join(g.h.dir, ".update-link")
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				g.stage = target
				g.job["stage"] = link
			}, stageOf},
			tc{"stage not 0700", func(t *testing.T, g *forgery) {
				if err := os.Chmod(g.stage, 0o755); err != nil {
					t.Fatal(err)
				}
			}, stageOf},
			tc{"job mode 0644", func(t *testing.T, g *forgery) { g.mode = 0o644 }, stageOf},
			tc{"job group writable", func(t *testing.T, g *forgery) { g.mode = 0o620 }, stageOf},
		)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHandoff(t, daemonBody(newVersion))
			g := &forgery{h: h, mode: 0o600, stage: makeStage(t, h.dir, ".update-")}
			g.job = map[string]any{"v": 1, "tag": newTag, "stage": g.stage, "ctl": h.u.Ctl,
				"deadline": h.clk.Now().Add(time.Minute).Format(time.RFC3339Nano)}
			c.forge(t, g)
			path := g.write(t, jobFile)
			var code int
			h.fixture.run(t, func() { code = update.Supervise(context.Background(), path, h.deps()) })
			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			h.assertBinaries(t, oldVersion)
			if got := h.log.all(); len(got) != 0 {
				t.Errorf("calls = %v, want no park and no service call", got)
			}
			h.assertNoRestart(t)
			h.wantResult(t, update.StateFailed)
			h.assertGone(t, claimedFile)
			if off := c.offend(g); !exists(off) {
				t.Errorf("the offending stage %s was deleted", off)
			}
		})
	}
	t.Run("job not named update-job.json", func(t *testing.T) {
		h := newHandoff(t, daemonBody(newVersion))
		g := &forgery{h: h, mode: 0o600, stage: makeStage(t, h.dir, ".update-")}
		g.job = map[string]any{"v": 1, "tag": newTag, "stage": g.stage, "ctl": h.u.Ctl,
			"deadline": h.clk.Now().Add(time.Minute).Format(time.RFC3339Nano)}
		path := g.write(t, "job.json")
		var code int
		h.fixture.run(t, func() { code = update.Supervise(context.Background(), path, h.deps()) })
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !exists(path) || !exists(g.stage) {
			t.Error("the job or the stage was touched")
		}
		h.assertBinaries(t, oldVersion)
		h.assertNoRestart(t)
	})
}

func setAge(t *testing.T, path string, now time.Time, age time.Duration) {
	t.Helper()
	at := now.Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func writeResult(t *testing.T, runDir string, p update.Progress) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, resultFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestF05_C_busyAndStartRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		terminal bool
		busy     bool
	}{
		{"young job, no result", time.Minute, false, true},
		{"13-minute-old job", 13 * time.Minute, false, false},
		{"young job, terminal result", time.Minute, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newB(t)
			b.u.RunDir = filepath.Join(t.TempDir(), "run")
			if err := os.MkdirAll(b.u.RunDir, 0o700); err != nil {
				t.Fatal(err)
			}
			performed := 0
			b.ctrl.Perform = func(context.Context, update.Release) error { performed++; return nil }
			job := filepath.Join(b.u.RunDir, jobFile)
			if err := os.WriteFile(job, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			setAge(t, job, b.clk.Now(), tc.age)
			if tc.terminal {
				writeResult(t, b.u.RunDir, update.Progress{State: update.StateDone, At: b.clk.Now()})
			}
			if got := b.u.Busy(); got != tc.busy {
				t.Errorf("Busy() = %v, want %v", got, tc.busy)
			}
			a := b.start(context.Background(), t, principal{role: rpc.RoleAdmin})
			if tc.busy {
				a.wantCode(t, "failed_precondition")
				return
			}
			if a.Error != nil {
				t.Fatalf("start refused: %+v", *a.Error)
			}
			if err := b.ctrl.Wait(); err != nil {
				t.Fatal(err)
			}
			if performed != 1 {
				t.Errorf("Perform ran %d times, want 1", performed)
			}
		})
	}
	t.Run("no run dir", func(t *testing.T) {
		if (&update.Updater{}).Busy() {
			t.Error("Busy() with no run dir")
		}
	})
}

func TestF05_C_sweep(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	lay := func(t *testing.T, jobAge time.Duration) (bin, run string) {
		bin, run = t.TempDir(), t.TempDir()
		cliName, daemonName := binNames()
		for n, body := range map[string][]byte{cliName: cliBody(oldVersion), daemonName: daemonBody(oldVersion)} {
			p := filepath.Join(bin, n)
			if err := os.WriteFile(p, body, 0o755); err != nil {
				t.Fatal(err)
			}
			setAge(t, p, now, 3*time.Hour)
		}
		for n, age := range map[string]time.Duration{".update-old": 2 * time.Hour, ".update-new": 5 * time.Minute} {
			d := filepath.Join(bin, n)
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "f"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			setAge(t, d, now, age)
		}
		for _, n := range []string{jobFile, claimedFile, cancelledFile, goFile} {
			p := filepath.Join(run, n)
			if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			setAge(t, p, now, 13*time.Minute)
		}
		setAge(t, filepath.Join(run, jobFile), now, jobAge)
		return bin, run
	}
	checkBinaries := func(t *testing.T, bin string) {
		cliName, daemonName := binNames()
		for n, body := range map[string][]byte{cliName: cliBody(oldVersion), daemonName: daemonBody(oldVersion)} {
			if got := readFile(t, filepath.Join(bin, n)); !bytes.Equal(got, body) {
				t.Errorf("%s changed", n)
			}
		}
	}
	t.Run("not pending", func(t *testing.T) {
		bin, run := lay(t, 13*time.Minute)
		update.Sweep(bin, run, now, slog.New(slog.DiscardHandler))
		if exists(filepath.Join(bin, ".update-old")) {
			t.Error(".update-old (2 h) kept")
		}
		if !exists(filepath.Join(bin, ".update-new")) {
			t.Error(".update-new (5 min) removed")
		}
		for _, n := range []string{jobFile, claimedFile, cancelledFile, goFile} {
			if exists(filepath.Join(run, n)) {
				t.Errorf("stale %s kept", n)
			}
		}
		checkBinaries(t, bin)
	})
	t.Run("pending keeps everything", func(t *testing.T) {
		bin, run := lay(t, time.Minute)
		update.Sweep(bin, run, now, slog.New(slog.DiscardHandler))
		for _, p := range []string{filepath.Join(bin, ".update-old"), filepath.Join(bin, ".update-new"),
			filepath.Join(run, jobFile), filepath.Join(run, claimedFile), filepath.Join(run, cancelledFile), filepath.Join(run, goFile)} {
			if !exists(p) {
				t.Errorf("%s removed while an update is pending", filepath.Base(p))
			}
		}
		checkBinaries(t, bin)
	})
}

func TestF05_C_logLastResult(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		state string
		at    time.Duration
		level string
	}{
		{update.StateDone, time.Minute, "level=INFO"},
		{update.StateRolledBack, time.Minute, "level=WARN"},
		{update.StateRollbackUnhealthy, time.Minute, "level=WARN"},
		{update.StateFailed, time.Minute, "level=WARN"},
		{update.StateClaimed, 20 * time.Minute, "level=WARN"},
		{update.StateRunning, 20 * time.Minute, "level=WARN"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			run := t.TempDir()
			writeResult(t, run, update.Progress{State: tc.state, Tag: newTag, From: oldVersion, To: newVersion, At: now.Add(-tc.at)})
			var buf bytes.Buffer
			update.LogLast(run, now, slog.New(slog.NewTextHandler(&buf, nil)))
			if !strings.Contains(buf.String(), tc.level) {
				t.Errorf("log = %q, want %s", buf.String(), tc.level)
			}
		})
	}
}

func TestF05_C_controlCallsPerformInsteadOfApply(t *testing.T) {
	b := newB(t)
	gate := make(chan struct{})
	var mu sync.Mutex
	var tags []string
	b.ctrl.Perform = func(_ context.Context, rel update.Release) error {
		mu.Lock()
		tags = append(tags, rel.Tag)
		mu.Unlock()
		<-gate
		return errors.New("hand-off failed")
	}
	if a := b.start(context.Background(), t, principal{role: rpc.RoleAdmin}); a.Error != nil {
		t.Fatalf("start refused: %+v", *a.Error)
	}
	b.start(context.Background(), t, principal{role: rpc.RoleAdmin}).wantCode(t, "failed_precondition")
	close(gate)
	if err := b.ctrl.Wait(); err == nil || err.Error() != "hand-off failed" {
		t.Errorf("Wait = %v, want Perform's error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(tags, []string{newTag}) {
		t.Errorf("Perform got %v, want [%s]", tags, newTag)
	}
	b.assertBinaries(t, oldVersion)
	if got := b.log.all(); len(got) != 0 {
		t.Errorf("calls = %v, want none: Apply must not run when Perform is set", got)
	}
}

func TestF05_C_controlWithoutPerformStillAppliesInProcess(t *testing.T) {
	b := newB(t)
	b.run(t, func() {
		if a := b.start(context.Background(), t, principal{role: rpc.RoleAdmin}); a.Error != nil {
			t.Errorf("start refused: %+v", *a.Error)
			return
		}
		if err := b.ctrl.Wait(); err != nil {
			t.Errorf("Wait: %v", err)
		}
	})
	b.assertBinaries(t, newVersion)
}
