package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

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
// restarted daemon reports, Parked the number of sessions parked.
type Result struct {
	From   string
	To     string
	Parked int
}

// Apply downloads rel, verifies it, swaps both binaries and restarts the service. Nothing
// is written before the signature checks; any failure leaves or puts back the old binaries.
// Once the binaries are swapped, cancelling ctx no longer interrupts the health wait or
// the rollback.
func (u *Updater) Apply(ctx context.Context, rel Release) (Result, error) {
	res := Result{From: u.Current}
	if u.PublicKey == "" {
		return res, errNoKey
	}
	if err := release.CheckUpgrade(u.Current, rel.Tag); err != nil {
		return res, err
	}
	name, err := release.ArchiveName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return res, err
	}
	var sums, sig, archive []byte
	for _, f := range []struct {
		dst   *[]byte
		name  string
		limit int64
	}{{&sums, release.SumsName, maxSums}, {&sig, release.SigName, maxSig}, {&archive, name, maxArchive}} {
		if *f.dst, err = u.fetch(ctx, assetURL(rel.Tag, f.name), f.limit); err != nil {
			return res, err
		}
	}
	if err := release.Verify(u.PublicKey, sums, sig, name, archive); err != nil {
		return res, err
	}

	stage, err := os.MkdirTemp(filepath.Dir(u.DaemonPath), ".update-")
	if err != nil {
		return res, fmt.Errorf("update: staging: %w", err)
	}
	defer os.RemoveAll(stage)
	s := staging{newDir: filepath.Join(stage, "new"), oldDir: filepath.Join(stage, "old"), bins: u.binaries()}
	for _, d := range []string{s.newDir, s.oldDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return res, fmt.Errorf("update: staging: %w", err)
		}
	}
	if err := release.Extract(runtime.GOOS, archive, s.newDir); err != nil {
		return res, err
	}

	if res.Parked, err = u.Parker.Park(ctx); err != nil {
		return res, fmt.Errorf("update: parking sessions: %w", err)
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.install(); err != nil {
		return res, err
	}
	if err := u.Service.Restart(u.ServiceName); err != nil {
		if rerr := u.rollback(&s); rerr != nil {
			return res, errors.Join(fmt.Errorf("update: service restart: %w", err), rerr)
		}
		return res, fmt.Errorf("update: service restart failed, previous version restored: %w", err)
	}
	v, ok := u.awaitHealthy(ctx, rel.Tag)
	if !ok {
		if rerr := u.rollback(&s); rerr != nil {
			return res, errors.Join(errNotHealthy, rerr)
		}
		return res, ErrRolledBack
	}
	res.To = v
	return res, nil
}

// binary is one installed file and its name inside the release archive.
type binary struct{ target, name string }

func (u *Updater) binaries() []binary {
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	return []binary{{u.DaemonPath, brand.DaemonBinary + exe}, {u.CLIPath, brand.CLIBinary + exe}}
}

// staging holds the verified new binaries (newDir) and, once swapped, the old ones (oldDir).
type staging struct {
	newDir, oldDir string
	bins           []binary
}

// install swaps every new binary in; if one fails, those already swapped are put back.
func (s *staging) install() error {
	for i, b := range s.bins {
		if err := swap(b.target, filepath.Join(s.newDir, b.name), filepath.Join(s.oldDir, b.name)); err != nil {
			return errors.Join(fmt.Errorf("update: swapping %s: %w", b.name, err), s.restore(s.bins[:i]))
		}
	}
	return nil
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
		keep = os.Rename
	}
	if err := keep(target, aside); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		return errors.Join(err, os.Rename(aside, target))
	}
	return nil
}
