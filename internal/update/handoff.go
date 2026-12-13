package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/platform"
)

// Hand-off files in the run directory (SPEC 5.3), all 0600 and written atomically.
const (
	jobFile       = "update-job.json"
	claimedFile   = "update-job.claimed"
	cancelledFile = "update-job.cancelled"
	goFile        = "update-go"
	resultFile    = "update-result.json"
)

// stagePrefix starts the name of every stage directory beside the binaries.
const stagePrefix = ".update-"

// Hand-off timing, all on the Updater's or the supervisor's clock.
const (
	handshakeWait = 20 * time.Second // the supervisor has this long to claim the job
	claimGrace    = 5 * time.Second  // wait for the result of a job claimed during the cancel
	parkBound     = 60 * time.Second // bound of parking the sessions
	goWait        = 90 * time.Second // the supervisor waits this long for update-go
	claimDeadline = 60 * time.Second // a job is valid this long after it was written
	pendingWindow = 12 * time.Minute // a job or claim younger than this is a pending update
	sweepAge      = time.Hour        // stage directories older than this are removed
	pollEvery     = 100 * time.Millisecond
	maxJob        = 64 << 10 // largest job file the supervisor reads
	maxError      = 500      // longest error text in update-result.json
)

// States of update-result.json; Commit's Result.Outcome is one of done, rolled_back,
// rollback_unhealthy and failed.
const (
	StateClaimed           = "claimed"
	StateRunning           = "running"
	StateDone              = "done"
	StateRolledBack        = "rolled_back"
	StateRollbackUnhealthy = "rollback_unhealthy"
	StateFailed            = "failed"
	StateCancelled         = "cancelled"
)

// Job is update-job.json, the daemon's request to the supervisor. It names no binary path:
// the supervisor derives those from its own executable and checks Stage against them.
type Job struct {
	V        int       `json:"v"`
	Tag      string    `json:"tag"`
	Stage    string    `json:"stage"`
	Ctl      string    `json:"ctl"`
	Deadline time.Time `json:"deadline"`
}

