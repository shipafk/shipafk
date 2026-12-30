package fs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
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
)

// Design pinned by these tests (S63a): the staging of an fs.upload.begin lives directly in
// <data>/uploads under a name derived from (member, project, root, path, size, id of the first
// begin), never from the user path; only a begin that names that id in resume goes on with it; each chunk is ONE channel Read, appended, then fsynced (step "upload-sync")
// before the next Read, so the durable offset is the last fsynced chunk boundary and a torn
// chunk (written, not fsynced) never counts; the age of a staging is its file mtime.

const (
	kib      = 1024
	readCap  = 64 * kib // the probe hands out at most this much per Read
	maxChunk = 4 << 20  // a handler asking for more per Read does not read in bounded chunks
)

var stagingName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type uenv struct {
	*wenv
	up *ofs.Uploader
}

func newUenv(t *testing.T) *uenv {
	t.Helper()
	x := newWenv(t)
	up, err := ofs.NewUploader(x.wr, ofs.UploadConfig{Clock: x.clk, Grant: x.grants.grant})
	if err != nil || up == nil {
		t.Fatalf("fs.NewUploader: %v", err)
	}
	up.Register(x.router)
	return &uenv{wenv: x, up: up}
}

// ub is fs.upload.begin params in projA's main checkout.
func ub(path string, size, offset int64) map[string]any {
	return map[string]any{"project_id": projA, "root": "main", "path": path, "size": size, "offset": offset}
}

// again is params of a later begin of the upload whose first begin answered first.
func again(first string, params map[string]any) map[string]any {
	params = maps.Clone(params)
	params["resume"] = first
	return params
}

type begun struct {
	Upload string `json:"upload"`
	Offset *int64 `json:"offset"`
}

func (b begun) off() int64 {
	if b.Offset == nil {
		return 0
	}
	return *b.Offset
}

// begin calls fs.upload.begin, which must succeed, announce exactly one upload channel
// for the returned id and answer only the schema's members.
func (x *uenv) begin(who string, params map[string]any) begun {
	x.t.Helper()
	before := len(x.grants.list())
	raw := x.ok(who, "fs.upload.begin", params)
	var keys map[string]json.RawMessage
	decode(x.t, raw, &keys)
	for k := range keys {
		if k != "upload" && k != "offset" {
			x.t.Errorf("fs.upload.begin result has member %q outside the schema", k)
		}
	}
	var b begun
	decode(x.t, raw, &b)
	if !uploadID.MatchString(b.Upload) {
		x.t.Fatalf("fs.upload.begin upload %q is not an upload id", b.Upload)
	}
	g := x.grants.list()
	if len(g) != before+1 || g[len(g)-1] != [2]string{"upload", b.Upload} {
		x.t.Fatalf("fs.upload.begin announced %v, want one (upload, %s)", g[before:], b.Upload)
	}
	return b
}

// refusedBegin wants code and no new grant.
func (x *uenv) refusedBegin(who string, params map[string]any, code string) {
	x.t.Helper()
	before := len(x.grants.list())
	x.fail(who, "fs.upload.begin", params, code)
	if n := len(x.grants.list()); n != before {
		x.t.Errorf("a refused fs.upload.begin announced %d channels", n-before)
	}
}

// payload is n bytes of a seeded PRNG stream, registered so no log may carry them.
func (x *uenv) payload(n int, seed uint64) []byte {
	x.t.Helper()
	var s [32]byte
	s[0] = byte(seed)
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(s).Read(b)
	if n >= 128 {
		x.secrets.Add(x.t, "upload payload", string(b[n/2:n/2+64]))
	}
	return b
}

// staged maps every regular file below <data>/uploads to its size (none: empty map).
func (x *uenv) staged() map[string]int64 {
	x.t.Helper()
	out := map[string]int64{}
	dir := filepath.Join(x.data, "uploads")
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipDir
			}
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil // purged since the folder was listed
			}
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			out[rel] = fi.Size()
		}
		return nil
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return out
}

func sum(m map[string]int64) (n int64) {
	for _, v := range m {
		n += v
	}
	return n
}

