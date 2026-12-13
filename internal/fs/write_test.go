package fs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	ofs "github.com/shipafk/shipafk/internal/fs"
)

// t1 is the injected clock's start.
var t1 = time.UnixMilli(1765584000000).UTC()

var uploadID = regexp.MustCompile(`^u_[0-9A-HJKMNP-TV-Z]{26}$`)

// grantLog records the channels the writer announces.
type grantLog struct {
	mu  sync.Mutex
	got [][2]string
}

func (g *grantLog) grant(_ context.Context, kind, ref string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.got = append(g.got, [2]string{kind, ref})
	return nil
}

func (g *grantLog) list() [][2]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.got)
}

// wenv is the S59 test env with the write side registered on the same router.
type wenv struct {
	*env
	wr     *ofs.Writer
	clk    *clock.Fake
	grants *grantLog
}

func newWenv(t *testing.T) *wenv {
	t.Helper()
	e := newEnv(t)
	x := &wenv{env: e, clk: clock.NewFake(t1), grants: &grantLog{}}
	svc, err := ofs.New(ofs.Config{
		Roots: func(_ context.Context, projectID, root string) (string, error) {
			d, ok := e.roots[[2]string{projectID, root}]
			if !ok {
				return "", errors.New("no such root")
			}
			return d, nil
		},
		DataDir: e.data,
		Logger:  e.logs.Logger(),
	})
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	svc.Register(e.router)
	x.wr, err = ofs.NewWriter(svc, ofs.WriteConfig{Clock: x.clk, Grant: x.grants.grant})
	if err != nil {
		t.Fatalf("fs.NewWriter: %v", err)
	}
	x.wr.Register(e.router)
	return x
}

// serve is a goroutine-safe call (env.call counts ids and is not).
func (x *wenv) serve(who, method string, params any) answer {
	raw, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	out := x.router.Serve(context.Background(), x.who[who], fmt.Appendf(nil, `{"jsonrpc":"2.0","id":7,"method":%q,"params":%s}`, method, raw))
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		panic(err)
	}
	a.raw = out
	return a
}

// wp is fs.write params with inline content in projA's main checkout.
func wp(path, content string, ifMatch any) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path, "content": content, "if_match": ifMatch}
}

// pp is params of a one-path method in projA's main checkout.
func pp(path string) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path}
}

func rp(path, to string) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path, "to": to}
}

func bp(path string, size int, ifMatch any) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path, "size": size, "if_match": ifMatch}
}

// diskEtag is the MINOR etag m<mtime_ms>-<size> of the entry at p (not followed).
func diskEtag(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("m%d-%d", fi.ModTime().UnixMilli(), fi.Size())
}

// touch rewrites p with content and an mtime ms milliseconds after t0ms: a change on disk.
func touch(t *testing.T, p, content string, ms int64) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.UnixMilli(t0ms + ms)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func fileIs(t *testing.T, p, want string) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(p), err)
	}
	if !bytes.Equal(got, []byte(want)) {
		t.Errorf("%s: %d bytes on disk differ from the %d expected", filepath.Base(p), len(got), len(want))
	}
}

func etagOf(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var m map[string]json.RawMessage
	decode(t, raw, &m)
	if len(m) != 1 {
		t.Errorf("fs.write result has keys %v, want only etag", slices.Sorted(maps.Keys(m)))
	}
	var r struct {
		Etag string `json:"etag"`
	}
	decode(t, raw, &r)
	if r.Etag == "" {
		t.Fatalf("fs.write result has no etag")
	}
	return r.Etag
}

// snapshot maps every entry below dir to its kind, mode and content; symlinks are not
// followed.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			tgt, _ := os.Readlink(p)
			out[rel] = "l:" + tgt
		case d.IsDir():
			out[rel] = fmt.Sprintf("d%o", fi.Mode().Perm())
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("f%o:%s", fi.Mode().Perm(), b)
		default:
			out[rel] = "special:" + d.Type().String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sameTree reports the names (never the contents) that differ between two snapshots.
