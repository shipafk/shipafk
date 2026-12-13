//go:build !windows

// Real-process tests of the update hand-off (F-05, slice S38c-c2).
//
// What this file proves, on this Mac and on Linux CI: PROCESS-GROUP survival. The
// supervisor started by the production Handoff through platform.SpawnSession outlives the
// SIGKILL of the daemon's whole process group, then swaps, restarts, health-checks, rolls
// back and verifies the old daemon. Two controls reproduce the defect (an in-process Apply,
// and a supervisor spawned without Setsid), so losing Setsid turns the main tests red.
//
// What it does NOT prove: Linux cgroup survival under a real systemd unit, Windows
// job-object independence, or the real launchd rule. Those are manual checks owed. No real
// service manager is ever called here: launchctl, systemd and schtasks are never run; the
// "service" kills a process group and starts a script.
package update_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/update"
)

const (
	envDir      = "S38C_DIR"
	envBin      = "S38C_BIN"
	envPub      = "S38C_PUB"
	envHost     = "S38C_HOST"
	envMode     = "S38C_MODE"     // "inprocess": the daemon applies in its own process (Perform nil)
	envSpawn    = "S38C_SPAWN"    // "plain": the supervisor is started without Setsid
	envKillSelf = "S38C_KILLSELF" // the supervisor SIGKILLs itself at the first restart
)

func TestMain(m *testing.M) {
	testkit.HelperMain(m, map[string]testkit.HelperFunc{
		"fakedaemon": fakeDaemonMain,
		"supervise":  superviseHelperMain,
	})
}

// rpPaths is the layout under the short base dir (unix socket paths must fit 103 bytes).
type rpPaths struct{ dir, bin, run, ctl, daemon, cli string }

func pathsIn(dir string) rpPaths {
	cliName, daemonName := binNames()
	bin := filepath.Join(dir, "bin")
	run := filepath.Join(dir, "run")
	return rpPaths{dir: dir, bin: bin, run: run, ctl: filepath.Join(run, "ctl.sock"),
		daemon: filepath.Join(bin, daemonName), cli: filepath.Join(bin, cliName)}
}

// daemonScript is a daemon "binary": it records its pid and execs the test binary as the
// fake daemon of version, or as the supervisor when started as update-supervise. exec
// keeps the pid, so daemon.pid names the real process.
func daemonScript(version string) []byte {
	return []byte(`#!/bin/sh
echo $$ >> "$S38C_DIR/pids"
case "$1" in
update-supervise) exec env TESTKIT_HELPER=supervise GORACE=atexit_sleep_ms=0 "$S38C_BIN" "$@" ;;
*) echo $$ > "$S38C_DIR/daemon.pid"; exec env TESTKIT_HELPER=fakedaemon S38C_VERSION=` + version + ` GORACE=atexit_sleep_ms=0 "$S38C_BIN" "$@" ;;
esac
`)
}

// badScript never listens on the control socket.
func badScript() []byte {
	return []byte("#!/bin/sh\necho $$ >> \"$S38C_DIR/pids\"\necho $$ > \"$S38C_DIR/daemon.pid\"\nexec sleep 600\n")
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

type statusRep struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

func callStatus(ctx context.Context, endpoint string) (statusRep, error) {
	var s statusRep
	err := ctl.Call(ctx, endpoint, "status", nil, &s)
	return s, err
}

// rewriteRT sends every request to the parent's httptest release host.
type rewriteRT struct{ target *url.URL }

func (r rewriteRT) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = r.target.Scheme, r.target.Host, ""
	return (&http.Transport{}).RoundTrip(out)
}

// spawnDetacher is the fake daemon's service: StartDetached is the production
// platform.SpawnSession, or a plain Start in the daemon's process group for the control.
type spawnDetacher struct {
	*platform.FakeServiceManager
	plain bool
}

func (s spawnDetacher) StartDetached(spec platform.DetachSpec) error {
	if !s.plain {
		return platform.SpawnSession(spec.Program, spec.Args)
	}
	cmd := exec.Command(spec.Program, spec.Args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// killingService.Restart does what a service manager does to the daemon: it SIGKILLs the
// daemon's whole process group, waits until the daemon is gone and starts the script at
// the daemon path again in a new process group.
type killingService struct {
	*platform.FakeServiceManager
	p        rpPaths
	killSelf bool
}

func (k killingService) Restart(string) error {
	if k.killSelf {
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Minute)
	}
	b, err := os.ReadFile(filepath.Join(k.p.dir, "daemon.pid"))
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("bad daemon.pid %q", b)
	}
	appendLine(filepath.Join(k.p.dir, "events.log"), fmt.Sprintf("kill %d %d", pid, time.Now().UnixNano()))
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH); {
		if time.Now().After(deadline) {
			return errors.New("the daemon did not die")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cmd := exec.Command(k.p.daemon)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	appendLine(filepath.Join(k.p.dir, "pids"), strconv.Itoa(cmd.Process.Pid))
	appendLine(filepath.Join(k.p.dir, "events.log"), fmt.Sprintf("start %d %d", cmd.Process.Pid, time.Now().UnixNano()))
	go cmd.Wait()
	return nil
}

func helperLog(dir, name string) *slog.Logger {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(f, nil))
}

