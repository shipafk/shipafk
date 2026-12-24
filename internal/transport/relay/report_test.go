package relay

// F-29: relay.usage on the control socket and the reports to the control plane, against a
// fake control plane over TLS on loopback and a fake clock.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

const m32s12Token = "m32s12-relay-token-0123456789abcdef"

// m32s12Control keeps the totals by month and server and counts a batch id once, as
// contract of POST /v1/relay/usage says.
type m32s12Control struct {
	hs *httptest.Server

	mu        sync.Mutex
	seen      map[string]bool
	totals    map[string]int64 // by month, a space and the server id
	allowance int64
	lose      int // requests that are counted but not answered
	status    int // when set, answered without counting
	auth      []string
	batches   []usageBatch
}

func newM32s12Control(t *testing.T) *m32s12Control {
	t.Helper()
	c := &m32s12Control{seen: map[string]bool{}, totals: map[string]int64{}, allowance: 1 << 40}
	c.hs = httptest.NewTLSServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.hs.Close)
	return c
}

func (c *m32s12Control) serve(w http.ResponseWriter, r *http.Request) {
	var b usageBatch
	if r.Method != http.MethodPost || r.URL.Path != "/v1/relay/usage" || json.NewDecoder(r.Body).Decode(&b) != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = append(c.auth, r.Header.Get("Authorization"))
	c.batches = append(c.batches, b)
	if c.status != 0 {
		w.WriteHeader(c.status)
		_, _ = w.Write([]byte(r.Header.Get("Authorization"))) // a relay must not log this
		return
	}
	var out []map[string]any
	for _, s := range b.Servers {
		key := b.Month + " " + s.ServerID
		if !c.seen[b.ID] {
			c.totals[key] += s.Bytes
		}
		out = append(out, map[string]any{"server_id": s.ServerID, "used": c.totals[key], "allowance": c.allowance})
	}
	c.seen[b.ID] = true
	if c.lose > 0 {
		c.lose--
		panic(http.ErrAbortHandler)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"servers": out})
}

func (c *m32s12Control) requests() []usageBatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.batches)
}

func (c *m32s12Control) set(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

func m32s12Reporter(t *testing.T, c *m32s12Control, clk clock.Clock, log *slog.Logger) *Reporter {
	t.Helper()
	r, err := NewReporter(ReporterConfig{ControlURL: c.hs.URL, Token: m32s12Token, Clock: clk, Logger: log, Client: c.hs.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// m32s12Run runs r until the test ends and returns once its ticker is armed.
func m32s12Run(t *testing.T, r *Reporter, clk *clock.Fake) {
	t.Helper()
	armed := clk.Pending()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "the reporter's ticker", func() bool { return clk.Pending() > armed })
}

// m32s12Step moves the clock a second at a time until cond holds.
func m32s12Step(t *testing.T, clk *clock.Fake, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		clk.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
}

func m32s12Clock() *clock.Fake { return clock.NewFake(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) }

// usageMsg reads one relay.usage and checks that it has no other member than these.
func (p *peer) usageMsg(t *testing.T, used float64, allowance float64) {
	t.Helper()
	m := p.text(t)
	want := map[string]any{"event": "usage", "used": used}
	if allowance > 0 {
		want["allowance"] = allowance
	}
	if fmt.Sprint(m) != fmt.Sprint(want) {
		t.Fatalf("%s: got %v, want %v", p.name, m, want)
	}
}

func TestF29_aRelayWithoutAnAllowanceSendsNoAllowance(t *testing.T) {
	for name, lim := range map[string]Limits{
		"no allowance": {ThrottleKbps: 100},
		"no throttle":  {AllowanceBytes: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLimitEnv(t, lim)
			e.control(t, newKey(t)).usageMsg(t, 0, 0)
		})
	}
}

func TestF29_usageIsSentAtOnceWhenTheAllowanceIsCrossed(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: 1000, ThrottleKbps: 1000})
	k := newKey(t)
	ctl := e.control(t, k)
	ctl.usageMsg(t, 0, 1000)
	app, daemon := e.pipe(t, ctl, k)
	app.send(t, websocket.MessageBinary, make([]byte, 600))
	daemon.next(t)
	ctl.quiet(t, 100*time.Millisecond)
	app.send(t, websocket.MessageBinary, make([]byte, 600))
	daemon.next(t)
	ctl.usageMsg(t, 1200, 1000) // the clock has not moved
}

