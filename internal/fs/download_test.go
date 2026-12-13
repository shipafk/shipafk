package fs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ofs "github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Design pinned by these tests (S63b): fs.download.begin answers {download, size, etag}
// (etag m<mtime_ms>-<size>) and makes ONE ("download", id) grant; fs.read's blob descriptor
// makes ONE ("blob", id) grant; Downloader.Send and SendBlob stream one channel into an
// io.Writer (the ServerChannel in production) in writes of at most 256 KiB, from the begin
// offset, and return an error (the handler then resets) when the file changed after begin
// or during the transfer, never streaming past the announced end.

const maxDownloadWrite = 256 * kib

var (
	downloadID = regexp.MustCompile(`^d_[0-9A-HJKMNP-TV-Z]{26}$`)
	blobID     = regexp.MustCompile(`^b_[0-9A-HJKMNP-TV-Z]{26}$`)
)

type denv struct {
	*uenv
	dl *ofs.Downloader
}

// newDenv registers all ten fs.* methods on the real router: the read service, the writer,
// the uploader and the downloader.
func newDenv(t *testing.T) *denv {
	t.Helper()
	x := newUenv(t)
	dl, err := ofs.NewDownloader(x.wr, ofs.DownloadConfig{Clock: x.clk, Grant: x.grants.grant})
	if err != nil || dl == nil {
		t.Fatalf("fs.NewDownloader: %v", err)
	}
	dl.Register(x.router)
	return &denv{uenv: x, dl: dl}
}

// dp is fs.download.begin params in projA's main checkout.
func dp(path string, offset int64) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path, "offset": offset}
}

type dbegun struct {
	Download string  `json:"download"`
	Size     int64   `json:"size"`
	Etag     *string `json:"etag"`
}

// dbegin calls fs.download.begin, which must succeed, answer only the schema's members and
// announce exactly one download channel for the returned id.
func (x *denv) dbegin(who string, params map[string]any) dbegun {
	x.t.Helper()
	before := len(x.grants.list())
	raw := x.ok(who, "fs.download.begin", params)
	var keys map[string]json.RawMessage
	decode(x.t, raw, &keys)
	for k := range keys {
		if k != "download" && k != "size" && k != "etag" {
			x.t.Errorf("fs.download.begin result has member %q outside the schema", k)
		}
	}
	var b dbegun
	decode(x.t, raw, &b)
	if !downloadID.MatchString(b.Download) {
		x.t.Fatalf("fs.download.begin download %q is not a download id", b.Download)
	}
	if b.Etag == nil {
		x.t.Fatalf("fs.download.begin carries no etag (FS-RESUME)")
	}
	g := x.grants.list()
	if len(g) != before+1 || g[len(g)-1] != [2]string{"download", b.Download} {
		x.t.Fatalf("fs.download.begin grants %v, want exactly one (download, %s)", g[before:], b.Download)
	}
	return b
}

// dfail calls fs.download.begin, which must fail with code and announce nothing.
func (x *denv) dfail(who string, params map[string]any, code string) answer {
	x.t.Helper()
	before := len(x.grants.list())
	a := x.fail(who, "fs.download.begin", params, code)
	if g := x.grants.list(); len(g) != before {
		x.t.Fatalf("a refused fs.download.begin announced %v", g[before:])
	}
	return a
}

// sink is the channel side of Send: it records every write, the largest one, and runs
// after (if set) once per write with the bytes received so far.
type sink struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	writes   int
	maxWrite int
	after    func(total int) error
}

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	s.writes++
	s.maxWrite = max(s.maxWrite, len(p))
	total, after := s.buf.Len(), s.after
	s.mu.Unlock()
	if after != nil {
		if err := after(total); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (s *sink) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.buf.Bytes())
}

func (s *sink) checkChunks(t *testing.T) {
	t.Helper()
	if s.maxWrite > maxDownloadWrite {
		t.Errorf("one channel write carried %d bytes, more than %d", s.maxWrite, maxDownloadWrite)
	}
}

