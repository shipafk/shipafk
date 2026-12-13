//go:build integration

package fs_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

const downHeapLimit = 48 * mib // far below the 200 MiB file: nothing buffers the download

// seeded writes n bytes of stream(seed) to p.
func seeded(t *testing.T, p string, seed byte, n int64) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, stream(seed), n); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// sumFrom is the SHA-256 of stream(seed) bytes [from, n).
func sumFrom(seed byte, from, n int64) [32]byte {
	src := stream(seed)
	_, _ = io.CopyN(io.Discard, src, from)
	h := sha256.New()
	_, _ = io.CopyN(h, src, n-from)
	return [32]byte(h.Sum(nil))
}

type dlBegun struct {
	Download string `json:"download"`
	Size     int64  `json:"size"`
	Etag     string `json:"etag"`
}

func (u *upRig) dbegin(c *client.Client, path string, offset int64) dlBegun {
	u.t.Helper()
	raw, code := u.call(c, "fs.download.begin", map[string]any{"project_id": projUp, "root": "main", "path": path, "offset": offset})
	if code != "" {
		u.t.Fatalf("fs.download.begin %s: %s", path, code)
	}
	var b dlBegun
	if err := json.Unmarshal(raw, &b); err != nil || b.Download == "" || b.Etag == "" {
		u.t.Fatalf("fs.download.begin result %s: %v", raw, err)
	}
	return b
}

// drain reads a channel to its end and returns the SHA-256 and count of its bytes and the
// error that ended it (io.EOF for a clean close).
func drain(ctx context.Context, ch *client.Channel, onFirst func()) ([32]byte, int64, error) {
	h := sha256.New()
	var n int64
	for {
		p, err := ch.Read(ctx)
		if err != nil {
			return [32]byte(h.Sum(nil)), n, err
		}
		if n == 0 && onFirst != nil {
			onFirst()
		}
		h.Write(p)
		n += int64(len(p))
	}
}

// refused opens (kind, id) on c and requires a refusal: OPEN fails or the channel is reset
// before any byte arrives.
func refused(t *testing.T, ctx context.Context, c *client.Client, kind, id, what string) {
	t.Helper()
	ch, err := c.OpenChannel(ctx, kind, id)
	if err != nil {
		return
	}
	_, n, err := drain(ctx, ch, nil)
	if !errors.Is(err, client.ErrChannelReset) || n != 0 {
		t.Errorf("%s: the channel ended with %v after %d bytes, want a reset before any byte", what, err, n)
	}
}

// F-11 Behavior: a download over the real daemon streams the file, and a resume from an
// offset streams exactly the rest with the same etag.
func TestF11_B_downloadOnTheWireResumesFromOffset(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const size = 5*mib + 7
	seeded(t, filepath.Join(u.root, "dump.sql"), 3, size)
	b := u.dbegin(u.owner.Client, "dump.sql", 0)
	if b.Size != size {
		t.Fatalf("size %d, want %d", b.Size, size)
	}
	ch, err := u.owner.Client.OpenChannel(ctx, "download", b.Download)
	if err != nil {
		t.Fatal(err)
	}
	sum, n, err := drain(ctx, ch, nil)
	if !errors.Is(err, io.EOF) || n != size || sum != sourceSum(3, size) {
		t.Fatalf("download ended with %v after %d bytes (sum equal %v)", err, n, sum == sourceSum(3, size))
	}
	const off = 3 * mib
	r := u.dbegin(u.owner.Client, "dump.sql", off)
	if r.Etag != b.Etag {
		t.Fatalf("the unchanged file's etag moved from %q to %q", b.Etag, r.Etag)
	}
	ch, err = u.owner.Client.OpenChannel(ctx, "download", r.Download)
	if err != nil {
		t.Fatal(err)
	}
	if sum, n, err := drain(ctx, ch, nil); !errors.Is(err, io.EOF) || n != size-off || sum != sumFrom(3, off, size) {
		t.Fatalf("resumed download ended with %v after %d bytes", err, n)
	}
}

// FS-RESUME: a file changed after begin is refused at open; a file that changes during the
// transfer ends with a reset the client sees, never a clean end.
func TestF11_B_downloadRefusedIfFileChangedOnTheWire(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p := filepath.Join(u.root, "live.bin")
	const size = 32 * mib
	seeded(t, p, 4, size)
	b := u.dbegin(u.owner.Client, "live.bin", 0)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	refused(t, ctx, u.owner.Client, "download", b.Download, "a file changed after begin")
	if again := u.dbegin(u.owner.Client, "live.bin", 0); again.Etag == b.Etag {
		t.Fatalf("a changed file kept its etag %q", b.Etag)
	}

	b = u.dbegin(u.owner.Client, "live.bin", 0)
	ch, err := u.owner.Client.OpenChannel(ctx, "download", b.Download)
	if err != nil {
		t.Fatal(err)
	}
	_, n, err := drain(ctx, ch, func() {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = f.Write(make([]byte, mib))
		_ = f.Close()
	})
	if !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("a file changing during the transfer ended with %v after %d bytes, want a reset", err, n)
	}
	if n > size {
		t.Fatalf("%d bytes arrived, past the announced %d", n, size)
	}
}

