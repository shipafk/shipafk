//go:build integration

// F-02 AC2 end to end, the closing Go leg (S16 is the synthetic one): the real daemon, a
// real terminal and a real fs.download.begin download share ONE connection whose every
// byte, both directions, crosses an in-process 10 Mbit/s link (internal/testkit/linkemu)
// spliced between two loopback sockets. Expected runtime about 45 s: the 50 MiB download
// at 10 Mbit/s takes about 42 s, the 200 samples about 20 s of it.
package echo_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/testkit/linkemu"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	linkRate   = 10_000_000            // bits per second in each direction (F-02 AC2)
	linkDelay  = 10 * time.Millisecond // one-way propagation, as in the S16 synthetic leg
	readChunk  = 8 << 10               // bytes the link takes from a socket at once
	fileSize   = 50 << 20              // F-02 AC2: a 50 MiB download
	samples    = 200                   // PLAN S65: 200 echo samples during the download
	samplePace = 100 * time.Millisecond
	idleProbes = 10
	warmup     = 1 << 20                // download bytes received before the first sample
	echoLimit  = 150 * time.Millisecond // F-02 AC2: p95 under 150 ms. Never move it (ECHO).
	rateSlack  = 1.02                   // the wire may exceed the configured rate by 2% at most
	minShare   = 0.80                   // the download keeps at least 80% of the rate
	dlDeadline = 3 * time.Minute        // about four times the expected download time
	// sockBuf is SO_RCVBUF and SO_SNDBUF on the splice's own sockets: a router queue of a
	// few tens of KiB in all. With OS-default buffers (hundreds of KiB, autotuned) the link
	// would acknowledge the daemon's data into them and not be a bottleneck with a bounded
	// queue; bounded, TCP back-pressure reaches the daemon as at a real bottleneck.
	sockBuf    = 16 << 10
	maxSockBuf = 64 << 10 // the OS may round the value (Linux doubles it), never above this
)

var project = "01J" + strings.Repeat("E", 23) // Crockford base32