func installedFake(p rpPaths) *platform.FakeServiceManager {
	svc := platform.NewFakeServiceManager()
	name := platform.ServiceName(runtime.GOOS)
	svc.Install(platform.ServiceSpec{Name: name, Program: p.daemon})
	svc.Start(name)
	return svc
}

// fakeDaemonMain is a daemon: the real update.Control behind a ctl server with a status
// command, its Updater handing off through spawnDetacher (or applying in process).
func fakeDaemonMain([]string) int {
	p := pathsIn(os.Getenv(envDir))
	version := os.Getenv("S38C_VERSION")
	log := helperLog(p.dir, "fakedaemon.log")
	target, err := url.Parse(os.Getenv(envHost))
	if err != nil {
		return 1
	}
	inprocess := os.Getenv(envMode) == "inprocess"
	var service platform.ServiceManager = spawnDetacher{FakeServiceManager: installedFake(p), plain: os.Getenv(envSpawn) == "plain"}
	if inprocess {
		service = killingService{FakeServiceManager: installedFake(p), p: p}
	}
	u := &update.Updater{
		HTTP:        &http.Client{Transport: rewriteRT{target}},
		PublicKey:   os.Getenv(envPub),
		Current:     version,
		CLIPath:     p.cli,
		DaemonPath:  p.daemon,
		Service:     service,
		ServiceName: platform.ServiceName(runtime.GOOS),
		Parker:      &parker{log: &events{}},
		Health: func(ctx context.Context) (string, error) {
			s, err := callStatus(ctx, p.ctl)
			return s.Version, err
		},
		Clock:        clock.Real{},
		RunDir:       p.run,
		Ctl:          p.ctl,
		HealthWindow: 4 * time.Second,
	}
	c := &update.Control{
		Updater:  u,
		Config:   func() (config.Config, error) { return config.Default(p.dir), nil },
		Notifier: &recorder{},
		Log:      log,
	}
	if !inprocess {
		c.Perform = u.Handoff
	}
	os.Remove(p.ctl)
	ln, err := net.Listen("unix", p.ctl)
	if err != nil {
		log.Error("listen", "err", err)
		return 1
	}
	s := ctl.NewServer(log)
	s.Handle("status", func(context.Context, json.RawMessage) (any, error) {
		return statusRep{Version: version, PID: os.Getpid()}, nil
	})
	s.Handle(update.CtlCommand, c.Ctl)
	s.Start(ln)
	time.Sleep(10 * time.Minute)
	return 0
}

// superviseHelperMain is the supervisor: it records its ids, then runs update.Supervise
// with a service that kills the daemon's process group.
func superviseHelperMain(args []string) int {
	p := pathsIn(os.Getenv(envDir))
	pgid, _ := unix.Getpgid(0)
	sid, _ := unix.Getsid(0)
	tmp := filepath.Join(p.dir, "supervisor.ids.tmp")
	os.WriteFile(tmp, fmt.Appendf(nil, "%d %d %d\n", os.Getpid(), pgid, sid), 0o600)
	os.Rename(tmp, filepath.Join(p.dir, "supervisor.ids"))
	if len(args) != 2 || args[0] != update.SuperviseArg {
		return 2
	}
	d := update.SuperviseDeps{
		Exe:         p.daemon,
		Current:     oldVersion,
		ServiceName: platform.ServiceName(runtime.GOOS),
		DBPath:      filepath.Join(p.dir, "data.db"),
		Service:     killingService{FakeServiceManager: installedFake(p), p: p, killSelf: os.Getenv(envKillSelf) != ""},
		Health: func(ctx context.Context, endpoint string) (string, error) {
			s, err := callStatus(ctx, endpoint)
			return s.Version, err
		},
		Clock:        clock.Real{},
		HealthWindow: 4 * time.Second,
		Log:          helperLog(p.dir, "supervise.log"),
	}
	return update.Supervise(context.Background(), args[1], d)
}

