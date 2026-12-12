package confine_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/shipafk/shipafk/internal/fs/confine"
)

// writeOps calls every name-taking method of the write side and Stat/Lstat
// with name; Rename is tried with name in each position.
func writeOps(r *confine.Root, name string) map[string]func() (*os.File, error) {
	return map[string]func() (*os.File, error){
		"Create":     func() (*os.File, error) { return r.Create(name, 0o644) },
		"Mkdir":      func() (*os.File, error) { return nil, r.Mkdir(name, 0o755) },
		"RenameFrom": func() (*os.File, error) { return nil, r.Rename(name, "moved.txt") },
		"RenameTo":   func() (*os.File, error) { return nil, r.Rename("b.txt", name) },
		"Remove":     func() (*os.File, error) { return nil, r.Remove(name) },
		"RemoveAll":  func() (*os.File, error) { return nil, r.RemoveAll(name) },
		"Stat":       func() (*os.File, error) { _, err := r.Stat(name); return nil, err },
		"Lstat":      func() (*os.File, error) { _, err := r.Lstat(name); return nil, err },
	}
}

// assertTreeIntact checks that the fixture files are unchanged after refused calls.
func assertTreeIntact(t *testing.T, tr tree) {
	t.Helper()
	for p, want := range map[string]string{
		filepath.Join(tr.root, "b.txt"):          "bee",
		filepath.Join(tr.root, "a", "inner.txt"): "inner",
		filepath.Join(tr.outside, "secret.txt"):  tr.secret,
	} {
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Errorf("fixture %s changed or missing after refused calls", filepath.Base(p))
		}
	}
	if _, err := os.Lstat(filepath.Join(tr.root, "moved.txt")); err == nil {
		t.Errorf("a refused Rename created moved.txt")
	}
}

// TestF11_A4_writeSideDeniesEveryPathFormAndTheRoot: Create, Mkdir, Rename
// (either argument), Remove, RemoveAll, Stat and Lstat refuse the same path
// forms as Open, before touching anything; the write side also refuses the
// root itself. Nothing in the tree or outside changes.
func TestF11_A4_writeSideDeniesEveryPathFormAndTheRoot(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)
	bad := []string{
		"", "..", "a/..", "./a/../b.txt", "../" + tr.outsideName + "/secret.txt",
		filepath.Join(tr.root, "b.txt"), filepath.Join(tr.outside, "secret.txt"), "/b.txt",
		"b.txt\x00", `a\inner.txt`, `..\` + tr.outsideName, "C:b.txt", `C:\b.txt`,
		`\\server\share\b.txt`, "//server/share/b.txt", `\\?\C:\b.txt`, "b.txt:stream", "a::$INDEX_ALLOCATION",
	}
	for _, name := range bad {
		for op, call := range writeOps(r, name) {
			f, err := call()
			assertDeniedNoLeak(t, tr, op+" "+strconv.Quote(name), f, err)
		}
	}
	for _, name := range []string{".", "./", "./.", "a/./.."} {
		for op, call := range writeOps(r, name) {
			if op == "Stat" || op == "Lstat" {
				continue
			}
			f, err := call()
			assertDeniedNoLeak(t, tr, op+" root "+strconv.Quote(name), f, err)
		}
	}
	assertTreeIntact(t, tr)
}

// TestF11_A4_writeSideWorksInsideTheRoot: the controls. Create is exclusive,
// a temp-then-Rename save replaces the target, and a missing or existing name
// keeps its fs error (not ErrDenied) naming only the caller's relative path.
func TestF11_A4_writeSideWorksInsideTheRoot(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)

	f, err := r.Create("a/.tmp-save", 0o600)
	if err != nil {
		t.Fatalf("Create a/.tmp-save: %v", err)
	}
	if _, err := f.WriteString("new inner"); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close temp: %v", err)
	}
	if err := r.Rename("a/.tmp-save", "a/inner.txt"); err != nil {
		t.Fatalf("Rename temp onto a/inner.txt: %v", err)
	}
	if got := readVia(t, r, "a/inner.txt"); got != "new inner" {
		t.Errorf("a/inner.txt after save = %q, want %q", got, "new inner")
	}

	if err := r.Mkdir("d", 0o755); err != nil {
		t.Fatalf("Mkdir d: %v", err)
	}
	if fi, err := r.Stat("d"); err != nil || !fi.IsDir() {
		t.Errorf("Stat d: %v, want a directory", err)
	}
	if fi, err := r.Lstat("./b.txt"); err != nil || !fi.Mode().IsRegular() || fi.Size() != 3 {
		t.Errorf("Lstat ./b.txt: %v, want a 3-byte regular file", err)
	}
	if err := r.Rename("b.txt", "d/b.txt"); err != nil {
		t.Fatalf("Rename b.txt d/b.txt: %v", err)
	}
	if got := readVia(t, r, "d/b.txt"); got != "bee" {
		t.Errorf("d/b.txt = %q, want %q", got, "bee")
	}

	for what, err := range map[string]error{
		"Create existing":  func() error { _, err := r.Create("d/b.txt", 0o644); return err }(),
		"Mkdir existing":   r.Mkdir("d", 0o755),
		"Remove non-empty": r.Remove("d"),
	} {
		if !errors.Is(err, fs.ErrExist) || errors.Is(err, confine.ErrDenied) {
			t.Errorf("%s: err = %v, want fs.ErrExist", what, err)
		}
	}
	for what, err := range map[string]error{
		"Stat missing":          func() error { _, err := r.Stat("nope"); return err }(),
		"Lstat missing":         func() error { _, err := r.Lstat("a/nope"); return err }(),
		"Create in missing dir": func() error { _, err := r.Create("nope/x", 0o644); return err }(),
		"Mkdir in missing dir":  r.Mkdir("nope/x", 0o755),
		"Rename missing":        r.Rename("nope", "x"),
		"Remove missing":        r.Remove("nope"),
	} {
		if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, confine.ErrDenied) {
			t.Errorf("%s: err = %v, want fs.ErrNotExist", what, err)
		}
	}
	if err := r.RemoveAll("nope"); err != nil {
		t.Errorf("RemoveAll missing: %v, want nil", err)
	}

	if err := r.Remove("d/b.txt"); err != nil {
		t.Fatalf("Remove d/b.txt: %v", err)
	}
	if err := r.Remove("d"); err != nil {
		t.Fatalf("Remove empty d: %v", err)
	}
	if err := r.RemoveAll("a"); err != nil {
		t.Fatalf("RemoveAll a: %v", err)
	}
	for _, name := range []string{"d", "a"} {
		if _, err := os.Lstat(filepath.Join(tr.root, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still exists after removal", name)
		}
	}
	if _, err := os.Stat(tr.root); err != nil {
		t.Errorf("the root itself is gone: %v", err)
	}
}
