package relay

// Test harness for the relay limits (F-03 AC5 and the 20 per minute edge case, S43). Builds
// on helpers_test.go: the same fake clock and captured logger, plus Limits injected into the
// Server, a trusted client-IP header, and helpers to measure delivered bytes against fake
// time. Rates are measured in fake time; the only real-time waits are short pauses that let
// the loopback sockets and the relay goroutines run.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

const (
	codeRateLimited = websocket.StatusCode(4429) // PROTOCOL.md 10.2
	codeFairUse     = websocket.StatusCode(4403) // reserved, never sent (RELAY-FAIRUSE)
	ipHeader        = "Fly-Client-IP"            // the trusted header the tests configure
)

// lenv is an env whose Server has Limits and is reachable for its accessors.
type lenv struct {
	*env
	srv *Server
}

func newLimitEnv(t *testing.T, lim Limits) *lenv {
	t.Helper()
	sec := testkit.NewSecrets()
	capt := sec.NewCapture()
	clk := clock.NewFake(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	srv := New(Config{Clock: clk, Logger: capt.Logger(), Limits: lim})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { capt.AssertNoSecrets(t) })
	return &lenv{
		env: &env{ws: "ws" + strings.TrimPrefix(ts.URL, "http"), http: ts.URL, clk: clk, log: capt, secrets: sec},
		srv: srv,
	}
}

// dialPeerAs is dialPeer with the trusted client-IP header set to ip.
func dialPeerAs(t *testing.T, name, url, ip string) *peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	opts := &websocket.DialOptions{HTTPHeader: http.Header{ipHeader: {ip}}}
	ws, _, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		t.Fatalf("%s: dial: %v", name, err)
	}
	ws.SetReadLimit(1 << 20)
	p := &peer{name: name, ws: ws, msgs: make(chan msg, 256), done: make(chan struct{})}
	go p.read()
	t.Cleanup(func() { _ = ws.CloseNow(); <-p.done })
	return p
}

// pipeAs opens an app pipe to k's server as client address ip and returns both ends once
// the app saw waiting then connected. It returns whether connected said throttled:true.
func (e *lenv) pipeAs(t *testing.T, ctl *peer, k key, ip string) (app, daemon *peer, throttled bool) {
	t.Helper()
	app = dialPeerAs(t, "app", e.ws+"/v1/client/"+k.id, ip)
	app.status(t, "waiting")
	conn := ctl.clientEvent(t)
	daemon = e.accept(t, k, conn)
	return app, daemon, connectedThrottled(t, app)
}

// connectedThrottled reads the app's connected message. "throttled" is absent or a bool;
// absent means not throttled (PROTOCOL.md 10.2); nothing else may be added.
func connectedThrottled(t *testing.T, app *peer) bool {
	t.Helper()
	st := app.text(t)
	if st["status"] != "connected" {
		t.Fatalf("app: status %v, want connected (a close with 4403 would show as a closed socket)", st["status"])
	}
	throttled := false
	for k, v := range st {
		switch k {
		case "status":
		case "throttled":
			b, ok := v.(bool)
			if !ok {
				t.Fatalf("app: throttled is %T, want a JSON boolean", v)
			}
			throttled = b
		default:
			t.Fatalf("app: unexpected connected member %q", k)
		}
	}
	return throttled
}

// refused dials the client endpoint as ip and requires 4429 with no relay message before.
func (e *lenv) refused(t *testing.T, serverID, ip string) {
	t.Helper()
	app := dialPeerAs(t, "app", e.ws+"/v1/client/"+serverID, ip)
	if code := app.closed(t); code != codeRateLimited {
		t.Fatalf("attempt over the limit: close code %d, want 4429", code)
	}
	if n := len(app.msgs); n != 0 {
		t.Fatalf("attempt over the limit received %d messages before the close", n)
	}
}

// eventually polls cond in real time until it holds or wait passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", wait, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// drain counts the binary payload bytes p receives.
func drain(p *peer) *atomic.Int64 {
	var n atomic.Int64
	go func() {
		for {
			select {
			case m := <-p.msgs:
				if m.typ == websocket.MessageBinary {
					n.Add(int64(len(m.data)))
				}
			case <-p.done:
				return
			}
		}
	}()
	return &n
}

// flood sends count binary messages of size bytes from p as fast as the relay lets it.
func flood(t *testing.T, p *peer, size, count int) {
	t.Helper()
	payload := make([]byte, size)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range count {
			if err := p.ws.Write(t.Context(), websocket.MessageBinary, payload); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = p.ws.CloseNow(); wg.Wait() })
}

// run moves fake time forward by total in steps of step, pausing briefly in real time after
// each so the relay can release what the throttle allows, and calls at with the fake time
// elapsed after each step.
func (e *env) run(step, total time.Duration, at func(elapsed time.Duration)) {
	for elapsed := step; elapsed <= total; elapsed += step {
		e.clk.Advance(step)
		time.Sleep(2 * time.Millisecond)
		if at != nil {
			at(elapsed)
		}
	}
}

// rateBetween measures the bytes per second delivered to the counters in fake time
// [from, to] while the flooders run.
func (e *env) rateBetween(step, from, to time.Duration, counters ...*atomic.Int64) float64 {
	sum := func() (n int64) {
		for _, c := range counters {
			n += c.Load()
		}
		return n
	}
	var atFrom, atTo int64
	e.run(step, to, func(elapsed time.Duration) {
		switch elapsed {
		case from:
			atFrom = sum()
		case to:
			atTo = sum()
		}
	})
	return float64(atTo-atFrom) / (to - from).Seconds()
}

// within fails unless got is within 20 percent of want.
func within(t *testing.T, what string, got, want float64) {
	t.Helper()
	if got < want*0.8 || got > want*1.2 {
		t.Fatalf("%s: %.0f bytes/s, want %.0f within 20 percent", what, got, want)
	}
}

// fakeUsage stands in for the control plane's counters (the M7 seam).
type fakeUsage struct {
	mu     sync.Mutex
	totals map[string]int64
	added  int64
	months []time.Month
}

func newFakeUsage() *fakeUsage { return &fakeUsage{totals: map[string]int64{}} }

func (f *fakeUsage) Add(serverID string, at time.Time, n int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.totals[serverID] += n
	f.added += n
	f.months = append(f.months, at.UTC().Month())
	return f.totals[serverID]
}

func (f *fakeUsage) Total(serverID string, _ time.Time) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.totals[serverID]
}

func (f *fakeUsage) addedBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.added
}
