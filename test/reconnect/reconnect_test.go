//go:build integration

package reconnect_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/test/harness"
)

// F-02 AC3: given the connection drops, when the network returns, then the app reconnects,
// re-attaches terminals with replay and resumes event streams from the last seq within 3 s
// p95, with no duplicated or missing events.
//
// The S60 harness runs the real daemon with a paired owner; a real terminal (a PTY child
// printing a numbered line every 20 ms) and the synthetic seq stream of synth_test.go run
// behind it; the Go reference client (S21) is dropped at least 20 times by closing the
// daemon side of the device's connection. After each drop the client redials, handshakes,
// calls terminal.attach with replay and reads replay then live bytes, and resumes the
// stream with session.events after_seq = last seq. Timers are real: per drop the time from
// the drop to the first live terminal byte, and to the resumed stream flowing again, are
// measured; the p95 of each over all drops must be under 3 s.
const (
	drops    = 20 // at least 20 samples for a p95
	p95Limit = 3 * time.Second
	liveRows = 5 // numbered lines read past the replay before the next drop
)

func TestF02_A3_reconnectReplayRealTerminalWithin3sP95(t *testing.T) {
	runReconnect(t, false)
}

// Over the relay the daemon listens on no port (harness.Relay) and the client dials the
// relay pipe. The relay caps connection attempts at 20 a minute per client address and
// server_id and the harness relay has no option to raise or reroute that, so every attempt
// of the client goes through a pacer that waits, before a drop and outside the measured
// time, until the relay's window has room; the samples are spread, not shrunk.
func TestF02_A3_reconnectReplayRealTerminalWithin3sP95OverRelay(t *testing.T) {
	runReconnect(t, true)
}

func runReconnect(t *testing.T, viaRelay bool) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", exe) // the daemon's default shell is this binary, which TestMain turns into the child
	t.Setenv(childEnv, "lines")

	src := &synth{}
	rig := harness.Start(t, harness.Options{Modules: []daemon.Module{terminalModule(t), src.Module()}})
	var pace *pacer
	if viaRelay {
		pace = &pacer{}
		pace.seed(pairingAttempts) // the harness's own attempts while pairing, counted before they happen
		rig.Relay(t)
	}
	owner := rig.PairOwner(t)
	c := connect(t, rig, owner, pace)
	_ = owner.Client.Close() // one connection per device from here: the drops hit exactly c

	project := ids().ULID()
	if _, err := rig.DB.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		project, "proj", "proj", t.TempDir(), "main", time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := rig.DB.Exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, synthSession, project, owner.MemberID, "synthetic", "synthetic", "working", t.TempDir(), 1,
		time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	reg, ok := daemon.Lookup[*conn.Registry](rig.Deps)
	if !ok {
		t.Fatal("the daemon provides no connection registry")
	}

	f := newFeed(c)
	src.Start()
	var open struct {
		TerminalID string `json:"terminal_id"`
	}
	decode(t, "terminal.open", call(t, c, "terminal.open",
		map[string]any{"project_id": project, "root": "main", "shell": nil, "cols": 80, "rows": 24}), &open)
	tid := open.TerminalID

	var (
		pid         int
		prevMax     int
		liveSamples []time.Duration
		feedSamples []time.Duration
		old         *attachment
	)
	for i := 0; i <= drops; i++ { // pass 0 is the first connection; passes 1..drops follow a drop
		var tDrop time.Time
		if i > 0 {
			f.applyLive() // what the old connection delivered before the drop is applied first
			if pace != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 2*relayWindow)
				err := pace.room(ctx)
				cancel()
				if err != nil {
					t.Fatalf("drop %d: waiting for room in the relay's attempt window: %v", i, err)
				}
			}
			tDrop = time.Now()
			reg.CloseDevice(owner.DeviceID) // the daemon drops the connection: the network went away
			ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
			err := c.Redial(ctx)
			cancel()
			if err != nil {
				t.Fatalf("drop %d: Redial: %v", i, err)
			}
			endsWithin(t, old, i) // the dropped attachment really ended
		}
		att := attachTerminal(t, c, tid)
		att.readLive(t)
		pageLast := f.resume(t, c)
		tFeed := f.waitLiveBeyond(t, pageLast, tDrop)
		att.readLines(t, liveRows)
		f.applyLive()
		prevMax = att.verify(t, &pid, prevMax)
		if pid == os.Getpid() {
			t.Fatal("the terminal's process is the test process")
		}
		if i > 0 {
			liveSamples = append(liveSamples, att.firstLive.Sub(tDrop))
			feedSamples = append(feedSamples, tFeed.Sub(tDrop))
		}
		old = att
	}

	src.Stop()
	f.resume(t, c) // the events emitted after the last pass
	f.applyLive()
	f.checkStream(t, src.Head())
	if f.pageNew == 0 {
		t.Errorf("the resume page never supplied an event: no event was missed while the connection was down, so the resume was not exercised")
	}
	if len(liveSamples) < 20 {
		t.Fatalf("%d drop samples, want at least 20", len(liveSamples))
	}
	pl, pf := p95(liveSamples), p95(feedSamples)
	t.Logf("%d drops (relay %v): p95 to first live terminal byte %v, p95 to resumed event stream %v; %d events, %d lines",
		len(liveSamples), viaRelay, pl, pf, src.Head(), prevMax)
	if pl >= p95Limit {
		t.Errorf("p95 from drop to first live terminal byte is %v, want under %v", pl, p95Limit)
	}
	if pf >= p95Limit {
		t.Errorf("p95 from drop to resumed event stream is %v, want under %v", pf, p95Limit)
	}
}