func TestF02_A2_echoUnder150msDuringRealDownload(t *testing.T) {
	setupShell(t)
	mods := []daemon.Module{module(t, daemon.OrderProject), module(t, daemon.OrderFS), module(t, daemon.OrderTerminal)}
	slices.SortFunc(mods, func(a, b daemon.Module) int { return cmp.Compare(a.Order, b.Order) })
	rig := harness.Start(t, harness.Options{Modules: mods})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := writeFile(t, filepath.Join(root, "big.bin"))
	if _, err := rig.DB.Exec(`INSERT INTO projects(id, slug, name, path, adopted, default_branch, created_at) VALUES (?,?,?,?,1,'main',?)`,
		project, "echo", "echo", root, time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	owner := rig.PairOwner(t)
	_ = owner.Client.Close() // the pairing connection bypasses the link; from here the device has one connection

	lk := startLink(t, strings.TrimPrefix(rig.URL, "ws://"))
	c := dialThrough(t, rig, owner, lk)

	ctx, cancel := context.WithTimeout(context.Background(), dlDeadline+time.Minute)
	defer cancel()
	var open struct {
		TerminalID string `json:"terminal_id"`
	}
	decode(t, "terminal.open", call(t, c, "terminal.open",
		map[string]any{"project_id": project, "root": "main", "shell": shellParam, "cols": 80, "rows": 24}), &open)
	call(t, c, "terminal.attach", map[string]any{"terminal_id": open.TerminalID, "cols": 80, "rows": 24, "replay": true})
	term, err := c.OpenChannel(ctx, "terminal", open.TerminalID)
	if err != nil {
		t.Fatalf("OpenChannel(terminal): %v", err)
	}
	echoes := readEchoes(ctx, term)

	// Idle probes: an echo faster than the emulated round trip did not cross the link.
	seq := 0
	idle := make([]time.Duration, 0, idleProbes)
	for range idleProbes {
		seq++
		idle = append(idle, probe(t, ctx, term, echoes, seq))
	}
	if m := slices.Min(idle); m < 2*linkDelay {
		t.Fatalf("idle echo %v is below the emulated round trip %v: the terminal does not cross the link", m, 2*linkDelay)
	}

	var begun struct {
		Download string `json:"download"`
		Size     int64  `json:"size"`
	}
	decode(t, "fs.download.begin", call(t, c, "fs.download.begin",
		map[string]any{"project_id": project, "root": "main", "path": "big.bin", "offset": 0}), &begun)
	if begun.Size != fileSize || begun.Download == "" {
		t.Fatalf("fs.download.begin: size %d (want %d), download id set %v", begun.Size, fileSize, begun.Download != "")
	}
	dch, err := c.OpenChannel(ctx, "download", begun.Download)
	if err != nil {
		t.Fatalf("OpenChannel(download): %v", err)
	}
	dl := startDownload(ctx, dch, lk)
	select {
	case <-dl.warm:
	case <-dl.finished:
		t.Fatalf("the download ended (%v) after %d bytes, before the first sample", dl.err, dl.n)
	case <-time.After(harness.Wait):
		t.Fatalf("the download delivered fewer than %d bytes within %v", warmup, harness.Wait)
	}
	if n := lk.accepted.Load(); n != 1 {
		t.Fatalf("%d connections crossed the link, want 1: terminal and download must share one mux connection", n)
	}
	lk.checkBufs(t)

	tick := time.NewTicker(samplePace)
	defer tick.Stop()
	rtts := make([]time.Duration, 0, samples)
	var firstStart, lastEnd time.Time
	// A download that ends first stops the sampling but not the report below, so the
	// numbers print in every case.
	for len(rtts) < samples && !dl.done.Load() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("sampling stopped after %d of %d samples: %v", len(rtts), samples, ctx.Err())
		}
		if dl.done.Load() {
			break
		}
		if firstStart.IsZero() {
			firstStart = time.Now()
		}
		seq++
		rtts = append(rtts, probe(t, ctx, term, echoes, seq))
		lastEnd = time.Now()
	}
	stillRunning := !dl.done.Load()
	if len(rtts) == 0 {
		t.Fatalf("the download ended before the first sample")
	}

	select {
	case <-dl.finished:
	case <-time.After(dlDeadline):
		t.Fatalf("the download did not end within %v (%d of %d bytes)", dlDeadline, atomic.LoadInt64(&dl.progress), int64(fileSize))
	}
	dur := dl.last.Sub(dl.first)
	goodput := float64(dl.n*8) / dur.Seconds()
	wire := float64((dl.wireLast-dl.wireFirst)*8) / dur.Seconds()
	s := slices.Clone(rtts)
	slices.Sort(s)
	p95 := rank(s, 95)
	t.Logf("F-02 AC2: echo p95 %v (limit %v), median %v, max %v, min %v over %d samples in %v; idle median %v",
		p95, echoLimit, rank(s, 50), s[len(s)-1], s[0], len(s), lastEnd.Sub(firstStart), rank(slices.Sorted(slices.Values(idle)), 50))
	t.Logf("F-02 AC2: download %d bytes in %v: goodput %.2f Mbit/s, wire %.2f Mbit/s, configured %.2f Mbit/s; uplink %d bytes; connections through the link %d",
		dl.n, dur, goodput/1e6, wire/1e6, float64(linkRate)/1e6, lk.up.Load(), lk.accepted.Load())
	// The daemon's outstanding-DATA controller (S65c) logs its limit, minRTT and rateMax when
	// a paced channel ends: numbers only.
	if b, err := os.ReadFile(rig.Layout.Log); err == nil {
		for l := range strings.SplitSeq(string(b), "\n") {
			if strings.Contains(l, "mux: pacer") {
				t.Logf("F-02 AC2: daemon controller: %s", l)
			}
		}
	}

	if len(rtts) != samples {
		t.Errorf("the download ended after %d of %d samples: every sample must fall inside it (pace %v)", len(rtts), samples, samplePace)
	}
	if !stillRunning || !lastEnd.Before(dl.last) {
		t.Errorf("the last sample ended %v after the download's last byte: samples must all fall inside the download", lastEnd.Sub(dl.last))
	}
	if n := lk.accepted.Load(); n != 1 {
		t.Errorf("%d connections crossed the link, want 1 (a redial would split terminal and download)", n)
	}
	if !errors.Is(dl.err, io.EOF) || dl.n != fileSize {
		t.Errorf("download ended with %v after %d bytes, want io.EOF after %d", dl.err, dl.n, fileSize)
	} else if dl.sum != want {
		t.Errorf("downloaded SHA-256 differs from the file's")
	}
	if wire > float64(linkRate)*rateSlack {
		t.Errorf("wire rate %.2f Mbit/s exceeds the configured %.2f Mbit/s by more than %.0f%%: the link is too fast",
			wire/1e6, float64(linkRate)/1e6, (rateSlack-1)*100)
	}
	if goodput < float64(linkRate)*minShare {
		t.Errorf("download goodput %.2f Mbit/s is below %.0f%% of %.2f Mbit/s: the link or the flow control is too slow",
			goodput/1e6, minShare*100, float64(linkRate)/1e6)
	}
	if p95 >= echoLimit {
		t.Errorf("terminal echo p95 %v during the download, want under %v (F-02 AC2; escalate per ECHO, never move the limit)", p95, echoLimit)
	}
}