func sameTree(t *testing.T, label string, before, after map[string]string) {
	t.Helper()
	var diff []string
	for k, v := range before {
		if w, ok := after[k]; !ok {
			diff = append(diff, "-"+k)
		} else if w != v {
			diff = append(diff, "~"+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diff = append(diff, "+"+k)
		}
	}
	if len(diff) > 0 {
		slices.Sort(diff)
		t.Errorf("%s: the tree changed: %q", label, diff)
	}
}

// noContent fails if an answer carries any of the given payloads.
func noContent(t *testing.T, a answer, payloads ...string) {
	t.Helper()
	for _, p := range payloads {
		if p != "" && bytes.Contains(a.raw, []byte(p)) {
			t.Errorf("an answer carries file content")
		}
	}
}

func TestF11_A1_saveKeepsBytes(t *testing.T) {
	x := newWenv(t)
	doc := filepath.Join(x.main, "doc.txt")
	write(t, doc, "old\n")
	secret := x.secrets.Add(t, "saved content", "content-"+strings.Repeat("k", 32))
	content := "line one\r\nüñí ✓ " + secret + "\n\tlast line without newline"

	a := x.call("alice", "fs.write", wp("doc.txt", content, diskEtag(t, doc)))
	if a.Error != nil {
		t.Fatalf("fs.write: %q %q", a.Error.Data.Code, a.Error.Message)
	}
	noContent(t, a, secret)
	etag := etagOf(t, a.Result)
	fileIs(t, doc, content)
	if got := x.read("alice", projA, "main", "doc.txt").Etag; got != etag {
		t.Errorf("fs.write etag %q, fs.read etag %q", etag, got)
	}
	if fi, err := os.Lstat(doc); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("the saved file is not a regular file")
	}

	// The returned etag is the one the next save names.
	etag2 := etagOf(t, x.ok("alice", "fs.write", wp("doc.txt", "second", etag)))
	fileIs(t, doc, "second")
	if etag2 == etag {
		t.Errorf("the etag did not change across saves of different sizes")
	}

	// if_match null creates a file that does not exist yet, in the root and in a folder.
	etagOf(t, x.ok("alice", "fs.write", wp("new.txt", content, nil)))
	fileIs(t, filepath.Join(x.main, "new.txt"), content)
	mkdir(t, filepath.Join(x.main, "sub"))
	etagOf(t, x.ok("alice", "fs.write", wp("sub/n.txt", "", nil)))
	fileIs(t, filepath.Join(x.main, "sub", "n.txt"), "")

	// The session root is writable too.
	etagOf(t, x.ok("alice", "fs.write", map[string]any{"project_id": projA, "root": sessA, "path": "s.txt", "content": "in session", "if_match": nil}))
	fileIs(t, filepath.Join(x.sess, "s.txt"), "in session")

	// Nothing but the saved files appeared: no temporary file is left behind.
	got := slices.Sorted(maps.Keys(snapshot(t, x.main)))
	if want := []string{".", "doc.txt", "new.txt", "sub", filepath.Join("sub", "n.txt")}; !slices.Equal(got, want) {
		t.Errorf("main holds %q, want %q", got, want)
	}
}

func TestF11_A3_staleEtagReturnsConflictForWriteAndWriteBegin(t *testing.T) {
	x := newWenv(t)
	doc := filepath.Join(x.main, "doc.txt")
	write(t, doc, "as opened\n")
	opened := diskEtag(t, doc)
	theirs := x.secrets.Add(t, "changed on disk", "theirs-"+strings.Repeat("t", 32))
	touch(t, doc, theirs, 5000)

	mine := x.secrets.Add(t, "my save", "mine-"+strings.Repeat("m", 32))
	a := x.fail("alice", "fs.write", wp("doc.txt", mine, opened), "conflict")
	noContent(t, a, theirs, mine)
	fileIs(t, doc, theirs)

	x.fail("alice", "fs.write.begin", bp("doc.txt", len(mine), opened), "conflict")
	if g := x.grants.list(); len(g) != 0 {
		t.Errorf("a refused fs.write.begin announced %d channels", len(g))
	}
	fileIs(t, doc, theirs)

	// The check runs again at commit: begin with the current etag, the file changes, then
	// the commit of the upload is a conflict.
	current := diskEtag(t, doc)
	var br struct {
		Upload string `json:"upload"`
	}
	decode(t, x.ok("alice", "fs.write.begin", bp("doc.txt", len(mine), current)), &br)
	again := x.secrets.Add(t, "changed again", "again-"+strings.Repeat("a", 32))
	touch(t, doc, again, 10000)
	if err := x.wr.ReceiveUpload(context.Background(), br.Upload, strings.NewReader(mine)); err != nil {
		t.Fatalf("ReceiveUpload: %v", err)
	}
	a = x.fail("alice", "fs.write", map[string]any{"project_id": projA, "root": "main", "path": "doc.txt", "upload": br.Upload, "if_match": current}, "conflict")
	noContent(t, a, again, mine)
	fileIs(t, doc, again)

	// With the etag of what is on disk now, the save goes through.
	etagOf(t, x.ok("alice", "fs.write", wp("doc.txt", mine, diskEtag(t, doc))))
	fileIs(t, doc, mine)
}