func TestF29_aChangedNumberIsSentAtMostEveryFiveMinutes(t *testing.T) {
	e := newLimitEnv(t, Limits{})
	k := newKey(t)
	ctl := e.control(t, k)
	ctl.usageMsg(t, 0, 0)
	app, daemon := e.pipe(t, ctl, k)
	app.send(t, websocket.MessageBinary, make([]byte, 300))
	daemon.next(t)
	e.clk.Advance(4 * time.Minute)
	ctl.quiet(t, 100*time.Millisecond)
	e.clk.Advance(time.Minute)
	ctl.usageMsg(t, 300, 0)
	e.clk.Advance(5 * time.Minute) // nothing changed
	ctl.quiet(t, 100*time.Millisecond)
}

func TestF29_aLostAnswerDoesNotCountTwice(t *testing.T) {
	cp, clk := newM32s12Control(t), m32s12Clock()
	cp.set(func() { cp.lose = 1 })
	r := m32s12Reporter(t, cp, clk, slog.New(slog.DiscardHandler))
	m32s12Run(t, r, clk)
	r.Add("srv_a", clk.Now(), 1000)
	m32s12Step(t, clk, "the first report", func() bool { return len(cp.requests()) == 1 })
	r.Add("srv_a", clk.Now(), 500) // counting goes on meanwhile
	if n := r.Total("srv_a", clk.Now()); n != 1500 {
		t.Fatalf("total without an answer = %d, want 1500", n)
	}
	m32s12Step(t, clk, "the retry and the next batch", func() bool { return len(cp.requests()) >= 3 })
	got := cp.requests()
	if got[1].ID != got[0].ID || len(got[1].Servers) != 1 || got[1].Servers[0].Bytes != 1000 {
		t.Errorf("retry = %+v, want the first batch %+v again", got[1], got[0])
	}
	if got[2].ID == got[0].ID || len(got[2].Servers) != 1 || got[2].Servers[0].Bytes != 500 {
		t.Errorf("next batch = %+v, want a new id with 500 bytes", got[2])
	}
	if got[0].Month != "2026-12" {
		t.Errorf("month = %q", got[0].Month)
	}
	time.Sleep(100 * time.Millisecond)
	if n := r.Total("srv_a", clk.Now()); n != 1500 {
		t.Errorf("total = %d, want 1500", n)
	}
	cp.set(func() {
		if n := cp.totals["2026-12 srv_a"]; n != 1500 {
			t.Errorf("control plane total = %d, want 1500", n)
		}
		for _, a := range cp.auth {
			if a != "Bearer "+m32s12Token {
				t.Error("a report without the bearer token")
			}
		}
	})
}

func TestF29_aServerThatConnectsIsAskedAboutWithinASecond(t *testing.T) {
	cp, clk := newM32s12Control(t), m32s12Clock()
	r := m32s12Reporter(t, cp, clk, slog.New(slog.DiscardHandler))
	m32s12Run(t, r, clk)
	k := newKey(t)
	srv := New(Config{Clock: clk, Logger: slog.New(slog.DiscardHandler), Limits: Limits{Usage: r, Allowance: r.Allowance}})
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	e := &env{ws: "ws" + strings.TrimPrefix(hs.URL, "http"), clk: clk}
	e.control(t, k)
	clk.Advance(time.Second)
	eventually(t, "the report", func() bool { return len(cp.requests()) == 1 })
	s := cp.requests()[0].Servers
	if len(s) != 1 || s[0].ServerID != k.id || s[0].Bytes != 0 {
		t.Errorf("servers = %+v, want %s with 0 bytes", s, k.id)
	}
}

func TestF29_anAnswerWithAnotherAllowanceChangesTheThrottle(t *testing.T) {
	cp, clk := newM32s12Control(t), m32s12Clock()
	r := m32s12Reporter(t, cp, clk, slog.New(slog.DiscardHandler))
	m32s12Run(t, r, clk)
	srv := New(Config{Clock: clk, Logger: slog.New(slog.DiscardHandler),
		Limits: Limits{AllowanceBytes: 1000, ThrottleKbps: 8, Usage: r, Allowance: r.Allowance}})
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	e := &lenv{env: &env{ws: "ws" + strings.TrimPrefix(hs.URL, "http"), clk: clk}, srv: srv}
	k := newKey(t)
	r.Add(k.id, clk.Now(), 5000) // over the relay's own allowance
	ctl := e.control(t, k)
	allowed := func(want int64) func() bool {
		return func() bool { a, ok := r.Allowance(k.id); return ok && a == want }
	}
	m32s12Step(t, clk, "the first answer", allowed(1<<40))
	if _, _, throttled := e.pipeAs(t, ctl, k, "192.0.2.1"); throttled {
		t.Fatal("throttled although the control plane allows more")
	}
	cp.set(func() { cp.allowance = 100 })
	r.Add(k.id, clk.Now(), 1)
	m32s12Step(t, clk, "the second answer", allowed(100))
	if _, _, throttled := e.pipeAs(t, ctl, k, "192.0.2.2"); !throttled {
		t.Fatal("not throttled although the control plane allows less")
	}
}

