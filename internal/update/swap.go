package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/release"
)

// errNoKey refuses updates in a build without a release key (development builds).
var errNoKey = errors.New("update: this build has no release public key, so it cannot verify and will not install updates")

// SessionParker parks the live sessions before the daemon restarts (F-13, M4; a fake in M3).
type SessionParker interface {
	Park(ctx context.Context) (parked int, err error)
}

// Result reports an applied update: From is the replaced version, To the version the
// restarted daemon reports, Parked the number of sessions parked. Outcome is the state
// Commit ended in (StateDone, StateRolledBack, StateRollbackUnhealthy or StateFailed); it
// is empty when Commit never ran.
type Result struct {
	From    string
	To      string
	Parked  int
	Outcome string
}

// Staged is a verified release extracted into a stage directory beside the binaries,
// ready for Commit. Discard removes it.
type Staged struct {
	dir string
	s   staging
}

// Discard removes the stage directory; calling it again does nothing.
func (st *Staged) Discard() {
	if st != nil {
		os.RemoveAll(st.dir)
	}
}

// staged is the Staged of an existing stage directory.
func (u *Updater) staged(dir string) *Staged {
	return &Staged{dir: dir, s: staging{newDir: filepath.Join(dir, "new"), oldDir: filepath.Join(dir, "old"), bins: u.binaries()}}
}

// Apply downloads rel, verifies it, swaps both binaries and restarts the service, all in
// this process (tests and the fallback; the daemon hands off through Handoff). Nothing is
// written before the signature checks; any failure leaves or puts back the old binaries.
// Once the binaries are swapped, cancelling ctx no longer interrupts the health wait or
// the rollback.
func (u *Updater) Apply(ctx context.Context, rel Release) (Result, error) {
	st, err := u.Stage(ctx, rel)
	if err != nil {
		return Result{From: u.Current}, err
	}
	defer st.Discard()
	parked, err := u.Parker.Park(ctx)
	if err != nil {
		return Result{From: u.Current, Parked: parked}, fmt.Errorf("update: parking sessions: %w", err)
	}
	res, err := u.Commit(context.WithoutCancel(ctx), st, rel.Tag)
	res.Parked = parked
	return res, err
}

// Stage downloads rel, verifies its signature and extracts it into a new stage directory
// beside the daemon. Nothing is written before the signature checks; it parks nothing.
func (u *Updater) Stage(ctx context.Context, rel Release) (*Staged, error) {
	if u.PublicKey == "" {
		return nil, errNoKey
	}
	if err := release.CheckUpgrade(u.Current, rel.Tag); err != nil {
		return nil, err
	}
	name, err := release.ArchiveName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}
	var sums, sig, archive []byte
	for _, f := range []struct {
		dst   *[]byte
		name  string
		limit int64
	}{{&sums, release.SumsName, maxSums}, {&sig, release.SigName, maxSig}, {&archive, name, maxArchive}} {
		if *f.dst, err = u.fetch(ctx, assetURL(rel.Tag, f.name), f.limit); err != nil {
			return nil, err
		}
	}
	if err := release.Verify(u.PublicKey, sums, sig, name, archive); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp(filepath.Dir(u.DaemonPath), stagePrefix)
	if err != nil {
		return nil, fmt.Errorf("update: staging: %w", err)
	}
	st := u.staged(dir)
	for _, d := range []string{st.s.newDir, st.s.oldDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			st.Discard()
			return nil, fmt.Errorf("update: staging: %w", err)
		}
	}
	if err := release.Extract(runtime.GOOS, archive, st.s.newDir); err != nil {
		st.Discard()
		return nil, err
	}
	return st, nil
}