// The blob descriptor of a large fs.read opens as a blob channel on the reader's connection.
func TestF11_B_blobChannelForLargeReadOnTheWire(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const size = 3*mib + 1
	seeded(t, filepath.Join(u.root, "big.bin"), 5, size)
	raw, code := u.call(u.owner.Client, "fs.read", map[string]any{"project_id": projUp, "root": "main", "path": "big.bin"})
	if code != "" {
		t.Fatalf("fs.read: %s", code)
	}
	var r struct {
		Blob string `json:"blob"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Blob == "" || r.Size != size {
		t.Fatalf("fs.read result %s: %v", raw, err)
	}
	ch, err := u.owner.Client.OpenChannel(ctx, "blob", r.Blob)
	if err != nil {
		t.Fatal(err)
	}
	if sum, n, err := drain(ctx, ch, nil); !errors.Is(err, io.EOF) || n != size || sum != sourceSum(5, size) {
		t.Fatalf("blob ended with %v after %d bytes", err, n)
	}
}

// Download and blob grants are single use and belong to the connection that asked: a
// second OPEN of one grant, another device of the same member and another member are
// refused; the asking connection can still use a fresh grant.
func TestF11_B_downloadAndBlobGrantsSingleUseAndPerConnection(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const size = 2*mib + 3
	seeded(t, filepath.Join(u.root, "g.bin"), 6, size)
	b := u.dbegin(u.owner.Client, "g.bin", 0)
	ch, err := u.owner.Client.OpenChannel(ctx, "download", b.Download)
	if err != nil {
		t.Fatal(err)
	}
	if _, n, err := drain(ctx, ch, nil); !errors.Is(err, io.EOF) || n != size {
		t.Fatalf("first open ended with %v after %d bytes", err, n)
	}
	refused(t, ctx, u.owner.Client, "download", b.Download, "a second open of one download grant")

	raw, code := u.call(u.owner.Client, "fs.read", map[string]any{"project_id": projUp, "root": "main", "path": "g.bin"})
	if code != "" {
		t.Fatalf("fs.read: %s", code)
	}
	var r struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Blob == "" {
		t.Fatalf("fs.read result %s: %v", raw, err)
	}
	fresh := u.dbegin(u.owner.Client, "g.bin", 0)
	for _, other := range []*harness.Device{u.rig.PairDevice(t, u.owner), u.rig.PairMember(t, "member")} {
		refused(t, ctx, other.Client, "download", fresh.Download, "a download grant of another connection")
		refused(t, ctx, other.Client, "blob", r.Blob, "a blob grant of another connection")
	}
	for kind, id := range map[string]string{"download": fresh.Download, "blob": r.Blob} {
		ch, err := u.owner.Client.OpenChannel(ctx, kind, id)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if sum, n, err := drain(ctx, ch, nil); !errors.Is(err, io.EOF) || n != size || sum != sourceSum(6, size) {
			t.Fatalf("%s ended with %v after %d bytes", kind, err, n)
		}
		refused(t, ctx, u.owner.Client, kind, id, "a second open of one "+kind+" grant")
	}
}

// FS-SECRETS over the wire: a Viewer with access to the project cannot download .env or
// .git/config, and gets no blob of a large .env.
func TestF11_B_viewerCannotDownloadSecretsOnTheWire(t *testing.T) {
	u := newUpRig(t)
	v := u.rig.PairMember(t, "viewer")
	if _, err := u.rig.DB.Exec(`INSERT INTO project_access(project_id, member_id) VALUES (?,?)`, projUp, v.MemberID); err != nil {
		t.Fatal(err)
	}
	seeded(t, filepath.Join(u.root, ".env"), 7, 70000)
	if err := os.MkdirAll(filepath.Join(u.root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	seeded(t, filepath.Join(u.root, ".git", "config"), 8, 100)
	seeded(t, filepath.Join(u.root, "ok.bin"), 9, 100)
	for _, p := range []string{".env", ".git/config", ".ENV"} {
		if _, code := u.call(v.Client, "fs.download.begin", map[string]any{"project_id": projUp, "root": "main", "path": p, "offset": 0}); code != "permission_denied" {
			t.Errorf("a Viewer's download of %s: %q, want permission_denied", p, code)
		}
	}
	if _, code := u.call(v.Client, "fs.read", map[string]any{"project_id": projUp, "root": "main", "path": ".env"}); code != "permission_denied" {
		t.Errorf("a Viewer's read of a large .env: %q, want permission_denied", code)
	}
	u.dbegin(v.Client, "ok.bin", 0)
}

// A 200 MiB download streams with heap growth far below its size: the server waits for
// credit and reads in bounded chunks.
func TestF11_B_download200MiBBoundedMemory(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const size = 200 * mib
	seeded(t, filepath.Join(u.root, "huge.bin"), 10, size)
	b := u.dbegin(u.owner.Client, "huge.bin", 0)
	stop := heapPeak()
	ch, err := u.owner.Client.OpenChannel(ctx, "download", b.Download)
	if err != nil {
		t.Fatal(err)
	}
	sum, n, err := drain(ctx, ch, nil)
	peak := stop()
	if !errors.Is(err, io.EOF) || n != size || sum != sourceSum(10, size) {
		t.Fatalf("200 MiB download ended with %v after %d bytes", err, n)
	}
	if peak > downHeapLimit {
		t.Fatalf("heap grew by %d MiB during a 200 MiB download, limit %d MiB", peak/mib, downHeapLimit/mib)
	}
}
