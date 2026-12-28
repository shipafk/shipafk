//go:build integration

package fs_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	mib       = 1 << 20
	total     = 500 * mib // F-11 AC2: literally 500 MiB
	chunk     = 64 * 1024
	gap       = 8 * mib   // the test sender never runs further ahead of the durable bytes
	heapLimit = 128 * mib // far below the file size: nothing buffers the whole upload
)

var projUp = "01J" + strings.Repeat("V", 23) // Crockford base32: no U

// moduleAt is the one daemon module registered at order.
func moduleAt(t *testing.T, order int) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == order {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at order %d, want exactly 1", len(found), order)
	}
	return found[0]
}

type upRig struct {
	t     *testing.T
	rig   *harness.Rig
	owner *harness.Device
	root  string
}

// newUpRig runs the real daemon (core, project and fs modules) with one adopted project
// whose main checkout is root.
func newUpRig(t *testing.T) *upRig {
	t.Helper()
	rig := harness.Start(t, harness.Options{Modules: []daemon.Module{
		moduleAt(t, daemon.OrderProject), moduleAt(t, daemon.OrderFS),
	}})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := &upRig{t: t, rig: rig, root: root, owner: rig.PairOwner(t)}
	if _, err := rig.DB.Exec(`INSERT INTO projects(id, slug, name, path, adopted, default_branch, created_at) VALUES (?,?,?,?,1,'main',1765000000000)`,
		projUp, "up", "up", root); err != nil {
		t.Fatal(err)
	}
	return u
}

func (u *upRig) call(c *client.Client, method string, params map[string]any) (json.RawMessage, string) {
	u.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	if err == nil {
		return raw, ""
	}
	var ce *client.CallError
	if !errors.As(err, &ce) {
		u.t.Fatalf("%s: %v", method, err)
	}
	return nil, ce.DataCode
}

