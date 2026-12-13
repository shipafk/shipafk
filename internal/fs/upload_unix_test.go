//go:build !windows

package fs_test

import (
	"os"
	"path/filepath"
	"testing"

	ofs "github.com/shipafk/shipafk/internal/fs"
)

// Staging files are 0600 in a 0700 <data>/uploads: no other user reads a staged upload.
func TestF11_A2_stagingModes0600In0700(t *testing.T) {
	x := newUenv(t)
	data := x.payload(100*kib, 20)
	x.stage("alice", "m.bin", data, 32*kib)
	dir := filepath.Join(x.data, "uploads")
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("<data>/uploads mode %o, want 700", fi.Mode().Perm())
	}
	s := x.staged()
	if len(s) == 0 {
		t.Fatalf("no staging file after a partial upload")
	}
	for name := range s {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("staging %s mode %o, want 600", name, fi.Mode().Perm())
		}
	}
}

// A symlink leading out of the root is refused: nothing staged, nothing announced.
func TestF11_A2_symlinkEscapeRefused(t *testing.T) {
	x := newUenv(t)
	if err := os.Symlink("../outside", filepath.Join(x.main, "link")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, x.outside)
	x.refusedBegin("alice", ub("link/x.bin", 10, 0), "permission_denied")
	if s := x.staged(); len(s) != 0 {
		t.Errorf("a refused begin left %d staging files", len(s))
	}
	sameTree(t, "outside after the refused begin", before, snapshot(t, x.outside))
}

// The purge never follows a symlink out of <data>/uploads.
func TestF11_A2_purgeNeverFollowsSymlinkOut(t *testing.T) {
	x := newUenv(t)
	dir := filepath.Join(x.data, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(x.outside, "victim.txt")
	write(t, victim, "victim\n")
	old := t1.Add(-30 * day)
	if err := os.Chtimes(victim, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "zz")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(x.outside, filepath.Join(dir, "zd")); err != nil {
		t.Fatal(err)
	}
	if err := ofs.PurgeUploads(x.data, t1); err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	fileIs(t, victim, "victim\n")
}
