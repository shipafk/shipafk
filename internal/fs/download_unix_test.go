//go:build !windows

package fs_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// escapeSymlinkRows are the AC4 symlink rows: a relative symlink leading outside the root,
// an absolute symlink leading outside, and an absolute symlink leading inside (the S20
// resolver refuses every absolute symlink). Each is used as the folder, through the folder
// and, for the fileOnly rows, as the final name of a link to the outside file.
func escapeSymlinkRows(t *testing.T, x *denv) []escapeRow {
	t.Helper()
	links := map[string]string{
		"esc":   "../outside",
		"escf":  "../outside/secret.txt",
		"absd":  x.outside,
		"absf":  filepath.Join(x.outside, "secret.txt"),
		"absin": filepath.Join(x.main, "a"),
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(x.main, name)); err != nil {
			t.Fatal(err)
		}
	}
	return []escapeRow{
		{name: "escaping-symlink", dir: "esc", file: "esc/secret.txt", fresh: "esc/new.txt"},
		{name: "escaping-symlink-file", file: "escf", fileOnly: true},
		{name: "absolute-symlink", dir: "absd", file: "absd/secret.txt", fresh: "absd/new.txt"},
		{name: "absolute-symlink-file", file: "absf", fileOnly: true},
		{name: "absolute-symlink-inside", dir: "absin", file: "absin/in.txt", fresh: "absin/new.txt"},
	}
}

// FS-SECRETS: symlink aliases of .env and .git/config are denied to a Viewer for
// downloads and blobs too.
func TestF11_B_viewerCannotDownloadSecretsThroughSymlinkAlias(t *testing.T) {
	x := newDenv(t)
	x.secretFixture(x.main)
	write(t, filepath.Join(x.main, ".env.big"), string(bytes.Repeat([]byte("v"), 70000)))
	for name, target := range map[string]string{"alias": ".env", "cfg": ".git/config", "g": ".git", "bigalias": ".env.big"} {
		if err := os.Symlink(target, filepath.Join(x.main, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"alias", "cfg", "g/config", "bigalias"} {
		x.dfail("vera", dp(p, 0), "permission_denied")
	}
	n := len(x.grants.list())
	x.fail("vera", "fs.read", pp("bigalias"), "permission_denied")
	if len(x.grants.list()) != n {
		t.Errorf("a Viewer's refused read through an alias announced a blob")
	}
}

// The production cap is 2 GiB inclusive (the fs.upload.begin maximum 2147483648, SPEC 6.2),
// checked on sparse files so no 2 GiB is written: begin only, nothing is streamed.
func TestF11_B_twoGiBCapDefault(t *testing.T) {
	x := newDenv(t)
	for name, size := range map[string]int64{"at.sparse": 1 << 31, "over.sparse": 1<<31 + 1} {
		p := filepath.Join(x.main, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if b := x.dbegin("alice", dp("at.sparse", 0)); b.Size != 1<<31 {
		t.Errorf("a 2 GiB file announced size %d", b.Size)
	}
	x.dfail("alice", dp("over.sparse", 0), "invalid_argument")
}

// openFDs counts the process's open file descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

// settle waits until the goroutine count is back to at most base.
func settle(t *testing.T, what string, base int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			t.Errorf("%s: %d goroutines, baseline %d", what, runtime.NumGoroutine(), base)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The file handle of a download or blob is released on every exit: a clean end, a channel
// write error (the connection died while Write blocked on credit), a file that changed
// during the transfer, a refusal at open; no goroutine is left behind.
func TestF11_B_downloadReleasesFileHandleOnEveryExit(t *testing.T) {
	x := newDenv(t)
	p := filepath.Join(x.main, "h.bin")
	randFile(t, p, 2<<20, 20)
	gor, fds := runtime.NumGoroutine(), openFDs(t)

	check := func(what string) {
		t.Helper()
		settle(t, what, gor)
		if n := openFDs(t); n != fds {
			t.Errorf("%s: %d open descriptors, baseline %d", what, n, fds)
		}
	}

	b := x.dbegin("alice", dp("h.bin", 0))
	if err := x.dl.Send(ctx10(t), b.Download, &sink{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	check("clean end")

	// The connection dies while a write waits for credit: Write blocks, then fails.
	b = x.dbegin("alice", dp("h.bin", 0))
	release := make(chan struct{})
	dead := errors.New("channel reset")
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		done <- x.dl.Send(ctx10(t), b.Download, &sink{after: func(int) error { <-release; return dead }})
	}()
	time.Sleep(50 * time.Millisecond)
	once.Do(func() { close(release) })
	select {
	case err := <-done:
		if err == nil {
			t.Errorf("a failed channel write ended the download cleanly")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Send did not return after the channel write failed")
	}
	check("channel write error")

	b = x.dbegin("alice", dp("h.bin", 0))
	var changed sync.Once
	_ = x.dl.Send(ctx10(t), b.Download, &sink{after: func(int) error {
		changed.Do(func() {
			later := time.UnixMilli(t0ms + 3000)
			_ = os.Chtimes(p, later, later)
		})
		return nil
	}})
	check("file changed during the transfer")

	b = x.dbegin("alice", dp("h.bin", 0))
	later := time.UnixMilli(t0ms + 6000)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	_ = x.dl.Send(ctx10(t), b.Download, &sink{})
	check("refused at open")

	r := x.read("alice", projA, "main", "h.bin")
	if r.Blob == nil {
		t.Fatalf("no blob for a 2 MiB binary file")
	}
	if err := x.dl.SendBlob(ctx10(t), *r.Blob, &sink{}); err != nil {
		t.Fatalf("SendBlob: %v", err)
	}
	check("blob clean end")
}