// begin calls fs.upload.begin and returns the upload id and the durable offset. resume is the
// id of the upload's first begin, "" for a new upload.
func (u *upRig) begin(c *client.Client, path string, size, offset int64, resume string) (string, int64) {
	u.t.Helper()
	params := map[string]any{"project_id": projUp, "root": "main", "path": path, "size": size, "offset": offset}
	if resume != "" {
		params["resume"] = resume
	}
	raw, code := u.call(c, "fs.upload.begin", params)
	if code != "" {
		u.t.Fatalf("fs.upload.begin: %s", code)
	}
	var r struct {
		Upload string `json:"upload"`
		Offset *int64 `json:"offset"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Upload == "" {
		u.t.Fatalf("fs.upload.begin result: %v", err)
	}
	if r.Offset == nil {
		return r.Upload, 0
	}
	return r.Upload, *r.Offset
}

// staged is the number of bytes in the staging files under <data>/uploads.
func (u *upRig) staged() int64 {
	var n int64
	_ = filepath.WalkDir(filepath.Join(u.rig.Layout.Data, "uploads"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// stream is the seeded PRNG source: the same seed always yields the same bytes, so no
// buffer of the whole upload ever exists.
func stream(seed byte) *rand.ChaCha8 {
	var s [32]byte
	s[0] = seed
	return rand.NewChaCha8(s)
}

func sourceSum(seed byte, n int64) [32]byte {
	h := sha256.New()
	_, _ = io.CopyN(h, stream(seed), n)
	return [32]byte(h.Sum(nil))
}

func fileSum(t *testing.T, p string) ([32]byte, int64) {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open the committed file: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		t.Fatal(err)
	}
	return [32]byte(h.Sum(nil)), n
}

// send writes bytes [from, size) of the seed's stream to ch in chunks, never more than gap
// ahead of the staged bytes. stop, when non-nil, is asked after each chunk and ends the
// sending early when it returns true.
func (u *upRig) send(ctx context.Context, ch *client.Channel, seed byte, from, size int64, stop func() bool) error {
	src := stream(seed)
	if _, err := io.CopyN(io.Discard, src, from); err != nil {
		return err
	}
	buf := make([]byte, chunk)
	for sent := from; sent < size; {
		for sent-u.staged() > gap {
			if err := ctx.Err(); err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond)
		}
		n := int(min(int64(chunk), size-sent))
		_, _ = src.Read(buf[:n])
		if err := ch.Write(ctx, buf[:n]); err != nil {
			return err
		}
		sent += int64(n)
		if stop != nil && stop() {
			return nil
		}
	}
	return ch.Close()
}

// heapPeak samples the heap until stop is called and returns the peak growth.
func heapPeak() (stop func() uint64) {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse
	var peak atomic.Uint64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapInuse > base && m.HeapInuse-base > peak.Load() {
					peak.Store(m.HeapInuse - base)
				}
			}
		}
	}()
	return func() uint64 { close(done); wg.Wait(); return peak.Load() }
}

// F-11 AC2: given a 500 MiB upload interrupted at 60%, when the connection returns, then
// it resumes from the last acknowledged offset and the checksum matches.
func TestF11_A2_upload500MiBInterruptedAt60PctResumesChecksumMatches(t *testing.T) {
	u := newUpRig(t)
	const seed = 42
	const path = "big.bin"
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	peak := heapPeak()

	c1 := u.owner.Client
	id1, off := u.begin(c1, path, total, 0, "")
	if off != 0 {
		t.Fatalf("a first begin answered offset %d, want 0", off)
	}
	ch1, err := c1.OpenChannel(ctx, "upload", id1)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	var acked int64
	err = u.send(ctx, ch1, seed, 0, total, func() bool {
		if s := u.staged(); s >= total*6/10 {
			acked = s
			return true
		}
		return false
	})
	if err != nil || acked == 0 {
		t.Fatalf("the first leg ended before 60%% (staged %d): %v", u.staged(), err)
	}
	_ = c1.Close() // the connection drops at about 60%
	if _, err := os.Lstat(filepath.Join(u.root, path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a partial upload is visible at the target (err %v)", err)
	}

	c2 := u.rig.Dial(t, u.owner)
	id2, off := u.begin(c2, path, total, acked, id1)
	if off < acked || off > total {
		t.Fatalf("resume offset %d, want at least the acknowledged %d (the size is never reduced) and at most %d", off, acked, int64(total))
	}
	ch2, err := c2.OpenChannel(ctx, "upload", id2)
	if err != nil {
		t.Fatalf("OpenChannel after the reconnect: %v", err)
	}
	if err := u.send(ctx, ch2, seed, off, total, nil); err != nil {
		t.Fatalf("the resumed leg: %v", err)
	}
	if _, err := ch2.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("the upload channel ended with %v, want a clean close after the commit", err)
	}

	got, n := fileSum(t, filepath.Join(u.root, path))
	if n != total {
		t.Fatalf("the committed file has %d bytes, want %d", n, int64(total))
	}
	if got != sourceSum(seed, total) {
		t.Fatalf("SHA-256 of the committed file differs from the source stream")
	}
	if p := peak(); p > heapLimit {
		t.Errorf("heap grew by %d MiB during a %d MiB upload, want under %d MiB", p/mib, total/mib, heapLimit/mib)
	}
	if s := u.staged(); s != 0 {
		t.Errorf("%d staged bytes remain after the commit", s)
	}
}

// The upload channel over the real wiring: begin, open, send, close, committed.
func TestF11_A2_uploadBeginAndChannelCommitOnTheWire(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const size = 3*mib + 17
	id, off := u.begin(u.owner.Client, "small.bin", size, 0, "")
	ch, err := u.owner.Client.OpenChannel(ctx, "upload", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.send(ctx, ch, 7, off, size, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("the upload channel ended with %v, want a clean close after the commit", err)
	}
	if got, n := fileSum(t, filepath.Join(u.root, "small.bin")); n != size || got != sourceSum(7, size) {
		t.Fatalf("the committed file differs (%d bytes)", n)
	}
}

// One upload channel kind serves both announcers: an fs.write.begin upload routed by its
// id still reaches fs.write.
func TestF11_B_writeBeginUploadChannelOnTheWire(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	content := strings.Repeat("line of a saved file\n", 4000)
	raw, code := u.call(u.owner.Client, "fs.write.begin", map[string]any{"project_id": projUp, "root": "main", "path": "saved.txt", "size": len(content), "if_match": nil})
	if code != "" {
		t.Fatalf("fs.write.begin: %s", code)
	}
	var b struct {
		Upload string `json:"upload"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	ch, err := u.owner.Client.OpenChannel(ctx, "upload", b.Upload)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Write(ctx, []byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("the write upload channel ended with %v, want a clean close", err)
	}
	if _, code := u.call(u.owner.Client, "fs.write", map[string]any{"project_id": projUp, "root": "main", "path": "saved.txt", "upload": b.Upload, "if_match": nil}); code != "" {
		t.Fatalf("fs.write of the upload: %s", code)
	}
	got, err := os.ReadFile(filepath.Join(u.root, "saved.txt"))
	if err != nil || string(got) != content {
		t.Fatalf("saved.txt holds %d bytes (err %v), want %d", len(got), err, len(content))
	}
}

// An upload channel may only be opened on the connection its begin announced it on:
// another device of the same member and another member are refused, nothing is staged
// from them, and the announced connection can still use it.
func TestF11_A2_uploadChannelOfAnotherConnectionRefused(t *testing.T) {
	u := newUpRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const size = 256 * 1024
	id, _ := u.begin(u.owner.Client, "own.bin", size, 0, "")
	for _, other := range []*harness.Device{u.rig.PairDevice(t, u.owner), u.rig.PairMember(t, "member")} {
		ch, err := other.Client.OpenChannel(ctx, "upload", id)
		if err != nil {
			continue // refused before anything was sent
		}
		_ = ch.Write(ctx, make([]byte, 4096))
		_ = ch.Close()
		if _, err := ch.Read(ctx); !errors.Is(err, client.ErrChannelReset) {
			t.Errorf("a foreign upload channel ended with %v, want a reset", err)
		}
	}
	if s := u.staged(); s != 0 {
		t.Fatalf("foreign channels staged %d bytes", s)
	}
	ch, err := u.owner.Client.OpenChannel(ctx, "upload", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.send(ctx, ch, 9, 0, size, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("the owner's upload channel ended with %v, want a clean close after the commit", err)
	}
	if got, n := fileSum(t, filepath.Join(u.root, "own.bin")); n != size || got != sourceSum(9, size) {
		t.Fatalf("the committed file differs (%d bytes)", n)
	}
}