func TestF11_A3_ifMatchNullOnExistingPathConflicts(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "doc.txt"), "existing\n")
	mkdir(t, filepath.Join(x.main, "sub"))
	before := snapshot(t, x.base)

	x.fail("alice", "fs.write", wp("doc.txt", "new", nil), "conflict")
	x.fail("alice", "fs.write", wp("sub", "new", nil), "conflict")
	x.fail("alice", "fs.write.begin", bp("doc.txt", 3, nil), "conflict")
	sameTree(t, "if_match null on existing paths", before, snapshot(t, x.base))
	if g := x.grants.list(); len(g) != 0 {
		t.Errorf("a refused fs.write.begin announced %d channels", len(g))
	}
}

// Concurrent saves of one path with the correct if_match chain: the etag check and the
// rename are one critical section, so exactly one save wins each round, and the file is
// never torn or missing for a reader.
func TestF11_A3_concurrentSavesOfOnePathAreSerialised(t *testing.T) {
	const n, rounds, base = 8, 25, 1000
	x := newWenv(t)
	doc := filepath.Join(x.main, "doc.txt")
	etag := etagOf(t, x.ok("alice", "fs.write", wp("doc.txt", strings.Repeat("0", base), nil)))

	stop := make(chan struct{})
	var torn []string
	var rmu sync.Mutex
	var rwg sync.WaitGroup
	rwg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := os.ReadFile(doc)
			bad := ""
			switch {
			case err != nil:
				bad = "unreadable or missing"
			case len(b) < base || len(b) > base+rounds:
				bad = fmt.Sprintf("%d bytes", len(b))
			case bytes.Count(b, b[:1]) != len(b):
				bad = "mixed bytes of two saves"
			}
			if bad != "" {
				rmu.Lock()
				torn = append(torn, bad)
				rmu.Unlock()
			}
		}
	})

	for r := 1; r <= rounds; r++ {
		type res struct {
			etag, code, content string
		}
		out := make([]res, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := range n {
			wg.Go(func() {
				content := strings.Repeat(string(rune('a'+g)), base+r) // a new size each round: a new etag
				<-start
				a := x.serve("alice", "fs.write", wp("doc.txt", content, etag))
				if a.Error != nil {
					out[g] = res{code: a.Error.Data.Code}
					return
				}
				var v struct {
					Etag string `json:"etag"`
				}
				_ = json.Unmarshal(a.Result, &v)
				out[g] = res{etag: v.Etag, content: content}
			})
		}
		close(start)
		wg.Wait()
		var winners []res
		for _, o := range out {
			switch {
			case o.etag != "":
				winners = append(winners, o)
			case o.code != "conflict":
				t.Errorf("round %d: a losing save got %q, want conflict", r, o.code)
			}
		}
		if len(winners) != 1 {
			t.Fatalf("round %d: %d saves won, want exactly 1", r, len(winners))
		}
		etag = winners[0].etag
		fileIs(t, doc, winners[0].content)
	}
	close(stop)
	rwg.Wait()
	if len(torn) > 0 {
		t.Errorf("a reader saw a torn or missing file %d times (first: %s)", len(torn), torn[0])
	}
	if got := len(snapshot(t, x.main)); got != 2 {
		t.Errorf("main holds %d entries after the saves, want the folder and doc.txt", got)
	}
}