// ---- parent side ----

type rp struct {
	rpPaths
	env       []string
	oldScript []byte
	newScript []byte
	origPID   int
}

// newRP lays out the base dir, publishes newDaemon as v1.3.0 and registers the kill-all
// cleanup BEFORE anything is spawned.
func newRP(t *testing.T, newDaemon []byte, extraEnv ...string) *rp {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "s38c")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &rp{rpPaths: pathsIn(dir), oldScript: daemonScript(oldVersion), newScript: newDaemon}
	t.Cleanup(func() { r.killAll(t) })
	if err := os.Mkdir(r.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.run, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.daemon, r.oldScript, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.cli, cliBody(oldVersion), 0o755); err != nil {
		t.Fatal(err)
	}
	pub, priv := newKey(t)
	h := newHost(t)
	h.publish(t, signed(t, priv, newTag, cliBody(newVersion), newDaemon))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.env = append(os.Environ(), envDir+"="+dir, envBin+"="+exe, envPub+"="+pub, envHost+"="+h.srv.URL)
	r.env = append(r.env, extraEnv...)
	return r
}

func (r *rp) recordedPIDs() []int {
	b, _ := os.ReadFile(filepath.Join(r.dir, "pids"))
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// killAll SIGKILLs every recorded pid and process group and asserts each is gone. A Setsid
// supervisor escapes a group kill of its parent, so this explicit list is required.
func (r *rp) killAll(t *testing.T) {
	pids := r.recordedPIDs()
	for _, pid := range pids {
		syscall.Kill(-pid, syscall.SIGKILL)
		syscall.Kill(pid, syscall.SIGKILL)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			if time.Now().After(deadline) {
				t.Errorf("process %d still exists after cleanup", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// startDaemon starts the old daemon script in its own process group, reaped by Wait.
func (r *rp) startDaemon(t *testing.T) {
	t.Helper()
	out, err := os.Create(filepath.Join(r.dir, "daemon.out"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(r.daemon)
	cmd.Env = r.env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r.origPID = cmd.Process.Pid
	appendLine(filepath.Join(r.dir, "pids"), strconv.Itoa(r.origPID))
	go func() {
		cmd.Wait()
		out.Close()
	}()
	if s := r.waitStatus(t, oldVersion, 10*time.Second); s.PID != r.origPID {
		t.Fatalf("status answered by pid %d, want the started daemon %d", s.PID, r.origPID)
	}
}

func (r *rp) status(timeout time.Duration) (statusRep, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return callStatus(ctx, r.ctl)
}

func (r *rp) waitStatus(t *testing.T, version string, bound time.Duration) statusRep {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		s, err := r.status(time.Second)
		if err == nil && s.Version == version {
			return s
		}
		if time.Now().After(deadline) {
			r.dumpLogs(t)
			t.Fatalf("no daemon answered status %s within %v (last: %+v, %v)", version, bound, s, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *rp) startUpdate(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var rep update.Report
	if err := ctl.Call(ctx, r.ctl, update.CtlCommand, nil, &rep); err != nil {
		t.Fatalf("ctl %s: %v", update.CtlCommand, err)
	}
	if !rep.Started || rep.Available != newVersion {
		t.Fatalf("update report = %+v, want started for %s", rep, newVersion)
	}
}

func terminalState(s string) bool {
	switch s {
	case update.StateDone, update.StateRolledBack, update.StateRollbackUnhealthy, update.StateFailed, update.StateCancelled:
		return true
	}
	return false
}

func (r *rp) awaitTerminal(t *testing.T, bound time.Duration) update.Progress {
	t.Helper()
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		if p, ok := update.ReadProgress(r.run); ok && terminalState(p.State) {
			return p
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.dumpLogs(t)
	p, ok := update.ReadProgress(r.run)
	t.Fatalf("update-result.json not terminal within %v (have %v: %+v)", bound, ok, p)
	return update.Progress{}
}

func (r *rp) dumpLogs(t *testing.T) {
	t.Helper()
	for _, name := range []string{"fakedaemon.log", "supervise.log", "events.log", "daemon.out"} {
		if b, err := os.ReadFile(filepath.Join(r.dir, name)); err == nil {
			t.Logf("%s:\n%s", name, b)
		}
	}
}

func gone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// waitGone waits until pid no longer exists.
func waitGone(pid int, bound time.Duration) bool {
	for deadline := time.Now().Add(bound); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if gone(pid) {
			return true
		}
	}
	return gone(pid)
}

type procEvent struct {
	op  string
	pid int
	at  time.Time
}

func (r *rp) events(t *testing.T) []procEvent {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(r.dir, "events.log"))
	var out []procEvent
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[1])
		ns, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("bad events.log line %q", line)
		}
		out = append(out, procEvent{f[0], pid, time.Unix(0, ns)})
	}
	return out
}

func filterEvents(evs []procEvent, op string) []procEvent {
	var out []procEvent
	for _, e := range evs {
		if e.op == op {
			out = append(out, e)
		}
	}
	return out
}

type procIDs struct{ pid, pgid, sid int }

// supervisorIDs waits for the ids the supervisor wrote about itself.
func (r *rp) supervisorIDs(t *testing.T, bound time.Duration) procIDs {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		b, err := os.ReadFile(filepath.Join(r.dir, "supervisor.ids"))
		if err == nil {
			var ids procIDs
			if _, err := fmt.Sscan(string(b), &ids.pid, &ids.pgid, &ids.sid); err == nil {
				return ids
			}
		}
		if time.Now().After(deadline) {
			r.dumpLogs(t)
			t.Fatalf("no supervisor started within %v", bound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *rp) stages(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(r.bin)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".update-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func (r *rp) assertNoLeftovers(t *testing.T) {
	t.Helper()
	if s := r.stages(t); len(s) != 0 {
		t.Errorf("stage dirs left beside the binaries: %v", s)
	}
	for _, name := range []string{jobFile, claimedFile, goFile} {
		if _, err := os.Lstat(filepath.Join(r.run, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left in the run dir (%v)", name, err)
		}
	}
}

func (r *rp) assertDaemonFile(t *testing.T, want []byte, what string) {
	t.Helper()
	if got := readFile(t, r.daemon); !bytes.Equal(got, want) {
		t.Errorf("daemon path holds %q, want the %s script", got, what)
	}
}

// assertSurvived checks the supervisor of a finished update: a different, detached process
// that wrote its terminal result after the daemon's process group was killed.
func (r *rp) assertSurvived(t *testing.T, p update.Progress) {
	t.Helper()
	if !waitGone(r.origPID, 5*time.Second) {
		t.Errorf("the original daemon %d is still alive", r.origPID)
	}
	kills := filterEvents(r.events(t), "kill")
	if len(kills) == 0 || kills[0].pid != r.origPID {
		t.Fatalf("kills = %+v, want the original daemon %d killed first", kills, r.origPID)
	}
	ids := r.supervisorIDs(t, time.Second)
	if p.PID == 0 || p.PID == r.origPID || p.PID != ids.pid {
		t.Errorf("result pid = %d, supervisor pid = %d, daemon pid = %d: want the supervisor's own pid", p.PID, ids.pid, r.origPID)
	}
	if ids.sid != ids.pid {
		t.Errorf("supervisor sid = %d, want its own pid %d (a session leader made by SpawnSession)", ids.sid, ids.pid)
	}
	if ids.pgid == r.origPID {
		t.Errorf("supervisor pgid = %d is the daemon's process group", ids.pgid)
	}
	if !p.At.After(kills[0].at) {
		t.Errorf("terminal result at %v, not after the daemon's group was killed at %v", p.At, kills[0].at)
	}
}

func TestF05_C_controlInProcessApplyDiesWithTheDaemon(t *testing.T) {
	r := newRP(t, daemonScript(newVersion), envMode+"=inprocess")
	r.startDaemon(t)
	r.startUpdate(t)
	if !waitGone(r.origPID, 20*time.Second) {
		r.dumpLogs(t)
		t.Fatalf("the daemon %d did not die in its own restart", r.origPID)
	}
	time.Sleep(2 * time.Second) // time for anything that could still restore the old daemon
	r.assertDaemonFile(t, r.newScript, "new")
	if s, err := r.status(time.Second); err == nil {
		t.Errorf("something answers status after the daemon died: %+v", s)
	}
	if starts := filterEvents(r.events(t), "start"); len(starts) != 0 {
		t.Errorf("a daemon was started again: %+v", starts)
	}
}

func TestF05_C_supervisorSurvivesDaemonDeathAndRollsBack(t *testing.T) {
	r := newRP(t, badScript())
	r.startDaemon(t)
	begin := time.Now()
	r.startUpdate(t)
	p := r.awaitTerminal(t, 25*time.Second)
	if p.State != update.StateRolledBack {
		r.dumpLogs(t)
		t.Fatalf("result = %+v, want %s", p, update.StateRolledBack)
	}
	r.assertSurvived(t, p)
	r.assertDaemonFile(t, r.oldScript, "old")
	r.assertNoLeftovers(t)
	s := r.waitStatus(t, oldVersion, 5*time.Second)
	starts := filterEvents(r.events(t), "start")
	if len(starts) < 2 {
		t.Fatalf("starts = %+v, want the bad daemon then the restored one", starts)
	}
	if s.PID == r.origPID || s.PID == starts[0].pid || s.PID != starts[len(starts)-1].pid {
		t.Errorf("status answered by pid %d; original %d, bad %d, restored %d", s.PID, r.origPID, starts[0].pid, starts[len(starts)-1].pid)
	}
	if d := time.Since(begin); d > 25*time.Second {
		t.Errorf("the rollback took %v, want under 25 s", d)
	}
}

func TestF05_C_supervisorSurvivesDaemonDeathAndCompletesTheUpdate(t *testing.T) {
	r := newRP(t, daemonScript(newVersion))
	r.startDaemon(t)
	r.startUpdate(t)
	p := r.awaitTerminal(t, 25*time.Second)
	if p.State != update.StateDone {
		r.dumpLogs(t)
		t.Fatalf("result = %+v, want %s", p, update.StateDone)
	}
	r.assertSurvived(t, p)
	r.assertDaemonFile(t, r.newScript, "new")
	r.assertNoLeftovers(t)
	s := r.waitStatus(t, newVersion, 5*time.Second)
	if s.PID == r.origPID {
		t.Errorf("status %s answered by the original daemon %d", newVersion, s.PID)
	}
}

func TestF05_C_controlUnsetsidSupervisorDiesWithTheDaemon(t *testing.T) {
	r := newRP(t, daemonScript(newVersion), envSpawn+"=plain")
	r.startDaemon(t)
	r.startUpdate(t)
	ids := r.supervisorIDs(t, 15*time.Second)
	if ids.pgid != r.origPID {
		t.Fatalf("control supervisor pgid = %d, want the daemon's group %d", ids.pgid, r.origPID)
	}
	if !waitGone(r.origPID, 15*time.Second) {
		r.dumpLogs(t)
		t.Fatalf("the daemon %d was never killed", r.origPID)
	}
	if !waitGone(ids.pid, 5*time.Second) {
		t.Fatalf("the supervisor %d survived the group kill without Setsid", ids.pid)
	}
	time.Sleep(2 * time.Second)
	if p, ok := update.ReadProgress(r.run); !ok || p.State != update.StateRunning {
		t.Errorf("result = %+v (%v), want it stuck at %s", p, ok, update.StateRunning)
	}
	r.assertDaemonFile(t, r.newScript, "new")
	if s, err := r.status(time.Second); err == nil {
		t.Errorf("something answers status: %+v", s)
	}
}

func TestF05_C_supervisorKilledAfterTheSwapLeavesOnlyLoggedResidue(t *testing.T) {
	r := newRP(t, daemonScript(newVersion), envKillSelf+"=1")
	r.startDaemon(t)
	r.startUpdate(t)
	ids := r.supervisorIDs(t, 15*time.Second)
	if !waitGone(ids.pid, 15*time.Second) {
		r.dumpLogs(t)
		t.Fatalf("the supervisor %d did not die at its restart", ids.pid)
	}
	time.Sleep(time.Second)
	r.assertDaemonFile(t, r.newScript, "new")
	if p, ok := update.ReadProgress(r.run); !ok || p.State != update.StateRunning {
		t.Errorf("result = %+v (%v), want %s", p, ok, update.StateRunning)
	}
	if gone(r.origPID) {
		t.Fatalf("the old daemon %d died, want it never restarted", r.origPID)
	}
	if s := r.waitStatus(t, oldVersion, 5*time.Second); s.PID != r.origPID {
		t.Errorf("status answered by %d, want the old daemon %d", s.PID, r.origPID)
	}
	stages := r.stages(t)
	if len(stages) != 1 {
		t.Fatalf("stage dirs = %v, want the one the supervisor left", stages)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	later := time.Now().Add(2 * time.Hour)
	update.LogLast(r.run, later, log)
	update.Sweep(r.bin, r.run, later, log)
	if !strings.Contains(buf.String(), "unfinished update") {
		t.Errorf("log = %q, want it to report the unfinished update", buf.String())
	}
	if s := r.stages(t); len(s) != 0 {
		t.Errorf("stage dirs after the sweep: %v", s)
	}
	r.assertDaemonFile(t, r.newScript, "new")
	if got := readFile(t, r.cli); !bytes.Equal(got, cliBody(newVersion)) {
		t.Errorf("cli holds %q after the sweep, want the swapped-in new one", got)
	}
}
