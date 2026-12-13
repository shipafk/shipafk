package client_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// S47 (F-03 AC3, RELAY-MULTI): the client tries the relays in pairing order, one attempt per
// endpoint per connect; a blackholed relay costs one bounded attempt inside the 10 s budget;
// a relay that just failed goes last on the next connects (in-memory, short), and is never
// dropped from the list.

const (
	relayA = "wss://relay-a.example.invalid"
	relayB = "wss://relay-b.example.invalid"
)

// urlDialer acts per endpoint URL and records every attempt with its injected-clock time.
type urlDialer struct {
	clk    clock.Clock
	target string

	mu    sync.Mutex
	modes map[string]dialMode
	urls  []string
	at    []time.Time
}

func newURLDialer(t *testing.T, clk clock.Clock) *urlDialer {
	t.Helper()
	return &urlDialer{clk: clk, modes: map[string]dialMode{},
		target: newRawServer(t, func(c *websocket.Conn) { _, _, _ = c.Read(t.Context()) })}
}

func (d *urlDialer) set(url string, m dialMode) {
	d.mu.Lock()
	d.modes[url] = m
	d.mu.Unlock()
}

func (d *urlDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	d.mu.Lock()
	d.urls = append(d.urls, url)
	d.at = append(d.at, d.clk.Now())
	m := d.modes[url]
	d.mu.Unlock()
	switch m {
	case dialFail:
		return nil, 0, errors.New("fake dial refused")
	case dialHang:
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	s, err := conn.Dial(ctx, d.target, nil)
	if err != nil {
		return nil, 0, err
	}
	return s, conn.LinkRelay, nil
}

func (d *urlDialer) calls() ([]string, []time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.urls), slices.Clone(d.at)
}

func twoRelays(t *testing.T) (a, b string, eps []client.Endpoint) {
	t.Helper()
	eps = mustEndpoints(t, "", relayA, relayB)
	if len(eps) != 2 {
		t.Fatalf("Endpoints = %d entries, want 2", len(eps))
	}
	return eps[0].URL, eps[1].URL, eps
}

func TestF03_A3_relaysTriedInPairingOrder(t *testing.T) {
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	a, _, eps := twoRelays(t)
	d := newURLDialer(t, fc)
	p, _ := newPolicy(eps, fc, nil, d, nil)
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("Dial = link %v, %v; want the relay", out.link, out.err)
	}
	if got, _ := d.calls(); !slices.Equal(got, []string{a}) {
		t.Errorf("attempts = %q, want only the first relay of the pairing order %q", got, a)
	}
}

func TestF03_A3_deadRelaySkippedAndRememberedNextConnectStartsWithLive(t *testing.T) {
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	a, b, eps := twoRelays(t)
	d := newURLDialer(t, fc)
	d.set(a, dialFail)
	p, _ := newPolicy(eps, fc, nil, d, nil)

	if out := dialNow(t, p); out.err != nil {
		t.Fatalf("first Dial with relay A dead: %v, want relay B", out.err)
	}
	if got, _ := d.calls(); !slices.Equal(got, []string{a, b}) {
		t.Fatalf("first connect attempts = %q, want [A B]", got)
	}
	if out := dialNow(t, p); out.err != nil {
		t.Fatalf("second Dial: %v", out.err)
	}
	if got, _ := d.calls(); !slices.Equal(got, []string{a, b, b}) {
		t.Errorf("second connect attempts = %q, want it to start with the live relay B and not retry A", got[2:])
	}

	// The memory is short: once it has passed, the pairing order holds again.
	d.set(a, dialOK)
	fc.Advance(10 * time.Minute)
	if out := dialNow(t, p); out.err != nil {
		t.Fatalf("third Dial: %v", out.err)
	}
	if got, _ := d.calls(); len(got) != 4 || got[3] != a {
		t.Errorf("after 10 minutes the attempts were %q, want relay A first again", got[3:])
	}
}

func TestF03_A3_rememberedFailureNeverExcludesRelay(t *testing.T) {
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	a, b, eps := twoRelays(t)
	d := newURLDialer(t, fc)
	d.set(a, dialFail)
	p, _ := newPolicy(eps, fc, nil, d, nil)
	if out := dialNow(t, p); out.err != nil {
		t.Fatalf("first Dial: %v", out.err)
	}
	d.set(a, dialOK)
	d.set(b, dialFail)
	if out := dialNow(t, p); out.err != nil {
		t.Fatalf("second Dial with B now dead and A back: %v, want relay A", out.err)
	}
	if got, _ := d.calls(); !slices.Equal(got, []string{a, b, b, a}) {
		t.Errorf("attempts = %q, want [A B] then [B A]: a remembered failure goes last, never away", got)
	}
}

func TestF03_A3_allRelaysDownOneAttemptEachNoStorm(t *testing.T) {
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	a, b, eps := twoRelays(t)
	d := newURLDialer(t, fc)
	d.set(a, dialFail)
	d.set(b, dialFail)
	p, _ := newPolicy(eps, fc, nil, d, nil)
	for i := range 2 {
		if out := dialNow(t, p); out.err == nil {
			t.Fatalf("Dial %d with every relay down: nil error", i+1)
		}
	}
	got, _ := d.calls()
	if len(got) != 4 || slices.Index(got[:2], a) < 0 || slices.Index(got[:2], b) < 0 ||
		slices.Index(got[2:], a) < 0 || slices.Index(got[2:], b) < 0 {
		t.Errorf("attempts = %q, want exactly one per relay per connect", got)
	}
}

func TestF03_A3_blackholedRelayAttemptBoundedInsideBudget(t *testing.T) {
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	a, b, eps := twoRelays(t)
	d := newURLDialer(t, fc)
	d.set(a, dialHang)
	p, _ := newPolicy(eps, fc, nil, d, nil)
	start := fc.Now()
	ch := dialAsync(t, p)

	const budget = 10 * time.Second // F-03 AC3
	reachedB := func() bool { got, _ := d.calls(); return slices.Contains(got, b) }
	time.Sleep(20 * time.Millisecond)
	for passed := time.Duration(0); passed < budget && !reachedB(); passed += 100 * time.Millisecond {
		fc.Advance(100 * time.Millisecond)
		time.Sleep(3 * time.Millisecond)
	}
	got, at := d.calls()
	i := slices.Index(got, b)
	if i < 0 {
		t.Fatalf("relay B never tried within %v of fake time while A was blackholed (attempts %q)", budget, got)
	}
	if took := at[i].Sub(start); took >= budget {
		t.Errorf("relay B tried %v after the connect began, want under %v", took, budget)
	}
	select {
	case out := <-ch:
		keep(t, out)
		if out.err != nil {
			t.Fatalf("Dial = %v, want relay B", out.err)
		}
	case <-time.After(wait):
		t.Fatal("Dial did not return after relay B answered")
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(u string) bool { return u != a })); n != 1 {
		t.Errorf("relay A attempted %d times in one connect, want 1", n)
	}
}
