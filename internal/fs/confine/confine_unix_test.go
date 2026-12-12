//go:build !windows

package confine_test

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
}

// within runs fn and fails the test when it has not returned after 3 s, which
// means the resolver opened a FIFO that has no writer. The FIFO is then opened
// for writing so the stuck open returns and the goroutine ends. fn only stores
// results; the caller asserts on them after within returns.
func within(t *testing.T, what, fifo string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
		return
	case <-time.After(3 * time.Second):
	}
	if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = w.Close()
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	t.Fatalf("%s: blocked on a FIFO, so it was opened before the check", what)
}

// TestF11_A4_resolverDeniesDotDotSegmentAbsoluteNulBackslashDriveUNCADS_baitFiles:
// on Unix the backslash, drive and ADS forms are legal file names; with files of
// exactly those names present the paths are still denied, so the refusal is by
// syntax and not by a failed lookup.
func TestF11_A4_resolverDeniesDotDotSegmentAbsoluteNulBackslashDriveUNCADS_baitFiles(t *testing.T) {
	tr := newTree(t)
	names := []string{`a\inner.txt`, `\b.txt`, "C:", "C:b.txt", "b.txt:stream", "b.txt::$DATA", `\\server`}
	for _, n := range names {
		write(t, filepath.Join(tr.root, n), "bait")
	}
	mkdir(t, filepath.Join(tr.root, "Z:a"))
	r := openRoot(t, tr.root)
	for _, n := range names {
		f, err := r.Open(n)
		assertDeniedNoLeak(t, tr, "Open bait "+n, f, err)
	}
	f, err := r.OpenDir("Z:a")
	assertDeniedNoLeak(t, tr, "OpenDir bait Z:a", f, err)
}

// TestF11_A4_deniesEscapingAndAbsoluteSymlinks: a symlink leading outside the
// root (file, directory, chained, nested, dangling) and any absolute symlink,
// even one pointing inside the root, give ErrDenied; nothing outside is opened.
// A relative symlink that stays inside resolves.
func TestF11_A4_deniesEscapingAndAbsoluteSymlinks(t *testing.T) {
	tr := newTree(t)
	out := "../" + tr.outsideName
	mkfifo(t, filepath.Join(tr.outside, "pipe"))
	mkdir(t, filepath.Join(tr.root, "sub"))
	symlink(t, out+"/secret.txt", filepath.Join(tr.root, "esc"))
	symlink(t, out, filepath.Join(tr.root, "escdir"))
	symlink(t, "../"+out+"/secret.txt", filepath.Join(tr.root, "sub", "up"))
	symlink(t, "c2", filepath.Join(tr.root, "c1"))
	symlink(t, out+"/secret.txt", filepath.Join(tr.root, "c2"))
	symlink(t, out+"/missing.txt", filepath.Join(tr.root, "dangling"))
	symlink(t, out+"/pipe", filepath.Join(tr.root, "pipelink"))
	symlink(t, filepath.Join(tr.outside, "secret.txt"), filepath.Join(tr.root, "absout"))
	symlink(t, filepath.Join(tr.root, "b.txt"), filepath.Join(tr.root, "absin"))
	symlink(t, filepath.Join(tr.root, "a"), filepath.Join(tr.root, "absdir"))
	symlink(t, "b.txt", filepath.Join(tr.root, "rel"))
	symlink(t, "../a", filepath.Join(tr.root, "sub", "reldir"))
	r := openRoot(t, tr.root)

	for _, name := range []string{
		"esc", "escdir/secret.txt", "sub/up", "c1", "c2", "dangling",
		"absout", "absin", "absdir/inner.txt",
	} {
		f, err := r.Open(name)
		assertDeniedNoLeak(t, tr, "Open "+name, f, err)
	}
	for _, name := range []string{"escdir", "absdir"} {
		f, err := r.OpenDir(name)
		assertDeniedNoLeak(t, tr, "OpenDir "+name, f, err)
	}

	// an escaping link to a FIFO without a writer: denied at once, never opened
	fifo := filepath.Join(tr.outside, "pipe")
	var f *os.File
	var err error
	within(t, "Open pipelink", fifo, func() { f, err = r.Open("pipelink") })
	assertDeniedNoLeak(t, tr, "Open pipelink", f, err)

	// controls: relative links that stay inside the root resolve
	if got := readVia(t, r, "rel"); got != "bee" {
		t.Errorf("Open rel = %q, want %q", got, "bee")
	}
	if got := readVia(t, r, "sub/reldir/inner.txt"); got != "inner" {
		t.Errorf("Open sub/reldir/inner.txt = %q, want %q", got, "inner")
	}
}

