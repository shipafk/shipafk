package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/release"
)

// SuperviseArg is the hidden daemon mode `<daemon> update-supervise <job>` that finishes an
// update handed off by Handoff.
const SuperviseArg = "update-supervise"

// SuperviseDeps are the inputs of Supervise. Exe is the supervisor's own executable, the
// installed daemon: the binary paths and the stage location are derived from it, never
// taken from the job. Current is its version, DBPath the database whose newest backup a
// failed rollback names. Service nil fails the update.
type SuperviseDeps struct {
	Exe, Current, ServiceName, DBPath string
	Service                           platform.ServiceManager
	Health                            func(ctx context.Context, endpoint string) (string, error)
	Clock                             clock.Clock
	HealthWindow                      time.Duration
	Log                               *slog.Logger
}

// Supervise claims the job at jobPath, checks it, waits for the daemon's go, commits the
// staged release (swap, restart, health check, verified rollback) and writes the outcome
// to update-result.json. It returns the exit code: 0 for done, rolled_back and cancelled,
// 1 for any other end, 2 for a job path that is not update-job.json. A job that fails a
// check is refused and its stage is left alone.
func Supervise(ctx context.Context, jobPath string, d SuperviseDeps) int {
	log := orDiscard(d.Log)
	if filepath.Base(jobPath) != jobFile {
		log.Error("update helper: the job file is not " + jobFile)
		return 2
	}
	runDir := filepath.Dir(jobPath)
	file := func(n string) string { return filepath.Join(runDir, n) }
	if err := os.Rename(jobPath, file(claimedFile)); err != nil {
		log.Warn("update helper: no job to claim (cancelled by the daemon or never written)", "err_type", fmt.Sprintf("%T", err))
		return 1
	}
	log.Info("update helper: job claimed")
	progress := func(p Progress) {
		p.From = d.Current
		if err := writeProgress(runDir, p, d.Clock.Now()); err != nil {
			log.Warn("update helper: cannot write the result", "state", p.State, "err_type", fmt.Sprintf("%T", err))
		}
	}
	j, err := readJob(file(claimedFile), d)
	if err != nil {
		log.Error("update helper: job refused", "reason", err.Error())
		progress(Progress{State: StateFailed, Error: err.Error()}) // a refused job's fields are not echoed
		os.Remove(file(claimedFile))
		return 1
	}
	progress(Progress{State: StateClaimed, Tag: j.Tag})

	switch confirmation(file(goFile), d.Clock) {
	case "abort":
		log.Info("update helper: the daemon cancelled the update")
		progress(Progress{State: StateCancelled, Tag: j.Tag})
		os.Remove(file(claimedFile))
		os.Remove(file(goFile))
		return 0
	case "":
		log.Error("update helper: the daemon never confirmed the update")
		progress(Progress{State: StateFailed, Tag: j.Tag, Error: "the daemon never confirmed the update"})
		os.RemoveAll(j.Stage)
		os.Remove(file(claimedFile))
		return 1
	}
	progress(Progress{State: StateRunning, Tag: j.Tag})
	log.Info("update helper: installing", "tag", j.Tag)

	u := &Updater{
		Current:      d.Current,
		CLIPath:      filepath.Join(filepath.Dir(d.Exe), exeName(brand.CLIBinary)),
		DaemonPath:   d.Exe,
		Service:      d.Service,
		ServiceName:  d.ServiceName,
		Health:       func(ctx context.Context) (string, error) { return d.Health(ctx, j.Ctl) },
		Clock:        d.Clock,
		HealthWindow: d.HealthWindow,
	}
	res, err := u.Commit(ctx, u.staged(j.Stage), j.Tag)
	p := Progress{State: res.Outcome, Tag: j.Tag, To: res.To}
	if err != nil {
		p.Error = err.Error()
		if b := newestBackup(d.DBPath); b != "" && res.Outcome == StateRollbackUnhealthy {
			suffix := "; database backup " + b
			p.Error = clip(p.Error, maxError-len(suffix)) + suffix
		}
	}
	progress(p)
	log.Info("update helper: finished", "state", res.Outcome, "tag", j.Tag, "err", p.Error)
	os.Remove(file(claimedFile))
	os.Remove(file(goFile))
	if runtime.GOOS != "windows" {
		// Windows keeps the stage: the old executable image in stage/old is still in use
		// until the old daemon exits; Sweep removes it later.
		os.RemoveAll(j.Stage)
	}
	if res.Outcome == StateDone || res.Outcome == StateRolledBack {
		return 0
	}
	return 1
}

// readJob reads and checks the claimed job: a private regular file of at most 64 KiB
// holding exactly a v1 Job, a newer release tag, an unexpired claim deadline and a stage
// that is a private real directory named .update-* beside d.Exe, holding the new binaries.
func readJob(path string, d SuperviseDeps) (Job, error) {
	var j Job
	if d.Service == nil {
		return j, errors.New("no service manager on this system")
	}
	fi, err := os.Lstat(path)
	switch {
	case err != nil || !fi.Mode().IsRegular():
		return j, errors.New("the job file is not a regular file")
	case runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0:
		return j, errors.New("the job file is open to other users")
	case fi.Size() > maxJob:
		return j, errors.New("the job file is larger than 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return j, errors.New("the job file cannot be read")
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, maxJob+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		return Job{}, errors.New("the job file is not a valid update job")
	}
	if j.V != 1 {
		return j, errors.New("unsupported update job version")
	}
	if err := release.CheckUpgrade(d.Current, j.Tag); err != nil {
		return j, errors.New("the job does not name a newer release")
	}
	if !d.Clock.Now().Before(j.Deadline) {
		return j, errors.New("the job claim deadline has passed")
	}
	if !filepath.IsAbs(j.Stage) || filepath.Clean(j.Stage) != j.Stage ||
		filepath.Dir(j.Stage) != filepath.Dir(d.Exe) || !strings.HasPrefix(filepath.Base(j.Stage), stagePrefix) {
		return j, errors.New("the stage is not an update stage beside the installed binaries")
	}
	for _, dir := range []string{j.Stage, filepath.Join(j.Stage, "new"), filepath.Join(j.Stage, "old")} {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return j, errors.New("the stage is not a real directory")
		}
	}
	if fi, _ := os.Lstat(j.Stage); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		return j, errors.New("the stage is not private (0700)")
	}
	for _, n := range []string{exeName(brand.DaemonBinary), exeName(brand.CLIBinary)} {
		if fi, err := os.Lstat(filepath.Join(j.Stage, "new", n)); err != nil || !fi.Mode().IsRegular() {
			return j, errors.New("the stage does not hold both new binaries")
		}
	}
	return j, nil
}

// confirmation waits up to goWait for update-go and returns "go", "abort" or "" on timeout.
func confirmation(path string, clk clock.Clock) string {
	deadline := clk.Now().Add(goWait)
	for {
		if b, err := os.ReadFile(path); err == nil {
			switch s := strings.TrimSpace(string(b)); s {
			case "go", "abort":
				return s
			}
		}
		if !clk.Now().Before(deadline) {
			return ""
		}
		<-clk.After(pollEvery)
	}
}

// newestBackup is the base name of the highest-numbered <dbPath>.bak-N, "" when none.
func newestBackup(dbPath string) string {
	if dbPath == "" {
		return ""
	}
	entries, _ := os.ReadDir(filepath.Dir(dbPath))
	prefix, best, name := filepath.Base(dbPath)+".bak-", -1, ""
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), prefix)
		if n, err := strconv.Atoi(rest); ok && err == nil && n > best {
			best, name = n, e.Name()
		}
	}
	return name
}
