//go:build windows

package confine_test

import (
	"os"
	"path/filepath"
	"testing"
)

// symlink fails the test when the runner cannot create symlinks: that needs
// SeCreateSymbolicLinkPrivilege (Developer Mode or an elevated runner), which
// the Windows CI runner provides (CI-owed).
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink (needs SeCreateSymbolicLinkPrivilege): %v", err)
	}
}

// TestF11_A4_deniesEscapingAndAbsoluteSymlinks (Windows variant): file and
// directory symlinks leading outside the root and absolute symlinks, even to a
// file inside the root, give ErrDenied without leaking the outside location; a
// relative symlink that stays inside resolves.
func TestF11_A4_deniesEscapingAndAbsoluteSymlinks(t *testing.T) {
	tr := newTree(t)
	out := `..\` + tr.outsideName
	mkdir(t, filepath.Join(tr.root, "sub"))
	symlink(t, out+`\secret.txt`, filepath.Join(tr.root, "esc"))
	symlink(t, out, filepath.Join(tr.root, "escdir"))
	symlink(t, `..\`+out+`\secret.txt`, filepath.Join(tr.root, "sub", "up"))
	symlink(t, out+`\missing.txt`, filepath.Join(tr.root, "dangling"))
	symlink(t, filepath.Join(tr.outside, "secret.txt"), filepath.Join(tr.root, "absout"))
	symlink(t, filepath.Join(tr.root, "b.txt"), filepath.Join(tr.root, "absin"))
	symlink(t, filepath.Join(tr.root, "a"), filepath.Join(tr.root, "absdir"))
	symlink(t, "b.txt", filepath.Join(tr.root, "rel"))
	r := openRoot(t, tr.root)

	for _, name := range []string{
		"esc", "escdir/secret.txt", "sub/up", "dangling", "absout", "absin", "absdir/inner.txt",
	} {
		f, err := r.Open(name)
		assertDeniedNoLeak(t, tr, "Open "+name, f, err)
	}
	for _, name := range []string{"escdir", "absdir"} {
		f, err := r.OpenDir(name)
		assertDeniedNoLeak(t, tr, "OpenDir "+name, f, err)
	}
	if got := readVia(t, r, "rel"); got != "bee" {
		t.Errorf("Open rel = %q, want %q", got, "bee")
	}
}

// TestF11_A4_deniesNonRegularFiles (Windows variant): reserved device names are
// devices, so Open and OpenDir refuse them with ErrDenied, in the root and in a
// subdirectory, whatever the case.
func TestF11_A4_deniesNonRegularFiles(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)
	for _, name := range []string{"CON", "NUL", "aux", "COM1", "LPT1", "a/NUL", "a/con", "CONIN$"} {
		f, err := r.Open(name)
		assertDeniedNoLeak(t, tr, "Open "+name, f, err)
		f, err = r.OpenDir(name)
		assertDeniedNoLeak(t, tr, "OpenDir "+name, f, err)
	}
}
