//go:build !windows

package fs_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"

	ofs "github.com/shipafk/shipafk/internal/fs"
)

// exdev makes the rename into the trash fail as across volumes and records the steps.
func exdev(x *wenv, copyFails int) func() []string {
	var mu sync.Mutex
	var seen []string
	copies := 0
	ofs.SetFault(x.wr, func(s string) error {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, s)
		switch s {
		case "trash-rename":
			return &os.LinkError{Op: "rename", Old: "src", New: "dst", Err: syscall.EXDEV}
		case "trash-copy":
			if copies++; copies == copyFails {
				return errors.New("injected fault")
			}
		}
		return nil
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// When the trash is on another volume, the delete copies then removes: the trash holds
// the whole entry and the root holds nothing of it.
func TestF11_B_deleteCrossDeviceCopiesThenRemoves(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "a.txt"), "A\n")
	write(t, filepath.Join(x.main, "dir", "x.txt"), "X\n")
	write(t, filepath.Join(x.main, "dir", "deep", "y.txt"), "Y\n")
	seen := exdev(x, 0)

	x.ok("alice", "fs.delete", pp("a.txt"))
	x.ok("alice", "fs.delete", pp("dir"))
	ms := t1.UnixMilli()
	tr := filepath.Join(x.data, "trash", projA)
	fileIs(t, filepath.Join(tr, trashed(ms, "a.txt")), "A\n")
	fileIs(t, filepath.Join(tr, trashed(ms, "dir"), "x.txt"), "X\n")
	fileIs(t, filepath.Join(tr, trashed(ms, "dir"), "deep", "y.txt"), "Y\n")
	if got := snapshot(t, x.main); len(got) != 1 {
		t.Errorf("the root still holds %d entries of the deleted ones", len(got)-1)
	}
	if s := seen(); !slices.Contains(s, "trash-rename") || !slices.Contains(s, "trash-copy") {
		t.Errorf("the delete did not go through the rename then the copy fallback (saw %q)", s)
	}
}

// A copy that fails part way leaves the source whole and no partial entry in the trash.
func TestF11_B_deleteCrossDeviceCopyFailureLeavesSourceIntact(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "dir", "a.txt"), "A\n")
	write(t, filepath.Join(x.main, "dir", "b.txt"), "B\n")
	write(t, filepath.Join(x.main, "dir", "deep", "c.txt"), "C\n")
	before := snapshot(t, x.main)
	seen := exdev(x, 2)

	if a := x.call("alice", "fs.delete", pp("dir")); a.Error == nil {
		t.Fatalf("the delete succeeded despite a failed copy")
	}
	sameTree(t, "the source after a failed cross-volume delete", before, snapshot(t, x.main))
	if got := trashOf(t, x, projA); len(got) != 0 {
		t.Errorf("a failed cross-volume delete left %q in the trash", got)
	}
	if n := len(slices.DeleteFunc(seen(), func(s string) bool { return s != "trash-copy" })); n < 2 {
		t.Errorf("the copy fallback ran %d file copies, want the failing second one", n)
	}
}