// Commit swaps the staged binaries in, restarts the service and waits for the new version
// to answer; otherwise it puts the old binaries back, restarts them and waits for the old
// version to answer. Result.Outcome names the end state. It does not remove the stage.
func (u *Updater) Commit(ctx context.Context, st *Staged, tag string) (Result, error) {
	res := Result{From: u.Current}
	s := &st.s
	if err, rerr := s.install(); err != nil {
		if rerr != nil {
			res.Outcome = StateRollbackUnhealthy
			return res, errors.Join(err, rerr)
		}
		res.Outcome = StateFailed
		return res, err
	}
	if err := u.Service.Restart(u.ServiceName); err != nil {
		return u.undo(ctx, s, res, fmt.Errorf("update: service restart failed, previous version restored: %w", err),
			fmt.Errorf("update: service restart: %w", err))
	}
	v, ok := u.awaitHealthy(ctx, tag)
	if !ok {
		return u.undo(ctx, s, res, ErrRolledBack, errNotHealthy)
	}
	res.To, res.Outcome = v, StateDone
	return res, nil
}

// undo rolls back after a failed restart or health check: restored is the error when the
// previous version came back (joined with ErrRollbackUnhealthy when it does not answer),
// cause the error joined with the rollback failure when it could not be put back.
func (u *Updater) undo(ctx context.Context, s *staging, res Result, restored, cause error) (Result, error) {
	err := u.rollback(ctx, s)
	switch {
	case err == nil:
		res.Outcome = StateRolledBack
		return res, restored
	case errors.Is(err, ErrRollbackUnhealthy):
		res.Outcome = StateRollbackUnhealthy
		return res, errors.Join(restored, err)
	default:
		res.Outcome = StateRollbackUnhealthy
		return res, errors.Join(cause, err)
	}
}

// binary is one installed file and its name inside the release archive.
type binary struct{ target, name string }

func (u *Updater) binaries() []binary {
	return []binary{{u.DaemonPath, exeName(brand.DaemonBinary)}, {u.CLIPath, exeName(brand.CLIBinary)}}
}

// exeName is the file name of the binary name on this OS.
func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// staging holds the verified new binaries (newDir) and, once swapped, the old ones (oldDir).
type staging struct {
	newDir, oldDir string
	bins           []binary
}

// install swaps every new binary in; if one fails, those already swapped are put back and
// rerr reports a failure to put them back.
func (s *staging) install() (err, rerr error) {
	for i, b := range s.bins {
		if err := swap(b.target, filepath.Join(s.newDir, b.name), filepath.Join(s.oldDir, b.name)); err != nil {
			return fmt.Errorf("update: swapping %s: %w", b.name, err), s.restore(s.bins[:i])
		}
	}
	return nil, nil
}

// restore swaps the old binaries back in.
func (s *staging) restore(bins []binary) error {
	var errs []error
	for _, b := range bins {
		if err := swap(b.target, filepath.Join(s.oldDir, b.name), filepath.Join(s.newDir, b.name)); err != nil {
			errs = append(errs, fmt.Errorf("update: restoring %s: %w", b.name, err))
		}
	}
	return errors.Join(errs...)
}

// swap puts staged at target and keeps the previous target at aside. On unix the old file
// is hard-linked aside and staged renamed over target, so target never goes missing.
// Windows cannot replace a running executable, only rename it, so the old one is renamed
// aside first. If staged cannot be moved in, the old file is put back.
func swap(target, staged, aside string) error {
	keep := os.Link
	if runtime.GOOS == "windows" {
		keep = rename
	}
	if err := keep(target, aside); err != nil {
		return err
	}
	if err := rename(staged, target); err != nil {
		return errors.Join(err, rename(aside, target))
	}
	return nil
}

// rename is os.Rename, retried on Windows where an exiting process or a virus scanner can
// hold the file open for a moment.
func rename(from, to string) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 5
	}
	return retry(attempts, 200*time.Millisecond, time.Sleep, func() error { return os.Rename(from, to) })
}

// retry calls fn up to attempts times, sleeping wait between calls, and returns the last
// error.
func retry(attempts int, wait time.Duration, sleep func(time.Duration), fn func() error) error {
	err := fn()
	for i := 1; i < attempts && err != nil; i++ {
		sleep(wait)
		err = fn()
	}
	return err
}