// Every write method is refused for a Viewer (role) and for a Member without access to
// the project, through the real router, and nothing on disk changes; a Member with access
// can do the same calls.
func TestF11_A5_viewerWriteMethodsPermissionDenied(t *testing.T) {
	rows := []struct {
		method string
		params func(etag string) map[string]any
	}{
		{"fs.write", func(e string) map[string]any { return wp("doc.txt", "viewer bytes", e) }},
		{"fs.write", func(string) map[string]any { return wp("new.txt", "viewer bytes", nil) }},
		{"fs.write.begin", func(e string) map[string]any { return bp("doc.txt", 12, e) }},
		{"fs.mkdir", func(string) map[string]any { return pp("newdir") }},
		{"fs.rename", func(string) map[string]any { return rp("doc.txt", "moved.txt") }},
		{"fs.delete", func(string) map[string]any { return pp("doc.txt") }},
	}
	for _, row := range rows {
		t.Run(row.method, func(t *testing.T) {
			x := newWenv(t)
			doc := filepath.Join(x.main, "doc.txt")
			write(t, doc, "existing\n")
			write(t, filepath.Join(x.sess, "doc.txt"), "existing\n")
			params := row.params(diskEtag(t, doc))
			before := snapshot(t, x.base)

			x.fail("vera", row.method, params, "permission_denied")
			sess := maps.Clone(params)
			sess["root"] = sessA
			x.fail("vera", row.method, sess, "permission_denied")
			x.fail("carol", row.method, params, "permission_denied")
			sameTree(t, "after the refused calls", before, snapshot(t, x.base))
			if g := x.grants.list(); len(g) != 0 {
				t.Errorf("refused calls announced %d channels", len(g))
			}

			x.ok("alice", row.method, params)
		})
	}
}

// Both arguments of fs.rename are confined: a dot-dot segment or an absolute path in
// either is permission_denied and nothing moves (symlink rows: write_unix_test.go).
func TestF11_A5_renameBothPathsConfined(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	write(t, filepath.Join(x.outside, "o.txt"), "outside\n")
	mkdir(t, filepath.Join(x.main, "sub"))
	before := snapshot(t, x.base)
	for _, r := range [][2]string{
		{"../outside/o.txt", "got.txt"},
		{"sub/../../outside/o.txt", "got.txt"},
		{"in.txt", "../outside/x.txt"},
		{"in.txt", "sub/../../outside/x.txt"},
		{"in.txt", "../in.txt"},
		{"in.txt", filepath.Join(x.outside, "x.txt")},
		{filepath.Join(x.outside, "o.txt"), "got.txt"},
		{"in.txt", ".."},
	} {
		x.fail("alice", "fs.rename", rp(r[0], r[1]), "permission_denied")
	}
	sameTree(t, "refused renames", before, snapshot(t, x.base))
}

// A rename never replaces an existing entry: conflict, and both stay as they were.
func TestF11_A5_renameOntoExistingPathConflict(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "a.txt"), "a\n")
	write(t, filepath.Join(x.main, "b.txt"), "b\n")
	write(t, filepath.Join(x.main, "full", "f.txt"), "f\n")
	mkdir(t, filepath.Join(x.main, "empty"))
	before := snapshot(t, x.base)
	for _, r := range [][2]string{
		{"a.txt", "b.txt"},
		{"full", "empty"},
		{"a.txt", "empty"},
		{"full", "b.txt"},
		{"a.txt", "full/f.txt"},
	} {
		x.fail("alice", "fs.rename", rp(r[0], r[1]), "conflict")
	}
	sameTree(t, "conflicting renames", before, snapshot(t, x.base))
}

func TestF11_B_renameMovesFileAndFolder(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	write(t, filepath.Join(x.main, "dir", "deep", "x.txt"), "x\n")
	mkdir(t, filepath.Join(x.main, "sub"))

	x.ok("alice", "fs.rename", rp("in.txt", "sub/moved.txt"))
	fileIs(t, filepath.Join(x.main, "sub", "moved.txt"), "inside\n")
	if _, err := os.Lstat(filepath.Join(x.main, "in.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the renamed file is still at its old name")
	}
	x.ok("alice", "fs.rename", rp("dir", "dir2"))
	fileIs(t, filepath.Join(x.main, "dir2", "deep", "x.txt"), "x\n")
	if _, err := os.Lstat(filepath.Join(x.main, "dir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the renamed folder is still at its old name")
	}
	x.fail("alice", "fs.rename", rp("missing.txt", "m.txt"), "not_found")
}