// TestF11_A4_deniesNonRegularFiles: a FIFO or a socket inside the root is
// refused with ErrDenied by Open and OpenDir, and a FIFO is never opened (the
// call does not hang). Device nodes need root to create; the Windows file
// covers device names.
func TestF11_A4_deniesNonRegularFiles(t *testing.T) {
	tr := newTree(t)
	fifo := filepath.Join(tr.root, "pipe")
	mkfifo(t, fifo)
	mkdir(t, filepath.Join(tr.root, "d"))
	symlink(t, "../pipe", filepath.Join(tr.root, "d", "pipelink"))

	// a relative socket name keeps the address under the sun_path limit
	t.Chdir(tr.root)
	ln, err := net.Listen("unix", "sock")
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	r := openRoot(t, tr.root)
	var f *os.File
	for _, name := range []string{"pipe", "d/pipelink"} {
		within(t, "Open "+name, fifo, func() { f, err = r.Open(name) })
		assertDeniedNoLeak(t, tr, "Open "+name, f, err)
		within(t, "OpenDir "+name, fifo, func() { f, err = r.OpenDir(name) })
		assertDeniedNoLeak(t, tr, "OpenDir "+name, f, err)
	}
	f, err = r.Open("sock")
	assertDeniedNoLeak(t, tr, "Open sock", f, err)
	f, err = r.OpenDir("sock")
	assertDeniedNoLeak(t, tr, "OpenDir sock", f, err)
}

// TestF11_A4_openOnlyThroughRootHandle: files are opened through the handle
// taken by OpenRoot, never by joining the root path again. After the root
// directory is moved away and its old path is replaced by a symlink to the
// outside directory, the root still reads the original tree and nothing from
// outside.
func TestF11_A4_openOnlyThroughRootHandle(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)
	if err := os.Rename(tr.root, tr.root+"-moved"); err != nil {
		t.Fatalf("rename root: %v", err)
	}
	symlink(t, tr.outside, tr.root)

	if got := readVia(t, r, "b.txt"); got != "bee" {
		t.Errorf("Open b.txt after the move = %q, want %q", got, "bee")
	}
	f, err := r.Open("secret.txt")
	if err == nil {
		_ = f.Close()
		t.Errorf("Open secret.txt: opened the outside file through the old root path")
	}
	d, err := r.OpenDir("")
	if err != nil {
		t.Fatalf("OpenDir root after the move: %v", err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		t.Fatalf("list root after the move: %v", err)
	}
	for _, n := range names {
		if n == "secret.txt" {
			t.Errorf("OpenDir root after the move lists the outside directory")
		}
	}
}

// TestF11_A4_errorNeverLeaksOutsidePath: for every escape form the error is
// ErrDenied and its text carries neither the outside directory (name, path or
// canonical path), nor a symlink target, nor any outside content.
func TestF11_A4_errorNeverLeaksOutsidePath(t *testing.T) {
	tr := newTree(t)
	out := "../" + tr.outsideName
	symlink(t, out+"/secret.txt", filepath.Join(tr.root, "esc"))
	symlink(t, out, filepath.Join(tr.root, "escdir"))
	symlink(t, out+"/missing.txt", filepath.Join(tr.root, "dangling"))
	symlink(t, filepath.Join(tr.outside, "secret.txt"), filepath.Join(tr.root, "absout"))
	symlink(t, tr.outside, filepath.Join(tr.root, "absoutdir"))
	r := openRoot(t, tr.root)

	for _, name := range []string{"esc", "escdir/secret.txt", "escdir/missing.txt", "dangling", "absout", "absoutdir/secret.txt"} {
		f, err := r.Open(name)
		assertDeniedNoLeak(t, tr, "Open "+name, f, err)
	}
	for _, name := range []string{"escdir", "absoutdir"} {
		f, err := r.OpenDir(name)
		assertDeniedNoLeak(t, tr, "OpenDir "+name, f, err)
	}
}