// rank is the nearest-rank percentile p of sorted s.
func rank(s []time.Duration, p int) time.Duration { return s[(p*len(s)+99)/100-1] }

// link splices loopback TCP connections to target through one emulated link per
// direction: every byte of the connection, channel 0 included, is serialised at linkRate
// and delayed by linkDelay. A direction takes the next chunk from its socket only while at
// most one chunk waits behind the one being serialised, so the sender meets back-pressure
// as on a real bottleneck instead of an unbounded queue.
type link struct {
	ln       net.Listener
	accepted atomic.Int32
	down, up atomic.Int64 // bytes delivered toward the client and toward the daemon

	bufMu  sync.Mutex
	bufs   []string // effective buffer sizes read back from each splice socket
	bufMax int
	bufErr error
}

// boundBufs sets sockBuf on a socket before it listens or connects (accepted sockets
// inherit it), so the handshake already advertises a small window. record sets it again on
// the connected socket: macOS resizes the buffers to MSS multiples during the handshake.
func boundBufs(_, _ string, rc syscall.RawConn) error {
	var err error
	if cerr := rc.Control(func(fd uintptr) { err = setBufs(fd) }); cerr != nil {
		return cerr
	}
	return err
}

// record bounds the buffers of one connected splice socket and reads the effective sizes back.
func (l *link) record(side string, c net.Conn) {
	var rcv, snd int
	rc, err := c.(syscall.Conn).SyscallConn()
	if err == nil {
		if cerr := rc.Control(func(fd uintptr) {
			if err = setBufs(fd); err == nil {
				rcv, snd, err = getBufs(fd)
			}
		}); cerr != nil {
			err = cerr
		}
	}
	l.bufMu.Lock()
	defer l.bufMu.Unlock()
	if err != nil {
		l.bufErr = errors.Join(l.bufErr, err)
		return
	}
	l.bufs = append(l.bufs, fmt.Sprintf("%s SO_RCVBUF %d SO_SNDBUF %d", side, rcv, snd))
	l.bufMax = max(l.bufMax, rcv, snd)
}

// checkBufs fails unless both splice sockets of the one connection run bounded buffers.
func (l *link) checkBufs(t *testing.T) {
	t.Helper()
	l.bufMu.Lock()
	defer l.bufMu.Unlock()
	t.Logf("splice socket buffers (set %d, at most %d): %s", sockBuf, maxSockBuf, strings.Join(l.bufs, "; "))
	if l.bufErr != nil || len(l.bufs) != 2 || l.bufMax > maxSockBuf {
		t.Fatalf("splice buffers not bounded: %d sockets read back, largest %d (limit %d), error %v",
			len(l.bufs), l.bufMax, maxSockBuf, l.bufErr)
	}
}

func startLink(t *testing.T, target string) *link {
	t.Helper()
	ln, err := (&net.ListenConfig{Control: boundBufs}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("link listener: %v", err)
	}
	l := &link{ln: ln}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		socks []net.Conn
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			cl, err := ln.Accept()
			if err != nil {
				return
			}
			l.accepted.Add(1)
			sv, err := (&net.Dialer{Control: boundBufs}).Dial("tcp", target)
			if err != nil {
				_ = cl.Close()
				continue
			}
			l.record("client side", cl)
			l.record("daemon side", sv)
			mu.Lock()
			socks = append(socks, cl, sv)
			mu.Unlock()
			wg.Add(2)
			go func() { defer wg.Done(); shape(sv, cl, &l.down) }()
			go func() { defer wg.Done(); shape(cl, sv, &l.up) }()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, s := range socks {
			_ = s.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return l
}

// shape copies src to dst through one direction of the emulated link until either side
// fails, counting the bytes handed to dst.
func shape(src, dst net.Conn, delivered *atomic.Int64) {
	lk := linkemu.New(linkemu.Config{BitsPerSecond: linkRate, Delay: linkDelay})
	out := make(chan struct{})
	go func() {
		defer close(out)
		for {
			msg, err := lk.Read()
			if err != nil {
				return
			}
			if _, err := dst.Write(msg); err != nil {
				_ = src.Close()
				return
			}
			delivered.Add(int64(len(msg)))
		}
	}()
	buf := make([]byte, readChunk)
	var prev <-chan struct{}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			done := lk.Write(buf[:n]) // Write copies buf
			if prev != nil {
				<-prev
			}
			prev = done
		}
		if err != nil {
			break
		}
	}
	lk.Close()
	_ = dst.Close()
	<-out
}