// ageStaging sets the mtime of every entry below <data>/uploads to at.
func (x *uenv) ageStaging(at time.Time) {
	x.t.Helper()
	for name := range x.staged() {
		if err := os.Chtimes(filepath.Join(x.data, "uploads", name), at, at); err != nil {
			x.t.Fatal(err)
		}
	}
}

func absent(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s exists (err %v), want nothing there", filepath.Base(p), err)
	}
}

// probe is an instrumented upload channel: it hands out src at most readCap bytes per
// Read and logs every Read and every fsync of the staging file (step "upload-sync").
type probe struct {
	t      *testing.T
	mu     sync.Mutex
	src    []byte
	handed int64
	events []string // "read" (data returned) or "sync"
	synced []int64  // handed at each upload-sync
	writes int
	maxBuf int
	stopAt int64        // > 0: after handing out this many bytes, block (see block)
	block  func() error // what Read returns once stopAt is reached; nil: io.EOF
	onRead func()       // called at the start of every Read
	failOn func(string, int) error
}

func (p *probe) Read(b []byte) (int, error) {
	if p.onRead != nil {
		p.onRead()
	}
	p.mu.Lock()
	p.maxBuf = max(p.maxBuf, len(b))
	if p.stopAt > 0 && p.handed >= p.stopAt {
		p.mu.Unlock()
		if p.block != nil {
			return 0, p.block()
		}
		return 0, io.EOF
	}
	n := min(len(b), readCap, len(p.src))
	if p.stopAt > 0 {
		n = min(n, int(p.stopAt-p.handed))
	}
	if n == 0 {
		p.mu.Unlock()
		return 0, io.EOF
	}
	copy(b, p.src[:n])
	p.src = p.src[n:]
	p.handed += int64(n)
	p.events = append(p.events, "read")
	p.mu.Unlock()
	return n, nil
}

// hook is installed as the Writer's fault seam.
func (p *probe) hook(step string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch step {
	case "upload-sync":
		if p.failOn != nil {
			if err := p.failOn(step, len(p.synced)+1); err != nil {
				return err
			}
		}
		p.events = append(p.events, "sync")
		p.synced = append(p.synced, p.handed)
	case "upload-write":
		p.writes++
		if p.failOn != nil {
			return p.failOn(step, p.writes)
		}
	}
	return nil
}

func (x *uenv) probe(src []byte) *probe {
	p := &probe{t: x.t, src: src}
	ofs.SetFault(x.wr, p.hook)
	return p
}

func (p *probe) lastSynced() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.synced) == 0 {
		return 0
	}
	return p.synced[len(p.synced)-1]
}

// stage begins an upload of payload at path and sends its first n bytes, then the channel
// ends (EOF): the upload must fail as short and keep n durable bytes. It returns the upload's id.
func (x *uenv) stage(who, path string, payload []byte, n int) string {
	x.t.Helper()
	b := x.begin(who, ub(path, int64(len(payload)), 0))
	if b.off() != 0 {
		x.t.Fatalf("a first begin answered offset %d, want 0", b.off())
	}
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(payload[:n])); err == nil {
		x.t.Fatalf("an upload short of its announced size succeeded")
	}
	return b.Upload
}

// F-11 AC2 (unit): an offset beyond what is durably staged is invalid_argument.
func TestF11_A2_offsetBeyondStagedIsInvalidArgument(t *testing.T) {
	x := newUenv(t)
	x.refusedBegin("alice", ub("doc.bin", 1000, 1), "invalid_argument")
	x.refusedBegin("alice", ub("doc.bin", 1000, -1), "invalid_argument")
	x.refusedBegin("alice", ub("doc.bin", -1, 0), "invalid_argument")
	x.refusedBegin("alice", ub("doc.bin", 1000, 1001), "invalid_argument")

	data := x.payload(300*kib, 1)
	first := x.stage("alice", "doc.bin", data, 100*kib)
	x.refusedBegin("alice", again(first, ub("doc.bin", int64(len(data)), 100*kib+1)), "invalid_argument")
	x.refusedBegin("alice", ub("doc.bin", int64(len(data)), 100*kib), "invalid_argument")
	if got := x.begin("alice", again(first, ub("doc.bin", int64(len(data)), 100*kib))).off(); got != 100*kib {
		t.Fatalf("resume offset %d, want the %d durable bytes", got, 100*kib)
	}
	absent(t, filepath.Join(x.main, "doc.bin"))
}