func TestF29_theTokenIsInNoLogOrError(t *testing.T) {
	sec := testkit.NewSecrets()
	sec.Add(t, "relay token", m32s12Token)
	logs := sec.NewCapture()
	cp, clk := newM32s12Control(t), m32s12Clock()
	cp.set(func() { cp.status = http.StatusUnauthorized })
	r := m32s12Reporter(t, cp, clk, logs.Logger())
	m32s12Run(t, r, clk)
	r.Add("srv_a", clk.Now(), 10)
	m32s12Step(t, clk, "a refused report", func() bool { return len(cp.requests()) >= 1 })
	cp.set(func() { cp.status, cp.lose = 0, 1 })
	m32s12Step(t, clk, "a lost answer", func() bool { return len(cp.requests()) >= 2 })
	cp.hs.Close()
	for range 70 { // and no control plane at all
		clk.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	logs.AssertNoSecrets(t)

	for _, bad := range []string{"http://control.example.invalid", "https://u:" + m32s12Token + "@control.example.invalid",
		"https://control.example.invalid?t=" + m32s12Token, "https://%zz" + m32s12Token} {
		_, err := NewReporter(ReporterConfig{ControlURL: bad, Token: m32s12Token})
		if err == nil {
			t.Error("a bad control URL was accepted")
			continue
		}
		sec.AssertAbsent(t, "error", []byte(err.Error()))
	}
}

func TestF29_withNeitherSettingThereIsNoReporter(t *testing.T) {
	r, err := reportingFor("", "", clock.Real{}, slog.New(slog.DiscardHandler))
	if r != nil || err != nil {
		t.Fatalf("reportingFor with neither = %v, %v, want none", r, err)
	}
	for _, c := range [][2]string{{"https://control.example.invalid", ""}, {"", m32s12Token}} {
		if _, err := reportingFor(c[0], c[1], clock.Real{}, slog.New(slog.DiscardHandler)); err == nil {
			t.Error("one setting without the other was accepted")
		}
	}
}

func TestF29_aBatchBelongsToOneMonth(t *testing.T) {
	cp := newM32s12Control(t)
	clk := clock.NewFake(time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC))
	r := m32s12Reporter(t, cp, clk, slog.New(slog.DiscardHandler))
	r.Add("srv_a", clk.Now(), 100)
	clk.Advance(2 * time.Minute)
	if n := r.Total("srv_a", clk.Now()); n != 0 {
		t.Fatalf("total in the new month = %d, want 0", n)
	}
	r.Add("srv_a", clk.Now(), 7)
	m32s12Run(t, r, clk)
	m32s12Step(t, clk, "both batches", func() bool { return len(cp.requests()) == 2 })
	got := cp.requests()
	for i, want := range []struct {
		month string
		bytes int64
	}{{"2026-12", 100}, {"2027-01", 7}} {
		if got[i].Month != want.month || len(got[i].Servers) != 1 || got[i].Servers[0].Bytes != want.bytes {
			t.Errorf("batch %d = %+v, want %s with %d bytes", i, got[i], want.month, want.bytes)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := r.Total("srv_a", clk.Now()); n != 7 {
		t.Errorf("total = %d, want 7", n)
	}
}

func TestF29_aBatchHoldsAtMost500Servers(t *testing.T) {
	cp, clk := newM32s12Control(t), m32s12Clock()
	r := m32s12Reporter(t, cp, clk, slog.New(slog.DiscardHandler))
	for i := range 1200 {
		r.Add(fmt.Sprintf("srv_%04d", i), clk.Now(), 1)
	}
	m32s12Run(t, r, clk)
	m32s12Step(t, clk, "three batches", func() bool { return len(cp.requests()) == 3 })
	seen, ids := map[string]bool{}, map[string]bool{}
	for _, b := range cp.requests() {
		if len(b.Servers) > 500 {
			t.Errorf("a batch with %d servers", len(b.Servers))
		}
		ids[b.ID] = true
		for _, s := range b.Servers {
			seen[s.ServerID] = true
		}
	}
	if len(seen) != 1200 || len(ids) != 3 {
		t.Errorf("%d servers in %d batches, want 1200 in 3", len(seen), len(ids))
	}
}