// dialThrough opens the device's one connection through the link.
func dialThrough(t *testing.T, rig *harness.Rig, d *harness.Device, l *link) *client.Client {
	t.Helper()
	cfg := client.Config{
		URL: "ws://" + l.ln.Addr().String(), Static: d.Key, ServerStatic: rig.Server.NoisePublic(),
		ServerID: rig.Server.ID(), DeviceID: d.DeviceID, AppVersion: "1.0.0", Logger: rig.Logs.Logger(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	c, err := client.Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial through the emulated link: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type echo struct {
	n  int
	at time.Time
}

var marker = []byte("ok:e")

// readEchoes reads the terminal channel and reports every "ok:e<6 digits>" answer with
// the time its bytes arrived. Nothing it reads is logged.
func readEchoes(ctx context.Context, ch *client.Channel) <-chan echo {
	out := make(chan echo, 4*(samples+idleProbes))
	go func() {
		defer close(out)
		var buf []byte
		for {
			p, err := ch.Read(ctx)
			if err != nil {
				return
			}
			at := time.Now()
			buf = append(buf, p...)
			for {
				i := bytes.Index(buf, marker)
				if i < 0 {
					buf = buf[max(0, len(buf)-len(marker)+1):] // keep a marker split across reads
					break
				}
				end := i + len(marker) + 6
				if len(buf) < end {
					buf = buf[i:]
					break
				}
				if n, err := strconv.Atoi(string(buf[i+len(marker) : end])); err == nil {
					select {
					case out <- echo{n, at}:
					default:
					}
				}
				buf = buf[end:]
			}
		}
	}()
	return out
}

// probe writes sample n to the terminal and returns the time until its answer arrived.
func probe(t *testing.T, ctx context.Context, term *client.Channel, echoes <-chan echo, n int) time.Duration {
	t.Helper()
	start := time.Now()
	if err := term.Write(ctx, sampleLine(n)); err != nil {
		t.Fatalf("terminal write of sample %d: %v", n, err)
	}
	deadline := time.NewTimer(harness.Wait)
	defer deadline.Stop()
	for {
		select {
		case e, ok := <-echoes:
			if !ok {
				t.Fatalf("the terminal channel ended while waiting for sample %d", n)
			}
			if e.n == n {
				return e.at.Sub(start)
			}
		case <-deadline.C:
			t.Fatalf("sample %d: no answer within %v", n, harness.Wait)
		}
	}
}

// download is the state of the download channel's reader. Fields other than done and
// progress are read only after finished is closed.
type download struct {
	warm, finished chan struct{}
	done           atomic.Bool
	progress       int64 // atomic
	n              int64
	sum            [32]byte
	err            error
	first, last    time.Time
	wireFirst      int64 // link downlink counter at the first and the last download byte
	wireLast       int64
}

func startDownload(ctx context.Context, ch *client.Channel, l *link) *download {
	d := &download{warm: make(chan struct{}), finished: make(chan struct{})}
	go func() {
		defer close(d.finished)
		h := sha256.New()
		for {
			p, err := ch.Read(ctx)
			if err != nil {
				d.err = err
				break
			}
			now := time.Now()
			if d.n == 0 {
				d.first, d.wireFirst = now, l.down.Load()
			}
			h.Write(p)
			before := d.n
			d.n += int64(len(p))
			atomic.StoreInt64(&d.progress, d.n)
			d.last, d.wireLast = now, l.down.Load()
			if before < warmup && d.n >= warmup {
				close(d.warm)
			}
		}
		d.sum = [32]byte(h.Sum(nil))
		d.done.Store(true)
	}()
	return d
}

// writeFile writes fileSize seeded pseudo-random bytes to p with bounded memory and
// returns their SHA-256.
func writeFile(t *testing.T, p string) [32]byte {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	var seed [32]byte
	seed[0] = 0x65
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(f, h), rand.NewChaCha8(seed), fileSize); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return [32]byte(h.Sum(nil))
}

// module returns the one module registered at order.
func module(t *testing.T, order int) daemon.Module {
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

func call(t *testing.T, c *client.Client, method string, params any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	if err != nil {
		var ce *client.CallError
		if errors.As(err, &ce) {
			t.Fatalf("%s: %v (code %q)", method, err, ce.DataCode)
		}
		t.Fatalf("%s: %v", method, err)
	}
	return raw
}

func decode(t *testing.T, what string, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s result: %v", what, err)
	}
}