// F-11 AC2 (unit): a begin that names the upload resumes from the durable offset, the rest
// completes the upload and the commit happens on the last byte; the staging is then gone.
func TestF11_A2_resumeFromDurableOffsetCommitsOnLastByte(t *testing.T) {
	x := newUenv(t)
	data := x.payload(300*kib, 2)
	first := x.stage("alice", "doc.bin", data, 100*kib)
	absent(t, filepath.Join(x.main, "doc.bin"))
	if got := sum(x.staged()); got != 100*kib {
		t.Fatalf("%d bytes staged, want %d", got, 100*kib)
	}
	b := x.begin("alice", again(first, ub("doc.bin", int64(len(data)), 0)))
	if b.off() != 100*kib {
		t.Fatalf("resume offset %d, want %d", b.off(), 100*kib)
	}
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(data[b.off():])); err != nil {
		t.Fatalf("Receive the rest: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "doc.bin"), string(data))
	if s := x.staged(); len(s) != 0 {
		t.Errorf("%d staging files left after the commit", len(s))
	}
}

// F-11 AC2 (unit): another file of the same name and size starts empty, also while the first
// upload is unfinished, and neither file gets bytes of the other.
func TestF11_A2_anotherFileOfTheSameSizeStartsEmpty(t *testing.T) {
	x := newUenv(t)
	one, two := x.payload(300*kib, 20), x.payload(300*kib, 21)
	target := filepath.Join(x.main, "doc.bin")
	first := x.stage("alice", "doc.bin", one, 100*kib)

	b := x.begin("alice", ub("doc.bin", int64(len(two)), 0))
	if b.off() != 0 {
		t.Fatalf("a new upload starts at %d, want 0", b.off())
	}
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(two)); err != nil {
		t.Fatalf("Receive the second file: %v", err)
	}
	fileIs(t, target, string(two))

	r := x.begin("alice", again(first, ub("doc.bin", int64(len(one)), 0)))
	if r.off() != 100*kib {
		t.Fatalf("the first upload resumes at %d, want %d", r.off(), 100*kib)
	}
	if err := x.up.Receive(context.Background(), r.Upload, bytes.NewReader(one[r.off():])); err != nil {
		t.Fatalf("Receive the rest of the first file: %v", err)
	}
	fileIs(t, target, string(one))
}