func ctx10(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// randFile writes n seeded random bytes to p with the fixture mtime and returns them.
func randFile(t *testing.T, p string, n int, seed uint64) []byte {
	t.Helper()
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.UnixMilli(t0ms)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	return b
}

// F-11 Behavior: downloads resume from an offset; the result carries the etag the app
// compares when it resumes (FS-RESUME, D-52).
func TestF11_B_downloadResumeFromOffsetAndEtag(t *testing.T) {
	x := newDenv(t)
	p := filepath.Join(x.main, "dump.bin")
	src := randFile(t, p, 1<<20+123, 1)
	want := diskEtag(t, p)

	b := x.dbegin("alice", dp("dump.bin", 0))
	if b.Size != int64(len(src)) || *b.Etag != want {
		t.Fatalf("begin answered size %d etag %q, want %d %q", b.Size, *b.Etag, len(src), want)
	}
	var s sink
	if err := x.dl.Send(ctx10(t), b.Download, &s); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !bytes.Equal(s.bytes(), src) {
		t.Fatalf("the download streamed %d bytes that differ from the %d-byte file", len(s.bytes()), len(src))
	}
	s.checkChunks(t)

	// Resume: the same etag, only the bytes from the offset.
	const off = 400000
	r := x.dbegin("alice", dp("dump.bin", off))
	if r.Size != int64(len(src)) || *r.Etag != want {
		t.Fatalf("resume answered size %d etag %q, want %d %q", r.Size, *r.Etag, len(src), want)
	}
	var s2 sink
	if err := x.dl.Send(ctx10(t), r.Download, &s2); err != nil {
		t.Fatalf("Send from offset: %v", err)
	}
	if !bytes.Equal(s2.bytes(), src[off:]) {
		t.Fatalf("the resumed download streamed %d bytes, want the %d bytes from the offset", len(s2.bytes()), len(src)-off)
	}

	// An offset equal to the size streams nothing and ends cleanly.
	e := x.dbegin("alice", dp("dump.bin", int64(len(src))))
	var s3 sink
	if err := x.dl.Send(ctx10(t), e.Download, &s3); err != nil || len(s3.bytes()) != 0 {
		t.Fatalf("Send at the end: %v, %d bytes", err, len(s3.bytes()))
	}

	// An offset beyond the size or below zero is invalid_argument with no grant.
	x.dfail("alice", dp("dump.bin", int64(len(src))+1), "invalid_argument")
	x.dfail("alice", dp("dump.bin", -1), "invalid_argument")

	// A session worktree is a root too.
	ss := randFile(t, filepath.Join(x.sess, "w.bin"), 70000, 2)
	sb := x.dbegin("alice", map[string]any{"project_id": projA, "root": sessA, "path": "w.bin", "offset": 0})
	var s4 sink
	if err := x.dl.Send(ctx10(t), sb.Download, &s4); err != nil || !bytes.Equal(s4.bytes(), ss) {
		t.Fatalf("session download: %v, %d bytes", err, len(s4.bytes()))
	}

	// A folder is not downloadable; an id that was never begun streams nothing.
	mkdir(t, filepath.Join(x.main, "folder"))
	if a := x.call("alice", "fs.download.begin", dp("folder", 0)); a.Error == nil {
		t.Errorf("a folder was announced as a download")
	}
	var s5 sink
	if err := x.dl.Send(ctx10(t), "d_"+strings.Repeat("Z", 26), &s5); err == nil || len(s5.bytes()) != 0 {
		t.Errorf("an unknown download id: %v, %d bytes", err, len(s5.bytes()))
	}
}

// F-11 Behavior and FS-RESUME: a resume is refused when the file changed. A changed file
// has a new etag at begin; a file that changed after begin is refused at channel open; a
// file that changes during the transfer ends the channel with an error (a reset), never a
// clean end.
func TestF11_B_downloadRefusedIfFileChanged(t *testing.T) {
	x := newDenv(t)
	p := filepath.Join(x.main, "f.bin")
	randFile(t, p, 4<<20, 3)

	first := x.dbegin("alice", dp("f.bin", 0))
	if err := os.WriteFile(p, []byte("shorter now"), 0o644); err != nil {
		t.Fatal(err)
	}
	if again := x.dbegin("alice", dp("f.bin", 0)); *again.Etag == *first.Etag {
		t.Fatalf("a changed file kept the etag %q", *first.Etag)
	}
	var s0 sink
	if err := x.dl.Send(ctx10(t), first.Download, &s0); err == nil || len(s0.bytes()) != 0 {
		t.Fatalf("a download of a file changed after begin: %v, %d bytes, want a refusal before any byte", err, len(s0.bytes()))
	}

	// Same size, new mtime after begin: refused at open.
	randFile(t, p, 4<<20, 4)
	b := x.dbegin("alice", dp("f.bin", 0))
	later := time.UnixMilli(t0ms + 5000)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	var s1 sink
	if err := x.dl.Send(ctx10(t), b.Download, &s1); err == nil || len(s1.bytes()) != 0 {
		t.Fatalf("mtime changed after begin: %v, %d bytes, want a refusal before any byte", err, len(s1.bytes()))
	}

	// Same size and mtime but another file renamed over the name after begin: the identity
	// is checked again at open.
	randFile(t, p, 4<<20, 5)
	b = x.dbegin("alice", dp("f.bin", 0))
	other := filepath.Join(x.main, "other.bin")
	randFile(t, other, 4<<20, 6)
	if err := os.Rename(other, p); err != nil {
		t.Fatal(err)
	}
	var s2 sink
	if err := x.dl.Send(ctx10(t), b.Download, &s2); err == nil || len(s2.bytes()) != 0 {
		t.Fatalf("another file renamed over the name: %v, %d bytes, want a refusal before any byte", err, len(s2.bytes()))
	}

	// Changes during the transfer: an append, then a same-size rewrite with a new mtime.
	for name, change := range map[string]func() error{
		"append": func() error {
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			_, err = f.Write(make([]byte, 1<<20))
			return errors.Join(err, f.Close())
		},
		"rewrite": func() error {
			b := make([]byte, 4<<20)
			if err := os.WriteFile(p, b, 0o644); err != nil {
				return err
			}
			mt := time.UnixMilli(t0ms + 9000)
			return os.Chtimes(p, mt, mt)
		},
	} {
		src := randFile(t, p, 4<<20, 7)
		b := x.dbegin("alice", dp("f.bin", 0))
		var once sync.Once
		s := &sink{after: func(int) error {
			var err error
			once.Do(func() { err = change() })
			return err
		}}
		err := x.dl.Send(ctx10(t), b.Download, s)
		if err == nil {
			t.Errorf("%s during the transfer: the download ended cleanly after %d bytes, want an error (reset)", name, len(s.bytes()))
		}
		if n := len(s.bytes()); n > len(src) {
			t.Errorf("%s during the transfer: %d bytes streamed, past the announced %d", name, n, len(src))
		}
	}
}

// F-11 Behavior (larger files viewed in pages or downloaded): the blob descriptor of a large
// fs.read opens as a blob channel announced on the reader's connection.
func TestF11_B_blobChannelForLargeRead(t *testing.T) {
	x := newDenv(t)
	src := randFile(t, filepath.Join(x.main, "big.bin"), 3<<20, 8)
	before := len(x.grants.list())
	r := x.read("alice", projA, "main", "big.bin")
	if r.Blob == nil || !blobID.MatchString(*r.Blob) || r.Size == nil || *r.Size != int64(len(src)) {
		t.Fatalf("fs.read of 3 MiB answered %+v, want a blob descriptor", r)
	}
	if g := x.grants.list(); len(g) != before+1 || g[len(g)-1] != [2]string{"blob", *r.Blob} {
		t.Fatalf("fs.read grants %v, want exactly one (blob, %s)", g[before:], *r.Blob)
	}
	var s sink
	if err := x.dl.SendBlob(ctx10(t), *r.Blob, &s); err != nil {
		t.Fatalf("SendBlob: %v", err)
	}
	if !bytes.Equal(s.bytes(), src) {
		t.Fatalf("the blob streamed %d bytes that differ from the %d-byte file", len(s.bytes()), len(src))
	}
	s.checkChunks(t)

	// A small binary file is a blob too; inline text announces nothing.
	bin := randFile(t, filepath.Join(x.main, "small.bin"), 100, 9)
	rb := x.read("alice", projA, "main", "small.bin")
	if rb.Blob == nil {
		t.Fatalf("a binary file came inline")
	}
	var sb sink
	if err := x.dl.SendBlob(ctx10(t), *rb.Blob, &sb); err != nil || !bytes.Equal(sb.bytes(), bin) {
		t.Fatalf("small blob: %v, %d bytes", err, len(sb.bytes()))
	}
	write(t, filepath.Join(x.main, "t.txt"), "text\n")
	n := len(x.grants.list())
	if rt := x.read("alice", projA, "main", "t.txt"); rt.Blob != nil || len(x.grants.list()) != n {
		t.Fatalf("an inline read announced a channel")
	}

	// A blob of a file changed after the read, an expired blob and an unknown id stream nothing.
	r2 := x.read("alice", projA, "main", "big.bin")
	later := time.UnixMilli(t0ms + 7000)
	if err := os.Chtimes(filepath.Join(x.main, "big.bin"), later, later); err != nil {
		t.Fatal(err)
	}
	var s2 sink
	if err := x.dl.SendBlob(ctx10(t), *r2.Blob, &s2); err == nil || len(s2.bytes()) != 0 {
		t.Errorf("a blob of a changed file: %v, %d bytes", err, len(s2.bytes()))
	}
	r3 := x.read("alice", projA, "main", "big.bin")
	x.clk.Advance(time.Hour) // far beyond any short blob lifetime
	var s3 sink
	if err := x.dl.SendBlob(ctx10(t), *r3.Blob, &s3); err == nil || len(s3.bytes()) != 0 {
		t.Errorf("an expired blob: %v, %d bytes", err, len(s3.bytes()))
	}
	var s4 sink
	if err := x.dl.SendBlob(ctx10(t), "b_"+strings.Repeat("Z", 26), &s4); err == nil || len(s4.bytes()) != 0 {
		t.Errorf("an unknown blob id: %v, %d bytes", err, len(s4.bytes()))
	}
}

// Downloads and blobs are capped at 2 GiB (the fs.upload.begin maximum, SPEC 6.2) on the
// announced size and on the streamed bytes; the seam lowers the cap.
func TestF11_B_twoGiBCap(t *testing.T) {
	x := newDenv(t)
	ofs.SetDownloadCap(x.dl, 1000)
	randFile(t, filepath.Join(x.main, "over.bin"), 1001, 10)
	at := randFile(t, filepath.Join(x.main, "at.bin"), 1000, 11)
	// Over the cap: invalid_argument, as the S63a upload cap answers.
	x.dfail("alice", dp("over.bin", 0), "invalid_argument")
	b := x.dbegin("alice", dp("at.bin", 0))
	var s sink
	if err := x.dl.Send(ctx10(t), b.Download, &s); err != nil || !bytes.Equal(s.bytes(), at) {
		t.Fatalf("a download at the cap: %v, %d bytes", err, len(s.bytes()))
	}
	// A blob over the cap streams nothing beyond the cap and fails.
	r := x.read("alice", projA, "main", "over.bin")
	if r.Blob != nil {
		var sb sink
		if err := x.dl.SendBlob(ctx10(t), *r.Blob, &sb); err == nil || len(sb.bytes()) > 1000 {
			t.Errorf("a blob over the cap: %v, %d bytes", err, len(sb.bytes()))
		}
	}
	// Streamed bytes: a file growing past the cap during the transfer is cut off with an error.
	ofs.SetDownloadCap(x.dl, 600*kib)
	p := filepath.Join(x.main, "grow.bin")
	src := randFile(t, p, 512*kib, 12)
	g := x.dbegin("alice", dp("grow.bin", 0))
	var once sync.Once
	s2 := &sink{after: func(int) error {
		var err error
		once.Do(func() {
			f, e := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
			if e != nil {
				err = e
				return
			}
			_, e = f.Write(make([]byte, 1<<20))
			err = errors.Join(e, f.Close())
		})
		return err
	}}
	if err := x.dl.Send(ctx10(t), g.Download, s2); err == nil {
		t.Errorf("a file growing past the cap ended cleanly")
	}
	if n := len(s2.bytes()); n > len(src) {
		t.Errorf("%d bytes streamed, past the announced %d", n, len(src))
	}
}

// FS-SECRETS (D-52): a Viewer is denied .env, .env.* and .git/config on every read path,
// downloads and blobs included, also by case variant; a Member is not.
func TestF11_B_viewerCannotDownloadOrBlobReadSecrets(t *testing.T) {
	x := newDenv(t)
	x.secretFixture(x.main)
	write(t, filepath.Join(x.main, ".env.production"), strings.Repeat("x", 70000))
	for _, p := range append(slices.Clone(secretPaths), ".ENV", "sub/.Env", ".env.production", ".GIT/config") {
		a := x.dfail("vera", dp(p, 0), "permission_denied")
		if bytes.Contains(a.raw, []byte("s3cr3t-")) {
			t.Errorf("the refusal of %q carries the secret", p)
		}
	}
	// A large secret is not handed out as a blob either.
	n := len(x.grants.list())
	x.fail("vera", "fs.read", pp(".env.production"), "permission_denied")
	if len(x.grants.list()) != n {
		t.Errorf("a Viewer's refused read announced a blob")
	}
	// Members are unrestricted until F-22.
	b := x.dbegin("alice", dp(".env", 0))
	var s sink
	if err := x.dl.Send(ctx10(t), b.Download, &s); err != nil || !bytes.Contains(s.bytes(), []byte("needle KEY=")) {
		t.Errorf("a Member's download of .env: %v", err)
	}
	// A Viewer still downloads ordinary files.
	vb := x.dbegin("vera", dp("ok.txt", 0))
	var vs sink
	if err := x.dl.Send(ctx10(t), vb.Download, &vs); err != nil || string(vs.bytes()) != "needle here\n" {
		t.Errorf("a Viewer's download of ok.txt: %v", err)
	}
}

// D-59: the data directory is never readable through a download or a blob, whatever the
// root resolves to.
func TestF11_B_dataDirNeverReadableByDownloadOrBlob(t *testing.T) {
	x := newDenv(t)
	randFile(t, filepath.Join(x.data, "k.bin"), 70000, 13)
	randFile(t, filepath.Join(x.data, "trash", "t.bin"), 70000, 14)
	for name, c := range map[string]struct{ root, path string }{
		"root is the data dir":       {x.data, "k.bin"},
		"root contains the data dir": {x.base, "data/k.bin"},
		"root inside the data dir":   {filepath.Join(x.data, "trash"), "t.bin"},
	} {
		x.roots[[2]string{projA, "main"}] = c.root
		n := len(x.grants.list())
		x.dfail("owner", dp(c.path, 0), "permission_denied")
		x.fail("owner", "fs.read", pp(c.path), "permission_denied")
		if len(x.grants.list()) != n {
			t.Errorf("%s: a channel was announced", name)
		}
	}
}

// ---- F-11 AC4: the all-methods path table ----

// escapeRow is one escape form: dir names a folder, file an existing file and fresh a free
// name, each outside the root (or, for the "inside" rows, a form AC4 denies anyway).
// fileOnly rows end in a symlink to a file and apply only to the methods that read or
// write THROUGH the final name (read, download, write, write.begin, upload.begin); acting
// on the link itself (delete, rename, mkdir, list) is not an escape.
type escapeRow struct {
	name             string
	dir, file, fresh string
	fileOnly         bool
}

// fsMethods is every fs.* method of the generated permission table.
var fsMethods = []string{
	"fs.delete", "fs.download.begin", "fs.list", "fs.mkdir", "fs.read", "fs.rename",
	"fs.search", "fs.upload.begin", "fs.write", "fs.write.begin",
}

type cell struct {
	method string
	params map[string]any
}

// cells builds the calls of one row. No cell is rejected by the schema validator: every
// path member is {"type":"string"} without a pattern, so each one reaches its handler and
// must answer permission_denied there. fs.search has no path member; its cells search for
// the escape form and the outside content and must find nothing (S59 precedent).
func (x *denv) cells(r escapeRow, outsideEtag string) []cell {
	base := func(m map[string]any) map[string]any {
		m["project_id"], m["root"] = projA, "main"
		return m
	}
	c := []cell{
		{"fs.read", base(map[string]any{"path": r.file})},
		{"fs.download.begin", base(map[string]any{"path": r.file, "offset": 0})},
		{"fs.write", base(map[string]any{"path": r.file, "content": "overwritten", "if_match": outsideEtag})},
		{"fs.write.begin", base(map[string]any{"path": r.file, "size": 11, "if_match": outsideEtag})},
		{"fs.upload.begin", base(map[string]any{"path": r.file, "size": 11, "offset": 0})},
	}
	if r.fileOnly {
		return c
	}
	return append(c,
		cell{"fs.list", base(map[string]any{"path": r.dir})},
		cell{"fs.delete", base(map[string]any{"path": r.file})},
		cell{"fs.rename", base(map[string]any{"path": r.file, "to": "moved.txt"})},
		cell{"fs.rename", base(map[string]any{"path": "in.txt", "to": r.fresh})},
		cell{"fs.mkdir", base(map[string]any{"path": r.fresh})},
		cell{"fs.write.begin", base(map[string]any{"path": r.fresh, "size": 11, "if_match": nil})},
		cell{"fs.upload.begin", base(map[string]any{"path": r.fresh, "size": 11, "offset": 0})},
		cell{"fs.write", base(map[string]any{"path": r.fresh, "content": "created", "if_match": nil})},
		cell{"fs.search", base(map[string]any{"query": r.file, "mode": "name", "limit": 200})},
		cell{"fs.search", base(map[string]any{"query": outsideMarker, "mode": "content", "limit": 200})},
	)
}

type node struct {
	mode  fs.FileMode
	size  int64
	mtime int64
	sum   [32]byte
	link  string
}

// treeSnap records every entry under dir without following symlinks.
func treeSnap(t *testing.T, dir string) map[string]node {
	t.Helper()
	out := map[string]node{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		n := node{mode: fi.Mode(), size: fi.Size(), mtime: fi.ModTime().UnixNano()}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			n.link, err = os.Readlink(p)
		case fi.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(p)
			n.sum = sha256.Sum256(b)
		}
		if fi.IsDir() {
			n.size, n.mtime = 0, 0 // a folder's size and mtime say nothing about its entries
		}
		out[p] = n
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// escapeFixture writes the root (in.txt, a/in.txt) and the outside secret.
func (x *denv) escapeFixture() string {
	x.t.Helper()
	emptyPath(x.t)
	write(x.t, filepath.Join(x.outside, "secret.txt"), outsideMarker+"\n")
	write(x.t, filepath.Join(x.main, "in.txt"), "inside\n")
	write(x.t, filepath.Join(x.main, "a", "in.txt"), "inside a\n")
	return diskEtag(x.t, filepath.Join(x.outside, "secret.txt"))
}

// runEscapes runs every cell of rows as a Member with access and checks: permission_denied
// (fs.search: an answer without matches), no outside byte or outside path in the answer,
// no grant, and the whole tree under base (roots, outside, data dir with uploads and
// trash) unchanged.
func (x *denv) runEscapes(rows []escapeRow, outsideEtag string) {
	t := x.t
	t.Helper()
	seen := map[string]bool{}
	for _, r := range rows {
		for _, c := range x.cells(r, outsideEtag) {
			seen[c.method] = true
			before, grants := treeSnap(t, x.base), len(x.grants.list())
			a := x.call("alice", c.method, c.params)
			if c.method == "fs.search" {
				var res searchResult
				if a.Error != nil {
					t.Errorf("%s %s: error %q", r.name, c.method, a.Error.Data.Code)
				} else if decode(t, a.Result, &res); len(res.Matches) != 0 {
					t.Errorf("%s %s %v: found %v", r.name, c.method, c.params["query"], paths(res.Matches))
				}
			} else if a.Error == nil || a.Error.Data.Code != "permission_denied" {
				code := "success"
				if a.Error != nil {
					code = a.Error.Data.Code
				}
				t.Errorf("%s %s %v: %s, want permission_denied", r.name, c.method, c.params, code)
			}
			if bytes.Contains(a.raw, []byte(outsideMarker)) || bytes.Contains(a.raw, []byte(x.outside)) {
				t.Errorf("%s %s: the answer carries outside content or the outside path", r.name, c.method)
			}
			if g := x.grants.list(); len(g) != grants {
				t.Errorf("%s %s: announced %v", r.name, c.method, g[grants:])
			}
			if after := treeSnap(t, x.base); !mapsEqual(before, after) {
				t.Errorf("%s %s: the tree changed", r.name, c.method)
			}
		}
	}
	for _, m := range fsMethods {
		if !seen[m] {
			t.Errorf("no cell for %s", m)
		}
	}
}

func mapsEqual(a, b map[string]node) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// F-11 AC4: given path contains ".." or a symlink leading outside the root, then
// permission_denied and nothing is read, for EVERY fs.* method. The symlink rows come from
// the GOOS-specific escapeSymlinkRows.
func TestF11_A4_everyFsMethodDeniesEscape(t *testing.T) {
	var got []string
	for _, n := range rpc.Names() {
		if strings.HasPrefix(n, "fs.") {
			got = append(got, n)
		}
	}
	if !slices.Equal(got, fsMethods) {
		t.Fatalf("the permission table lists the fs methods %v, the table covers %v", got, fsMethods)
	}
	x := newDenv(t)
	etag := x.escapeFixture()
	rows := []escapeRow{
		{name: "dotdot", dir: "../outside", file: "../outside/secret.txt", fresh: "../outside/new.txt"},
		{name: "dotdot-deep", dir: "a/../../outside", file: "a/./../../outside/secret.txt", fresh: "a/../../outside/new.txt"},
		{name: "dotdot-bare", dir: "..", file: "../outside/secret.txt", fresh: "../new.txt"},
		// AC4 denies any ".." segment, even one that stays inside (S20, S59).
		{name: "dotdot-inside", dir: "a/..", file: "a/../in.txt", fresh: "a/../new.txt"},
		{name: "absolute", dir: x.outside, file: filepath.Join(x.outside, "secret.txt"), fresh: filepath.Join(x.outside, "new.txt")},
		{name: "absolute-inside", dir: filepath.Join(x.main, "a"), file: filepath.Join(x.main, "in.txt"), fresh: filepath.Join(x.main, "new.txt")},
	}
	rows = append(rows, escapeSymlinkRows(t, x)...)
	x.runEscapes(rows, etag)

	// Positive controls: every method is registered and works on an in-root path, so no
	// denial above comes from a missing handler (an unknown method is permission_denied).
	for _, c := range []cell{
		{"fs.list", pp("a")},
		{"fs.read", pp("in.txt")},
		{"fs.search", map[string]any{"project_id": projA, "root": "main", "query": "inside", "mode": "content", "limit": 200}},
		{"fs.download.begin", dp("in.txt", 0)},
		{"fs.write", wp("a/w.txt", "w", nil)},
		{"fs.write.begin", bp("a/wb.txt", 3, nil)},
		{"fs.upload.begin", ub("a/u.bin", 3, 0)},
		{"fs.mkdir", pp("a/d")},
		{"fs.rename", rp("a/w.txt", "a/w2.txt")},
		{"fs.delete", pp("a/w2.txt")},
	} {
		if a := x.call("alice", c.method, c.params); a.Error != nil {
			t.Errorf("control %s on an in-root path: %q", c.method, a.Error.Data.Code)
		}
	}
}