func ids() *id.Generator { return id.NewGenerator(time.Now) }

// endsWithin checks that the attachment of the dropped connection ended: its channel
// returns an error (after any bytes it still held) within harness.Wait.
func endsWithin(t *testing.T, a *attachment, drop int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	for {
		if _, err := a.ch.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("drop %d: the dropped terminal attachment did not end within %v", drop, harness.Wait)
			}
			return
		}
	}
}

// connect opens the owner's device connection that the test redials: the harness's own
// Dial on the loopback listener, or, in relay mode, the relay pipe through pace.
func connect(t *testing.T, rig *harness.Rig, dev *harness.Device, pace *pacer) *client.Client {
	t.Helper()
	if pace == nil {
		return rig.Dial(t, dev)
	}
	cfg := client.Config{
		URL: rig.RelayURL + "/v1/client/" + rig.Server.ID(), Static: dev.Key, ServerStatic: rig.Server.NoisePublic(),
		ServerID: rig.Server.ID(), DeviceID: dev.DeviceID, AppVersion: "1.0.0", Dialer: pace, Logger: rig.Logs.Logger(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	c, err := client.Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial through the relay: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// The relay's attempt limit (relay/limits.go): 20 a minute per address and server_id.
const (
	relayWindow     = 62 * time.Second // the 60 s window plus a margin
	relayBudget     = 18               // the limit less two, for a retried redial
	pairingAttempts = 6                // generous count of the harness's attempts while pairing through the relay
)

// pacer is the client's Dialer in relay mode: it counts every attempt and room waits until
// one more drop and redial fit in the relay's window.
type pacer struct {
	mu sync.Mutex
	at []time.Time
}

func (p *pacer) seed(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for range n {
		p.at = append(p.at, time.Now())
	}
}

func (p *pacer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	p.mu.Lock()
	p.at = append(p.at, time.Now())
	p.mu.Unlock()
	return client.RelayDialer{}.Dial(ctx, url)
}

// room blocks, on a timer with ctx as the deadline, until fewer than relayBudget attempts
// lie in the last relayWindow.
func (p *pacer) room(ctx context.Context) error {
	for {
		p.mu.Lock()
		now := time.Now()
		p.at = slices.DeleteFunc(p.at, func(a time.Time) bool { return now.Sub(a) >= relayWindow })
		var wait time.Duration
		if n := len(p.at); n >= relayBudget {
			wait = p.at[n-relayBudget].Add(relayWindow).Sub(now)
		}
		p.mu.Unlock()
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// p95 is the nearest-rank 95th percentile.
func p95(d []time.Duration) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[(len(s)*95+99)/100-1]
}

// The assertions above are exact; these cases prove the helpers reject what they must.
func TestF02_A3_assertionsRejectDuplicateGapAndReorder(t *testing.T) {
	for name, nums := range map[string][]int{"duplicate": {1, 2, 2, 3}, "gap": {1, 2, 4}, "reorder": {2, 1, 3}, "not from 1": {2, 3}} {
		if contiguousLines(nums) == nil {
			t.Errorf("contiguousLines accepted a %s", name)
		}
	}
	for name, seqs := range map[string][]int64{"duplicate": {1, 2, 2, 3}, "gap": {1, 3}, "reorder": {2, 1}} {
		if contiguousFrom1(seqs) == nil {
			t.Errorf("contiguousFrom1 accepted a %s", name)
		}
	}
	if contiguousLines([]int{1, 2, 3}) != nil || contiguousFrom1([]int64{1, 2, 3}) != nil {
		t.Error("a contiguous run was rejected")
	}
	if _, nums, err := scanLines([]byte("pid=7\r\nL000001\r\nL000002\r\nL0000")); err != nil || len(nums) != 2 {
		t.Errorf("scanLines on a stream ending mid-line: %v lines, err %v, want 2 lines and the partial one ignored", len(nums), err)
	}
	var samples []time.Duration
	for i := 1; i <= 20; i++ {
		samples = append(samples, time.Duration(i)*time.Second)
	}
	if got := p95(samples); got != 19*time.Second {
		t.Errorf("p95 of 1..20 s is %v, want 19s (nearest rank)", got)
	}
}