// The id to go on with stays the one of the first begin, however often the upload is cut.
func TestF11_A2_everyResumeNamesTheFirstUpload(t *testing.T) {
	x := newUenv(t)
	data := x.payload(300*kib, 22)
	first := x.stage("alice", "doc.bin", data, 100*kib)
	b := x.begin("alice", again(first, ub("doc.bin", int64(len(data)), 0)))
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(data[100*kib:200*kib])); err == nil {
		t.Fatalf("an upload short of its announced size succeeded")
	}
	b = x.begin("alice", again(first, ub("doc.bin", int64(len(data)), 0)))
	if b.off() != 200*kib {
		t.Fatalf("the third begin resumes at %d, want %d", b.off(), 200*kib)
	}
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(data[b.off():])); err != nil {
		t.Fatalf("Receive the rest: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "doc.bin"), string(data))
}

// F-11 AC2 (unit): the byte count must equal the announced size: short is an error that
// keeps the staging for resume, more is refused and never lands at the target.
func TestF11_A2_sizeMismatchAtEndIsError(t *testing.T) {
	x := newUenv(t)
	data := x.payload(200*kib, 3)
	first := x.stage("alice", "short.bin", data, len(data)-1)
	absent(t, filepath.Join(x.main, "short.bin"))
	if got := x.begin("alice", again(first, ub("short.bin", int64(len(data)), int64(len(data)-1)))).off(); got != int64(len(data)-1) {
		t.Errorf("after a short upload the durable offset is %d, want %d", got, len(data)-1)
	}

	b := x.begin("alice", ub("long.bin", int64(len(data)), 0))
	long := append(slices.Clone(data), x.payload(5*kib, 4)...)
	if err := x.up.Receive(context.Background(), b.Upload, bytes.NewReader(long)); err == nil {
		t.Fatalf("an upload longer than its announced size succeeded")
	}
	if got, err := os.ReadFile(filepath.Join(x.main, "long.bin")); err == nil && !bytes.Equal(got, data) {
		t.Errorf("the target holds %d bytes, want nothing or exactly the %d announced", len(got), len(data))
	}
	for name, n := range x.staged() {
		if n > int64(len(data)) {
			t.Errorf("staging %s holds %d bytes, more than the announced %d", name, n, len(data))
		}
	}
}

// F-11 AC2 (unit): WINDOW credit is the acknowledgement, so the handler reads one bounded
// chunk, makes it durable (fsync) and only then reads again.
func TestF11_A2_creditAfterDurableOrdering(t *testing.T) {
	x := newUenv(t)
	data := x.payload(512*kib, 5)
	p := x.probe(data)
	b := x.begin("alice", ub("ordered.bin", int64(len(data)), 0))
	if err := x.up.Receive(context.Background(), b.Upload, p); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "ordered.bin"), string(data))
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.synced) == 0 {
		t.Fatalf("no upload-sync step observed")
	}
	unsynced := false
	for i, e := range p.events {
		switch e {
		case "read":
			if unsynced {
				t.Fatalf("event %d: Read before the previous chunk was fsynced (credit before durable)", i)
			}
			unsynced = true
		case "sync":
			unsynced = false
		}
	}
	if unsynced {
		t.Errorf("the last chunk was never fsynced")
	}
	if p.maxBuf > maxChunk {
		t.Errorf("Read asked for %d bytes at once, not a bounded chunk", p.maxBuf)
	}
}

