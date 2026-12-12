//go:build windows

package confine_test

import (
	"path/filepath"
	"testing"
)

// TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks (Windows variant):
// through a directory symlink leading outside the root, or any absolute
// symlink, the write side and Stat give ErrDenied and nothing changes.
func TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks(t *testing.T) {
	tr := newTree(t)
	out := `..\` + tr.outsideName
	symlink(t, out+`\secret.txt`, filepath.Join(tr.root, "esc"))
	symlink(t, out, filepath.Join(tr.root, "escdir"))
	symlink(t, tr.outside, filepath.Join(tr.root, "absoutdir"))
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
	for _, name := range []string{"esc", "escdir", "absoutdir", "absdir"} {
		_, err := r.Stat(name)
		assertDeniedNoLeak(t, tr, "Stat "+name, nil, err)
	}
	assertTreeIntact(t, tr)
}