func TestF11_B_renameRootOrDotGitRefused(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	before := snapshot(t, x.base)
	for _, r := range [][2]string{{".", "moved"}, {"./", "moved"}, {".git", "g"}, {".git/", "g"}, {"./.git", "g"}} {
		refused(t, x.call("alice", "fs.rename", rp(r[0], r[1])), "fs.rename "+r[0])
	}
	sameTree(t, "refused renames", before, snapshot(t, x.base))
}

// refused fails unless a is an error. MINOR fixes that the root and .git are refused, not
// the code, so both refusal codes are accepted.
func refused(t *testing.T, a answer, what string) {
	t.Helper()
	if a.Error == nil {
		t.Errorf("%s succeeded, want it refused", what)
		return
	}
	if c := a.Error.Data.Code; c != "permission_denied" && c != "invalid_argument" {
		t.Errorf("%s: error %q, want permission_denied or invalid_argument", what, c)
	}
}

func TestF11_B_mkdirCreatesFolderConfined(t *testing.T) {
	x := newWenv(t)
	x.ok("alice", "fs.mkdir", pp("newdir"))
	if fi, err := os.Lstat(filepath.Join(x.main, "newdir")); err != nil || !fi.IsDir() {
		t.Fatalf("fs.mkdir did not create the folder")
	}
	x.ok("alice", "fs.mkdir", pp("newdir/inner"))
	before := snapshot(t, x.base)
	for _, p := range []string{"../outside/made", "newdir/../../made", filepath.Join(x.outside, "made"), ".", ".."} {
		refused(t, x.call("alice", "fs.mkdir", pp(p)), "fs.mkdir "+p)
	}
	sameTree(t, "refused mkdir", before, snapshot(t, x.base))
}

// fs.write.begin announces the upload channel; S63a's handler hands the bytes to
// ReceiveUpload and fs.write naming the upload commits them atomically.
func TestF11_B_writeBeginAnnouncesUploadAndCommitWritesBytes(t *testing.T) {
	x := newWenv(t)
	doc := filepath.Join(x.main, "doc.bin")
	write(t, doc, "old\n")
	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i * 7 % 251) // NUL and non-UTF-8 bytes included
	}

	var br struct {
		Upload string `json:"upload"`
	}
	raw := x.ok("alice", "fs.write.begin", bp("doc.bin", len(payload), diskEtag(t, doc)))
	decode(t, raw, &br)
	if !uploadID.MatchString(br.Upload) {
		t.Fatalf("fs.write.begin upload %q does not match the upload_id pattern", br.Upload)
	}
	if g := x.grants.list(); !slices.Equal(g, [][2]string{{"upload", br.Upload}}) {
		t.Fatalf("fs.write.begin announced %q, want one upload channel for its id", g)
	}
	fileIs(t, doc, "old\n") // nothing changes before the commit
	if err := x.wr.ReceiveUpload(context.Background(), br.Upload, bytes.NewReader(payload)); err != nil {
		t.Fatalf("ReceiveUpload: %v", err)
	}
	fileIs(t, doc, "old\n")
	etag := etagOf(t, x.ok("alice", "fs.write", map[string]any{"project_id": projA, "root": "main", "path": "doc.bin", "upload": br.Upload, "if_match": diskEtag(t, doc)}))
	fileIs(t, doc, string(payload))
	if etag != diskEtag(t, doc) {
		t.Errorf("fs.write etag %q is not the etag of the committed file", etag)
	}

	// A new file through an upload.
	decode(t, x.ok("alice", "fs.write.begin", bp("fresh.bin", 5, nil)), &br)
	if err := x.wr.ReceiveUpload(context.Background(), br.Upload, strings.NewReader("12345")); err != nil {
		t.Fatalf("ReceiveUpload: %v", err)
	}
	x.ok("alice", "fs.write", map[string]any{"project_id": projA, "root": "main", "path": "fresh.bin", "upload": br.Upload, "if_match": nil})
	fileIs(t, filepath.Join(x.main, "fresh.bin"), "12345")
}