// F-11 AC2 (unit): a crash in the middle of a chunk (written, not fsynced) resumes from
// the last fsynced boundary: the torn chunk does not count and the result is byte-exact.
func TestF11_A2_resumeAfterTornChunkFromLastFsyncedBoundary(t *testing.T) {
	x := newUenv(t)
	data := x.payload(400*kib, 6)
	p := x.probe(data)
	p.failOn = func(step string, n int) error {
		if step == "upload-sync" && n == 3 {
			return errors.New("simulated crash before fsync")
		}
		return nil
	}
	b := x.begin("alice", ub("torn.bin", int64(len(data)), 0))
	if err := x.up.Receive(context.Background(), b.Upload, p); err == nil {
		t.Fatalf("Receive succeeded through a failed fsync")
	}
	durable, handed := p.lastSynced(), p.handed
	if durable == 0 || handed <= durable {
		t.Fatalf("probe saw durable %d, handed %d: the crash did not land mid-chunk", durable, handed)
	}
	absent(t, filepath.Join(x.main, "torn.bin"))
	ofs.SetFault(x.wr, nil)
	x.refusedBegin("alice", again(b.Upload, ub("torn.bin", int64(len(data)), handed)), "invalid_argument")
	r := x.begin("alice", again(b.Upload, ub("torn.bin", int64(len(data)), durable)))
	if r.off() != durable {
		t.Fatalf("resume offset %d, want the last fsynced boundary %d", r.off(), durable)
	}
	if err := x.up.Receive(context.Background(), r.Upload, bytes.NewReader(data[r.off():])); err != nil {
		t.Fatalf("Receive the rest: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "torn.bin"), string(data))
}

// F-11 AC2 (unit): a failed chunk write (disk full) leaves the staging at its last durable
// boundary and resumable.
func TestF11_A2_diskFullKeepsLastDurableBoundary(t *testing.T) {
	x := newUenv(t)
	data := x.payload(400*kib, 7)
	p := x.probe(data)
	p.failOn = func(step string, n int) error {
		if step == "upload-write" && n == 3 {
			return errors.New("no space left on device")
		}
		return nil
	}
	b := x.begin("alice", ub("full.bin", int64(len(data)), 0))
	if err := x.up.Receive(context.Background(), b.Upload, p); err == nil {
		t.Fatalf("Receive succeeded through a failed write")
	}
	durable := p.lastSynced()
	ofs.SetFault(x.wr, nil)
	if p.handed > durable {
		x.refusedBegin("alice", again(b.Upload, ub("full.bin", int64(len(data)), p.handed)), "invalid_argument")
	}
	r := x.begin("alice", again(b.Upload, ub("full.bin", int64(len(data)), durable)))
	if r.off() != durable {
		t.Fatalf("resume offset %d, want %d", r.off(), durable)
	}
	if err := x.up.Receive(context.Background(), r.Upload, bytes.NewReader(data[r.off():])); err != nil {
		t.Fatalf("Receive the rest: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "full.bin"), string(data))
}

// Cancellation (the channel's context ends, as on connection loss) keeps the staging
// intact and resumable.
func TestF11_A2_cancellationKeepsStagingResumable(t *testing.T) {
	x := newUenv(t)
	data := x.payload(300*kib, 8)
	p := x.probe(data)
	ctx, cancel := context.WithCancel(context.Background())
	p.stopAt = 128 * kib
	p.block = func() error { cancel(); <-ctx.Done(); return ctx.Err() }
	b := x.begin("alice", ub("cancel.bin", int64(len(data)), 0))
	if err := x.up.Receive(ctx, b.Upload, p); err == nil {
		t.Fatalf("a cancelled Receive succeeded")
	}
	absent(t, filepath.Join(x.main, "cancel.bin"))
	ofs.SetFault(x.wr, nil)
	r := x.begin("alice", again(b.Upload, ub("cancel.bin", int64(len(data)), 128*kib)))
	if r.off() != 128*kib {
		t.Fatalf("resume offset %d, want %d", r.off(), 128*kib)
	}
	if err := x.up.Receive(context.Background(), r.Upload, bytes.NewReader(data[r.off():])); err != nil {
		t.Fatalf("Receive the rest: %v", err)
	}
	fileIs(t, filepath.Join(x.main, "cancel.bin"), string(data))
}

// The staging is keyed by member, project, root, path and size beside the upload's id: nobody
// else resumes it with that id, and the user path never appears in a staging name.
func TestF11_A2_stagingKeyedPerMemberProjectRootPathSize(t *testing.T) {
	x := newUenv(t)
	data := x.payload(300*kib, 9)
	const path = "dir/My Report.bin"
	mkdir(t, filepath.Join(x.main, "dir"))
	mkdir(t, filepath.Join(x.sess, "dir"))
	first := x.stage("alice", path, data, 100*kib)
	size := int64(len(data))

	x.refusedBegin("owner", again(first, ub(path, size, 100*kib)), "invalid_argument")
	if got := x.begin("owner", again(first, ub(path, size, 0))).off(); got != 0 {
		t.Errorf("another member resumes at %d, want 0", got)
	}
	x.refusedBegin("alice", again(first, ub(path, size+1, 100*kib)), "invalid_argument")
	sess := again(first, ub(path, size, 100*kib))
	sess["root"] = sessA
	x.refusedBegin("alice", sess, "invalid_argument")
	x.refusedBegin("alice", again(first, ub("dir/other.bin", size, 100*kib)), "invalid_argument")

	// The other member's bytes never reach alice's staging.
	ob := x.begin("owner", again(first, ub(path, size, 0)))
	_ = x.up.Receive(context.Background(), ob.Upload, bytes.NewReader(x.payload(50*kib, 10)))
	if got := x.begin("alice", again(first, ub(path, size, 100*kib))).off(); got != 100*kib {
		t.Fatalf("alice resumes at %d after another member's upload, want %d", got, 100*kib)
	}
	for name := range x.staged() {
		if strings.ContainsAny(name, `/\`) || !stagingName.MatchString(name) {
			t.Errorf("staging name %q is not one plain file name in <data>/uploads", name)
		}
		for _, part := range []string{"Report", "dir", "My", ".bin"} {
			if strings.Contains(name, part) {
				t.Errorf("staging name %q carries part of the user path", name)
			}
		}
	}
	absent(t, filepath.Join(x.main, path))
}

// Stagings expire 24 hours after their last write, on the injected clock; the purge
// touches nothing outside <data>/uploads.
func TestF11_A2_stagingExpiresAfter24hOnInjectedClock(t *testing.T) {
	x := newUenv(t)
	data := x.payload(200*kib, 11)
	first := x.stage("alice", "exp.bin", data, 64*kib)
	old := t1.Add(-30 * day)
	keep := []string{filepath.Join(x.data, "keep.txt"), filepath.Join(x.data, "trash", projA, "1-keep.txt")}
	for _, k := range keep {
		mkdir(t, filepath.Dir(k))
		write(t, k, "keep\n")
		if err := os.Chtimes(k, old, old); err != nil {
			t.Fatal(err)
		}
	}

	x.ageStaging(t1)
	if err := ofs.PurgeUploads(x.data, t1.Add(day-time.Millisecond)); err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if got := x.begin("alice", again(first, ub("exp.bin", int64(len(data)), 64*kib))).off(); got != 64*kib {
		t.Fatalf("before 24 h the staging resumes at %d, want %d", got, 64*kib)
	}
	x.ageStaging(t1)
	if err := ofs.PurgeUploads(x.data, t1.Add(day+time.Millisecond)); err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if s := x.staged(); sum(s) != 0 {
		t.Errorf("after 24 h %d staged bytes remain", sum(s))
	}
	x.refusedBegin("alice", again(first, ub("exp.bin", int64(len(data)), 64*kib)), "invalid_argument")
	for _, k := range keep {
		fileIs(t, k, "keep\n")
	}
	if err := ofs.PurgeUploads(t.TempDir(), t1); err != nil {
		t.Errorf("PurgeUploads without an uploads folder: %v", err)
	}
}

// The uploader purges expired stagings once at start, before StartPurge returns, then
// daily on the injected clock.
func TestF11_A2_stagingPurgeAtStartAndDaily(t *testing.T) {
	x := newUenv(t)
	data := x.payload(200*kib, 12)
	x.stage("alice", "a.bin", data, 64*kib)
	x.ageStaging(t1.Add(-day - time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := x.up.StartPurge(ctx); err != nil {
		t.Fatalf("StartPurge: %v", err)
	}
	if s := x.staged(); sum(s) != 0 {
		t.Fatalf("the start purge left %d staged bytes", sum(s))
	}
	x.stage("alice", "b.bin", data, 64*kib)
	x.ageStaging(t1)
	eventually(t, "the daily purge timer is armed", func() bool { return x.clk.Pending() >= 1 })
	x.clk.Advance(day + time.Hour)
	eventually(t, "the daily purge removes the expired staging", func() bool { return sum(x.staged()) == 0 })
	cancel()
	eventually(t, "the purge timer stops with its context", func() bool { return x.clk.Pending() == 0 })
}

// The size cap (2 GiB; lowered through the test seam) applies to the announced size and to
// the bytes written.
func TestF11_A2_sizeCapOnAnnouncedAndWritten(t *testing.T) {
	x := newUenv(t)
	x.refusedBegin("alice", ub("big.bin", 1<<31+1, 0), "invalid_argument")
	x.begin("alice", ub("big.bin", 1<<31, 0))

	y := newUenv(t)
	const capN = 200 * kib
	ofs.SetUploadCap(y.up, capN)
	y.refusedBegin("alice", ub("c.bin", capN+1, 0), "invalid_argument")
	data := y.payload(capN+50*kib, 13)
	b := y.begin("alice", ub("c.bin", capN, 0))
	if err := y.up.Receive(context.Background(), b.Upload, bytes.NewReader(data)); err == nil {
		t.Fatalf("an upload over the cap succeeded")
	}
	if got, err := os.ReadFile(filepath.Join(y.main, "c.bin")); err == nil && !bytes.Equal(got, data[:capN]) {
		t.Errorf("the target holds %d bytes, want nothing or exactly the %d announced", len(got), capN)
	}
	for name, n := range y.staged() {
		if n > capN {
			t.Errorf("staging %s holds %d bytes, more than the cap %d", name, n, capN)
		}
	}
}

// The commit is atomic: while bytes arrive the target keeps its old content, never a
// partial file, and no temporary file is left beside it.
func TestF11_A2_commitIsAtomicTargetNeverPartial(t *testing.T) {
	x := newUenv(t)
	target := filepath.Join(x.main, "atomic.bin")
	write(t, target, "old content\n")
	data := x.payload(400*kib, 14)
	p := x.probe(data)
	var seen []string
	p.onRead = func() {
		b, err := os.ReadFile(target)
		if err != nil || string(b) != "old content\n" {
			seen = append(seen, "partial or missing")
		}
	}
	b := x.begin("alice", ub("atomic.bin", int64(len(data)), 0))
	if err := x.up.Receive(context.Background(), b.Upload, p); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if len(seen) > 0 {
		t.Errorf("the target was not the old file during the upload %d times", len(seen))
	}
	fileIs(t, target, string(data))
	ents, err := os.ReadDir(x.main)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"atomic.bin"}) {
		t.Errorf("the root holds %q after the commit, want only the target", names)
	}
}

// Hostile paths and roots: nothing is staged, nothing announced, nothing created outside.
func TestF11_A2_hostilePathsAndRootsRefused(t *testing.T) {
	x := newUenv(t)
	before := snapshot(t, x.outside)
	for _, p := range []string{"../escape.bin", "a/../../escape.bin", x.outside + "/abs.bin", "/etc/abs.bin"} {
		x.refusedBegin("alice", ub(p, 10, 0), "permission_denied")
	}
	for _, p := range []string{"nul\x00name.bin", `back\..\slash.bin`, "", "."} {
		before := len(x.grants.list())
		if a := x.call("alice", "fs.upload.begin", ub(p, 10, 0)); a.Error == nil {
			t.Errorf("fs.upload.begin of %q succeeded", p)
		}
		if n := len(x.grants.list()); n != before {
			t.Errorf("a refused fs.upload.begin announced %d channels", n-before)
		}
	}
	for _, root := range []string{x.data, filepath.Join(x.data, "uploads"), x.base} {
		x.roots[[2]string{projA, "main"}] = root
		mkdir(t, root)
		x.refusedBegin("alice", ub("in.bin", 10, 0), "permission_denied")
	}
	if s := x.staged(); len(s) != 0 {
		t.Errorf("refused begins left %d staging files", len(s))
	}
	sameTree(t, "outside after hostile begins", before, snapshot(t, x.outside))
	if err := x.up.Receive(context.Background(), "u_"+strings.Repeat("0", 26), bytes.NewReader([]byte("x"))); err == nil {
		t.Errorf("Receive of an unknown upload id succeeded")
	}
	if err := x.up.Receive(context.Background(), "../../escape", bytes.NewReader([]byte("x"))); err == nil {
		t.Errorf("Receive of a hostile upload id succeeded")
	}
	if s := x.staged(); len(s) != 0 {
		t.Errorf("hostile receives left %d staging files", len(s))
	}
}

// F-11 AC5 (closing): a Viewer calling fs.upload.begin gets permission_denied through the
// real router: no staging file, no grant; a member with access may.
func TestF11_A5_viewerUploadBeginPermissionDenied(t *testing.T) {
	x := newUenv(t)
	params := ub("up.bin", 10, 0)
	x.refusedBegin("vera", params, "permission_denied")
	sess := maps.Clone(params)
	sess["root"] = sessA
	x.refusedBegin("vera", sess, "permission_denied")
	x.refusedBegin("carol", params, "permission_denied")
	if g := x.grants.list(); len(g) != 0 {
		t.Errorf("refused calls announced %d channels", len(g))
	}
	if s := x.staged(); len(s) != 0 {
		t.Errorf("refused calls left %d staging files", len(s))
	}
	absent(t, filepath.Join(x.main, "up.bin"))
	x.begin("alice", params)
}
