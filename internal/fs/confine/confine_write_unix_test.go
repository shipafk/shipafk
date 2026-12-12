//go:build !windows

package confine_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks: through a symlink
// that leaves the root, or any absolute symlink, the write side and Stat give
// ErrDenied and nothing outside is created, moved, read or removed. A symlink
// in the last element is acted on as the link entry inside the root: Create
// gives fs.ErrExist, Remove and RemoveAll drop only the link.
func TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks(t *testing.T) {
	tr := newTree(t)
	out := "../" + tr.outsideName
	symlink(t, out+"/secret.txt", filepath.Join(tr.root, "esc"))
	symlink(t, out, filepath.Join(tr.root, "escdir"))
	symlink(t, out+"/missing.txt", filepath.Join(tr.root, "dangling"))
	symlink(t, tr.outside, filepath.Join(tr.root, "absoutdir"))
	symlink(t, filepath.Join(tr.root, "b.txt"), filepath.Join(tr.root, "absin"))
	symlink(t, filepath.Join(tr.root, "a"), filepath.Join(tr.root, "absdir"))
	r := openRoot(t, tr.root)

	for _, name := range []string{
		"escdir/new.txt", "escdir/secret.txt", "absoutdir/new.txt", "absoutdir/secret.txt", "absdir/new.txt",
	} {
		for op, call := range writeOps(r, name) {
			f, err := call()
			assertDeniedNoLeak(t, tr, op+" "+name, f, err)
		}
	}
	for _, name := range []string{"esc", "dangling", "absin", "escdir", "absoutdir"} {
		_, err := r.Stat(name)
		assertDeniedNoLeak(t, tr, "Stat "+name, nil, err)
		fi, err := r.Lstat(name)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("Lstat %s: %v, want the link itself", name, err)
		}
	}
	for _, name := range []string{"esc", "dangling", "escdir"} {
		f, err := r.Create(name, 0o644)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, fs.ErrExist) {
			t.Errorf("Create %s: err = %v, want fs.ErrExist (never through the link)", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(tr.outside, "missing.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Create through a dangling link created the outside target")
	}
	if err := r.Remove("esc"); err != nil {
		t.Errorf("Remove esc: %v", err)
	}
	if err := r.RemoveAll("escdir"); err != nil {
		t.Errorf("RemoveAll escdir: %v", err)
	}
	for _, name := range []string{"esc", "escdir"} {
		if _, err := os.Lstat(filepath.Join(tr.root, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: link still present after removal", name)
		}
	}
	assertTreeIntact(t, tr)
}

// TestF11_A4_writeSideOnlyThroughRootHandle: after the root directory is moved
// and its old path replaced by a symlink to the outside directory, Create,
// Mkdir and Rename still act on the original tree and never outside.
func TestF11_A4_writeSideOnlyThroughRootHandle(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)
	moved := tr.root + "-moved"
	if err := os.Rename(tr.root, moved); err != nil {
		t.Fatalf("rename root: %v", err)
	}
	symlink(t, tr.outside, tr.root)

	f, err := r.Create("new.txt", 0o644)
	if err != nil {
		t.Fatalf("Create new.txt after the move: %v", err)
	}
	_ = f.Close()
	if err := r.Mkdir("d", 0o755); err != nil {
		t.Fatalf("Mkdir d after the move: %v", err)
	}
	if err := r.Rename("new.txt", "d/new.txt"); err != nil {
		t.Fatalf("Rename after the move: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(moved, "d", "new.txt")); err != nil {
		t.Errorf("d/new.txt not in the moved tree: %v", err)
	}
	entries, err := os.ReadDir(tr.outside)
	if err != nil {
		t.Fatalf("list outside: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "secret.txt" {
		t.Errorf("the outside directory changed through the old root path")
	}
}