// Progress is update-result.json, written by whichever side last changed the update's
// state. Error is a short reason of at most 500 bytes.
type Progress struct {
	State string    `json:"state"`
	Tag   string    `json:"tag"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	Error string    `json:"error"`
	PID   int       `json:"pid"`
	At    time.Time `json:"at"`
}

// ReadProgress reads update-result.json of runDir; false when it is missing or unreadable.
func ReadProgress(runDir string) (Progress, bool) {
	b, err := os.ReadFile(filepath.Join(runDir, resultFile))
	if err != nil {
		return Progress{}, false
	}
	var p Progress
	if err := json.Unmarshal(b, &p); err != nil {
		return Progress{}, false
	}
	return p, true
}

func terminal(state string) bool {
	switch state {
	case StateDone, StateRolledBack, StateRollbackUnhealthy, StateFailed, StateCancelled:
		return true
	}
	return false
}

// writeAtomic writes b to path, mode 0600, through a temporary file and a rename.
func writeAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// writeProgress stamps p and writes it as update-result.json of runDir.
func writeProgress(runDir string, p Progress, now time.Time) error {
	p.Error, p.PID, p.At = clip(p.Error, maxError), os.Getpid(), now
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(runDir, resultFile), b)
}

// clip cuts s to at most n bytes without splitting a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:max(n, 0)], "")
}

// pending reports an update in flight in runDir: a job or claim younger than the pending
// window by mtime, and no terminal result.
func pending(runDir string, now time.Time) bool {
	young := false
	for _, n := range []string{jobFile, claimedFile} {
		if fi, err := os.Lstat(filepath.Join(runDir, n)); err == nil && now.Sub(fi.ModTime()) < pendingWindow {
			young = true
		}
	}
	if !young {
		return false
	}
	p, ok := ReadProgress(runDir)
	return !ok || !terminal(p.State)
}

// Busy reports an update handed off and not finished; false when RunDir is empty.
func (u *Updater) Busy() bool {
	return u.RunDir != "" && pending(u.RunDir, u.Clock.Now())
}

// Handoff stages rel and hands it to a supervisor started through the service manager's
// Detacher, so the swap, the restart, the health check and the rollback outlive this
// daemon. It refuses before any download when the service manager has no Detacher, RunDir
// is empty or an update is pending. It returns once the supervisor has claimed the job and
// the sessions are parked; from then on the stage belongs to the supervisor.
func (u *Updater) Handoff(ctx context.Context, rel Release) error {
	det, ok := u.Service.(platform.Detacher)
	if !ok {
		return errors.New("update: this service manager cannot start the update helper, so updates are not installed here yet")
	}
	if u.RunDir == "" {
		return errors.New("update: no run directory for the update hand-off")
	}
	if u.Busy() {
		return errors.New("update: an update is already running")
	}
	st, err := u.Stage(ctx, rel)
	if err != nil {
		return err
	}
	runDir, err := filepath.Abs(u.RunDir)
	if err == nil {
		err = os.MkdirAll(runDir, 0o700)
	}
	if err != nil {
		st.Discard()
		return fmt.Errorf("update: run directory: %w", err)
	}
	failed := func(reason string) {
		writeProgress(runDir, Progress{State: StateFailed, Tag: rel.Tag, From: u.Current, Error: reason}, u.Clock.Now())
	}
	file := func(n string) string { return filepath.Join(runDir, n) }
	for _, n := range []string{jobFile, claimedFile, cancelledFile, goFile, resultFile} {
		os.Remove(file(n))
	}
	b, err := json.Marshal(Job{V: 1, Tag: rel.Tag, Stage: st.dir, Ctl: u.Ctl, Deadline: u.Clock.Now().Add(claimDeadline)})
	if err == nil {
		err = writeAtomic(file(jobFile), b)
	}
	if err != nil {
		st.Discard()
		return fmt.Errorf("update: writing the update job: %w", err)
	}
	spec := platform.DetachSpec{Name: platform.UpdateHelperName(runtime.GOOS), Program: u.DaemonPath, Args: []string{SuperviseArg, file(jobFile)}}
	if err := det.StartDetached(spec); err != nil {
		os.Remove(file(jobFile))
		st.Discard()
		failed("the update helper could not start")
		return fmt.Errorf("update: starting the update helper: %w", err)
	}

	p, ok := u.awaitProgress(ctx, handshakeWait)
	if !ok {
		// The rename is the only arbiter: whoever moves update-job.json first owns the stage.
		if os.Rename(file(jobFile), file(cancelledFile)) == nil {
			st.Discard()
			failed("update helper did not start")
			return errors.New("update: the update helper did not start within 20 s")
		}
		if p, ok = u.awaitProgress(ctx, claimGrace); !ok {
			return errors.New("update: the update helper claimed the update but did not report")
		}
	}
	if p.State != StateClaimed {
		st.Discard()
		return fmt.Errorf("update: the update helper refused the update (%s): %s", p.State, p.Error)
	}

	pctx, cancel := context.WithCancel(ctx)
	t := u.Clock.AfterFunc(parkBound, cancel)
	_, err = u.Parker.Park(pctx)
	t.Stop()
	cancel()
	if err != nil {
		writeAtomic(file(goFile), []byte("abort\n"))
		st.Discard()
		return fmt.Errorf("update: parking sessions: %w", err)
	}
	if err := writeAtomic(file(goFile), []byte("go\n")); err != nil {
		return fmt.Errorf("update: confirming the update to its helper: %w", err)
	}
	return nil
}

// awaitProgress polls update-result.json for up to d on u.Clock until it holds a state.
func (u *Updater) awaitProgress(ctx context.Context, d time.Duration) (Progress, bool) {
	deadline := u.Clock.Now().Add(d)
	for {
		if p, ok := ReadProgress(u.RunDir); ok && p.State != "" {
			return p, true
		}
		if !u.Clock.Now().Before(deadline) || ctx.Err() != nil {
			return Progress{}, false
		}
		<-u.Clock.After(pollEvery)
	}
}

func orDiscard(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return log
}

// Sweep removes what a finished, failed or interrupted update left behind: stage
// directories in binDir older than 1 h and hand-off files in runDir older than 12 min. It
// does nothing while an update is pending. The result file stays for LogLast.
func Sweep(binDir, runDir string, now time.Time, log *slog.Logger) {
	log = orDiscard(log)
	if pending(runDir, now) {
		return
	}
	entries, _ := os.ReadDir(binDir)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), stagePrefix) {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > sweepAge {
			if err := os.RemoveAll(filepath.Join(binDir, e.Name())); err != nil {
				log.Warn("update: cannot remove a stale update stage", "dir", e.Name(), "err_type", fmt.Sprintf("%T", err))
			} else {
				log.Info("update: removed a stale update stage", "dir", e.Name())
			}
		}
	}
	for _, n := range []string{jobFile, claimedFile, cancelledFile, goFile} {
		path := filepath.Join(runDir, n)
		if fi, err := os.Lstat(path); err == nil && now.Sub(fi.ModTime()) > pendingWindow {
			os.Remove(path)
		}
	}
}

// LogLast logs the last update result at daemon start: Info for done and cancelled, Warn
// for any failure and for a claimed or running result nobody has worked on for 12 min.
func LogLast(runDir string, now time.Time, log *slog.Logger) {
	log = orDiscard(log)
	p, ok := ReadProgress(runDir)
	if !ok {
		return
	}
	attrs := []any{"state", p.State, "tag", p.Tag, "from", p.From, "to", p.To, "at", p.At}
	switch p.State {
	case StateDone, StateCancelled:
		log.Info("last update", attrs...)
	case StateClaimed, StateRunning:
		if now.Sub(p.At) < pendingWindow {
			log.Info("update in progress", attrs...)
			return
		}
		log.Warn("unfinished update: its helper stopped before the end; the installed binaries may not match the running daemon, and install repairs them", attrs...)
	default:
		log.Warn("last update did not complete", append(attrs, "error", p.Error)...)
	}
}