func TestF11_B_writeBeginUploadLimits(t *testing.T) {
	x := newWenv(t)
	x.fail("alice", "fs.write.begin", bp("big.bin", 2097153, nil), "invalid_argument")
	var br struct {
		Upload string `json:"upload"`
	}
	decode(t, x.ok("alice", "fs.write.begin", bp("max.bin", 2097152, nil)), &br)

	// More bytes than announced are refused.
	decode(t, x.ok("alice", "fs.write.begin", bp("small.bin", 4, nil)), &br)
	if err := x.wr.ReceiveUpload(context.Background(), br.Upload, strings.NewReader("12345")); err == nil {
		t.Errorf("ReceiveUpload took more bytes than fs.write.begin announced")
	}
	// An unknown upload id is refused, by ReceiveUpload and by fs.write.
	unknown := "u_" + strings.Repeat("0", 26)
	if err := x.wr.ReceiveUpload(context.Background(), unknown, strings.NewReader("x")); err == nil {
		t.Errorf("ReceiveUpload took bytes for an upload nobody began")
	}
	before := snapshot(t, x.base)
	if a := x.call("alice", "fs.write", map[string]any{"project_id": projA, "root": "main", "path": "u.bin", "upload": unknown, "if_match": nil}); a.Error == nil {
		t.Errorf("fs.write committed an upload nobody began")
	}
	sameTree(t, "commit of an unknown upload", before, snapshot(t, x.base))
}

// D-59: no write method acts in a root that is the data directory, contains it or lies
// inside it (outside <data>/worktrees); a session worktree below <data>/worktrees is fine.
func TestF11_B_writeMethodsRefuseDataDirRoots(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.data, "inner", "keep.txt"), "data\n")
	write(t, filepath.Join(x.data, "trash", projA, "1-old.txt"), "trashed\n")
	mkdir(t, filepath.Join(x.data, "worktrees", "w1"))
	for _, root := range []string{x.data, x.base, filepath.Join(x.data, "inner"), filepath.Join(x.data, "worktrees")} {
		x.roots[[2]string{projA, "main"}] = root
		before := snapshot(t, x.base)
		for _, c := range []struct {
			method string
			params map[string]any
		}{
			{"fs.write", wp("w.txt", "x", nil)},
			{"fs.write", wp("data/inner/keep.txt", "x", nil)},
			{"fs.write.begin", bp("w.txt", 1, nil)},
			{"fs.mkdir", pp("d")},
			{"fs.rename", rp("inner", "moved")},
			{"fs.rename", rp("keep.txt", "moved")},
			{"fs.delete", pp("inner")},
			{"fs.delete", pp("trash")},
			{"fs.delete", pp("keep.txt")},
		} {
			x.fail("alice", c.method, c.params, "permission_denied")
		}
		sameTree(t, "write calls in a data-dir root", before, snapshot(t, x.base))
	}
	if g := x.grants.list(); len(g) != 0 {
		t.Errorf("refused calls announced %d channels", len(g))
	}
	x.roots[[2]string{projA, "main"}] = filepath.Join(x.data, "worktrees", "w1")
	x.ok("alice", "fs.write", wp("w.txt", "in a worktree", nil))
	fileIs(t, filepath.Join(x.data, "worktrees", "w1", "w.txt"), "in a worktree")
}

// FS-SECRETS (D-52): a Viewer writes nothing; a Member is unrestricted for .env until F-22.
// The content never reaches an answer or a log.
func TestF11_B_memberMayWriteDotEnvViewerMayNot(t *testing.T) {
	x := newWenv(t)
	val := x.secrets.Add(t, "env value", "API_KEY="+strings.Repeat("z", 32))
	before := snapshot(t, x.base)
	x.fail("vera", "fs.write", wp(".env", val, nil), "permission_denied")
	sameTree(t, "viewer .env write", before, snapshot(t, x.base))

	a := x.call("alice", "fs.write", wp(".env", val, nil))
	if a.Error != nil {
		t.Fatalf("member fs.write .env: %q", a.Error.Data.Code)
	}
	noContent(t, a, val)
	fileIs(t, filepath.Join(x.main, ".env"), val)
	write(t, filepath.Join(x.main, ".git", "config"), "[core]\n")
	etagOf(t, x.ok("alice", "fs.write", wp(".git/config", val, diskEtag(t, filepath.Join(x.main, ".git", "config")))))
	x.ok("alice", "fs.rename", rp(".env", ".env.local"))
	x.ok("alice", "fs.delete", pp(".env.local"))
}
