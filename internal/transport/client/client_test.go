package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	flynn "github.com/flynn/noise"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func baseConfig(s *stubServer, url string) client.Config {
	return client.Config{
		URL: url, Static: s.device, ServerStatic: s.key.Public, ServerID: s.serverID,
		DeviceID: devID, AppVersion: "1.0.0",
		Clock: clock.NewFake(time.Unix(1765000000, 0)),
	}
}

func dial(t *testing.T, cfg client.Config) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := client.Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func call(t *testing.T, c *client.Client, method string, params any, proof json.RawMessage) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	res, err := c.Call(ctx, method, params, proof)
	if err != nil {
		t.Fatalf("Call %s: %v", method, err)
	}
	return res
}

// resumeRig is the app side of F-02 AC3: every (re)connect re-attaches the stub
// terminal with replay:true, reads the replay on the reopened channel and backfills the
// seq stream after the last contiguous seq; live session.event notifications and the
// backfill both pass through one client.Seq.
type resumeRig struct {
	srv     *stubServer
	px      *proxy
	d       *netDialer
	clk     *clock.Fake
	c       *client.Client
	resumed chan struct{}

	mu        sync.Mutex
	seq       client.Seq
	raw       map[int64]int
	delivered []int64
}

func (r *resumeRig) accept(seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.raw[seq]++
	if r.seq.Add(seq) {
		r.delivered = append(r.delivered, seq)
	}
}

func (r *resumeRig) onConnect(ctx context.Context, c *client.Client) error {
	res, err := c.Call(ctx, "terminal.attach", map[string]any{"terminal_id": termID, "cols": 80, "rows": 24, "replay": true}, nil)
	if err != nil {
		return err
	}
	var att struct {
		ReplayBytes int `json:"replay_bytes"`
	}
	if err := json.Unmarshal(res, &att); err != nil {
		return err
	}
	ch, err := c.OpenChannel(ctx, "terminal", termID)
	if err != nil {
		return err
	}
	var got []byte
	for len(got) < att.ReplayBytes {
		p, err := ch.Read(ctx)
		if err != nil {
			return err
		}
		got = append(got, p...)
	}
	if !bytes.Equal(got, r.srv.replay) {
		return errors.New("replayed terminal bytes differ")
	}
	r.mu.Lock()
	after := r.seq.Last()
	r.mu.Unlock()
	res, err = c.Call(ctx, "session.events", map[string]any{"session_id": sessID, "after_seq": after, "limit": 1000}, nil)
	if err != nil {
		return err
	}
	var back struct {
		Events []struct {
			Seq int64 `json:"seq"`
		} `json:"events"`
	}
	if err := json.Unmarshal(res, &back); err != nil {
		return err
	}
	for _, e := range back.Events {
		r.accept(e.Seq)
	}
	select {
	case r.resumed <- struct{}{}:
	default:
	}
	return nil
}

func newResumeRig(t *testing.T, log *slog.Logger) *resumeRig {
	t.Helper()
	srv := newStubServer(t)
	r := &resumeRig{srv: srv, px: newProxy(t, srv.addr), d: &netDialer{},
		clk: clock.NewFake(time.Unix(1765000000, 0)), resumed: make(chan struct{}, 1), raw: map[int64]int{}}
	cfg := baseConfig(srv, r.px.url())
	cfg.Dialer, cfg.Clock, cfg.OnConnect, cfg.Logger = r.d, r.clk, r.onConnect, log
	r.c = dial(t, cfg)
	recv(t, r.resumed, "first attach and backfill")
	go func() {
		for n := range r.c.Notifications() {
			if n.Method != "session.event" {
				continue
			}
			var p struct {
				Seq int64 `json:"seq"`
			}
			if json.Unmarshal(n.Params, &p) == nil {
				r.accept(p.Seq)
			}
		}
	}()
	return r
}

func (r *resumeRig) waitDelivered(t *testing.T, n int64) {
	t.Helper()
	eventually(t, fmt.Sprintf("seq %d delivered", n), func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return int64(len(r.delivered)) >= n
	})
}

// advance moves the injected clock by d in steps, only while the client waits on it.
func (r *resumeRig) advance(t *testing.T, d, step time.Duration) {
	t.Helper()
	start, deadline := r.clk.Now(), time.Now().Add(2*wait)
	for r.clk.Now().Sub(start) < d {
		if time.Now().After(deadline) {
			t.Fatalf("the client never waited on the injected clock while the network was down")
		}
		if r.clk.Pending() > 0 {
			r.clk.Advance(step)
		}
		time.Sleep(500 * time.Microsecond)
	}
}

// drop cuts the app side (the server side lingers), keeps the network down for outage
// on the injected clock while two events are lost, then measures network return to
// resumed: injected-clock wait until the next successful dial plus the real time of
// handshake, re-attach with replay and backfill.
func (r *resumeRig) drop(t *testing.T, outage time.Duration) time.Duration {
	t.Helper()
	before := r.d.ok.Load()
	r.d.down.Store(true)
	r.px.dropAll()
	r.srv.emit()
	r.srv.emit()
	r.advance(t, outage, 50*time.Millisecond)
	up := r.clk.Now()
	r.d.down.Store(false)
	deadline := time.Now().Add(2 * wait)
	for r.d.ok.Load() == before {
		if time.Now().After(deadline) {
			t.Fatalf("no redial after the network returned")
		}
		if r.clk.Pending() > 0 {
			r.clk.Advance(10 * time.Millisecond)
		}
		time.Sleep(500 * time.Microsecond)
	}
	waited, start := r.clk.Now().Sub(up), time.Now()
	recv(t, r.resumed, "re-attach and backfill after the redial")
	return waited + time.Since(start)
}

func runDrops(t *testing.T, rounds int) (*resumeRig, []time.Duration) {
	t.Helper()
	r := newResumeRig(t, nil)
	var took []time.Duration
	for i := range rounds {
		for range 3 {
			r.srv.emit()
		}
		r.waitDelivered(t, r.srv.headSeq())
		took = append(took, r.drop(t, time.Duration(i%8)*600*time.Millisecond))
		r.waitDelivered(t, r.srv.headSeq())
		if r.srv.live() < 2 {
			t.Fatalf("round %d: the dropped connection's server side was gone before the resume; the test needs it lingering", i)
		}
	}
	return r, took
}

func TestF02_A3_redialReattachReplayWithin3sP95(t *testing.T) {
	const rounds = 24
	r, took := runDrops(t, rounds)
	slices.Sort(took)
	p95 := took[(len(took)*95+99)/100-1]
	if p95 >= 3*time.Second {
		t.Fatalf("network return to resumed: p95 %v over %d drops, want under 3 s (all: %v)", p95, rounds, took)
	}
	r.srv.mu.Lock()
	attaches := r.srv.attaches
	r.srv.mu.Unlock()
	if attaches != rounds+1 {
		t.Fatalf("terminal.attach replay:true calls = %d, want %d (first connect plus one per redial)", attaches, rounds+1)
	}
	if got := r.srv.live(); got != rounds+1 {
		t.Fatalf("server-side connections open = %d, want %d: the redial must not wait for or close the lingering old connection", got, rounds+1)
	}
}

func TestF02_A3_syntheticSeqStreamNoGapNoDuplicate(t *testing.T) {
	r, _ := runDrops(t, 20)
	head := r.srv.headSeq()
	r.mu.Lock()
	defer r.mu.Unlock()
	got := slices.Clone(r.delivered)
	slices.Sort(got)
	for i, s := range got {
		if s != int64(i+1) {
			t.Fatalf("delivered seqs %v: want each of 1..%d exactly once", r.delivered, head)
		}
	}
	if int64(len(got)) != head {
		t.Fatalf("delivered %d events, want %d", len(got), head)
	}
	dups := 0
	for _, n := range r.raw {
		if n > 1 {
			dups++
		}
	}
	if dups == 0 {
		t.Fatalf("no seq arrived twice: the overlap of live events and backfill was not exercised")
	}
	if r.seq.Last() != head {
		t.Fatalf("Seq.Last = %d, want %d", r.seq.Last(), head)
	}
}

func TestF02_A3_seqDedupeExact(t *testing.T) {
	var s client.Seq
	steps := []struct {
		seq  int64
		want bool
		last int64
	}{
		{1, true, 1}, {2, true, 2}, {2, false, 2}, {4, true, 2}, {4, false, 2},
		{3, true, 4}, {3, false, 4}, {1, false, 4}, {0, false, 4}, {-1, false, 4}, {5, true, 5},
	}
	for i, st := range steps {
		if got := s.Add(st.seq); got != st.want {
			t.Fatalf("step %d: Add(%d) = %v, want %v", i, st.seq, got, st.want)
		}
		if got := s.Last(); got != st.last {
			t.Fatalf("step %d: Last() = %d, want %d", i, got, st.last)
		}
	}
}

func TestF02_A3_backoffWaitsOnInjectedClock(t *testing.T) {
	r := newResumeRig(t, nil)
	r.d.down.Store(true)
	r.px.dropAll()
	eventually(t, "the client waiting on the injected clock", func() bool { return r.clk.Pending() > 0 })
	time.Sleep(300 * time.Millisecond) // any immediate attempt happens now
	n := r.d.calls.Load()
	time.Sleep(300 * time.Millisecond)
	if got := r.d.calls.Load(); got != n {
		t.Fatalf("dial attempts went from %d to %d without the injected clock moving", n, got)
	}
	r.d.down.Store(false)
	deadline := time.Now().Add(2 * wait)
	for {
		select {
		case <-r.resumed:
			if r.d.calls.Load() == n {
				t.Fatalf("resumed without a new dial attempt")
			}
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no resume while the injected clock advanced")
		}
		if r.clk.Pending() > 0 {
			r.clk.Advance(50 * time.Millisecond)
		}
		time.Sleep(500 * time.Microsecond)
	}
}

func TestF02_A3_pairTokenConnectionNeverRedials(t *testing.T) {
	srv := newStubServer(t)
	px := newProxy(t, srv.addr)
	d := &netDialer{}
	clk := clock.NewFake(time.Unix(1765000000, 0))
	cfg := baseConfig(srv, px.url())
	cfg.DeviceID, cfg.PairToken, cfg.Static = "", pairToken(t), keypair(t)
	cfg.Dialer, cfg.Clock = d, clk
	c := dial(t, cfg)
	if res := call(t, c, "pair.whoami", map[string]any{}, nil); !bytes.Contains(res, []byte(`"pairing":true`)) {
		t.Fatalf("pair.whoami = %s, want a pairing connection", res)
	}
	px.dropAll()
	time.Sleep(100 * time.Millisecond)
	for range 60 {
		clk.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("dial attempts = %d after the drop, want 1: a pair-token connection never auto-redials", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := c.Redial(ctx); !errors.Is(err, client.ErrPairTokenSpent) {
		t.Fatalf("Redial on a pair-token client = %v, want ErrPairTokenSpent", err)
	}
	srv.mu.Lock()
	redeems := srv.redeems
	srv.mu.Unlock()
	if got := d.calls.Load(); got != 1 || redeems != 1 {
		t.Fatalf("dials %d, token redeems %d: want 1 and 1 (the consumed token is never replayed)", got, redeems)
	}
}

func TestF02_A3_noGoroutineOrSocketLeakOnRedialAndClose(t *testing.T) {
	srv := newStubServer(t)
	base := runtime.NumGoroutine()
	ctx, cancel := context.WithTimeout(context.Background(), 4*wait)
	defer cancel()
	c, err := client.Dial(ctx, baseConfig(srv, srv.url)) // nil Dialer: direct WebSocket dial
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	for i := range 20 {
		if err := c.Redial(ctx); err != nil {
			t.Fatalf("Redial %d: %v", i, err)
		}
		call(t, c, "echo", map[string]int{"i": i}, nil)
		eventually(t, "old sockets closed after Redial", func() bool { return srv.live() == 1 })
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eventually(t, "the last socket closed after Close", func() bool { return srv.live() == 0 })
	eventually(t, fmt.Sprintf("goroutines back to %d", base), func() bool {
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		return runtime.NumGoroutine() <= base
	})
	if _, err := c.Call(ctx, "echo", map[string]int{}, nil); err == nil {
		t.Fatalf("Call after Close succeeded")
	}
	select {
	case _, ok := <-c.Notifications():
		if ok {
			t.Fatalf("notification after Close")
		}
	case <-time.After(wait):
		t.Fatalf("Notifications channel not closed by Close")
	}
}

func TestF02_B_clientCallMatchesResponsesByID(t *testing.T) {
	srv := newStubServer(t)
	c := dial(t, baseConfig(srv, srv.url))
	held := make(chan json.RawMessage, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		res, _ := c.Call(ctx, "hold", map[string]any{}, nil)
		held <- res
	}()
	recv(t, srv.holdSeen, "hold request")
	if res := call(t, c, "echo", map[string]int{"x": 7}, nil); string(res) != `{"x":7}` {
		t.Fatalf("echo = %s while hold is pending, want {\"x\":7}", res)
	}
	close(srv.release)
	if res := recv(t, held, "hold answer"); string(res) != `{"held":true}` {
		t.Fatalf("hold = %s, want {\"held\":true}", res)
	}
}

func TestF02_B_clientCallTimeoutOnInjectedClock(t *testing.T) {
	srv := newStubServer(t)
	cfg := baseConfig(srv, srv.url)
	clk := cfg.Clock.(*clock.Fake)
	cfg.CallTimeout = 2 * time.Second
	c := dial(t, cfg)
	errc := make(chan error, 1)
	go func() {
		_, err := c.Call(context.Background(), "hold", map[string]any{}, nil)
		errc <- err
	}()
	recv(t, srv.holdSeen, "hold request")
	time.Sleep(50 * time.Millisecond)
	clk.Advance(2*time.Second - time.Millisecond)
	select {
	case err := <-errc:
		t.Fatalf("Call returned %v before the 2 s timeout passed on the injected clock", err)
	case <-time.After(100 * time.Millisecond):
	}
	clk.Advance(time.Millisecond)
	if err := recv(t, errc, "call timeout"); !errors.Is(err, client.ErrTimeout) {
		t.Fatalf("Call after its timeout = %v, want ErrTimeout", err)
	}
	close(srv.release) // the late answer must be dropped, not handed to another call
	if res := call(t, c, "echo", map[string]int{"y": 1}, nil); string(res) != `{"y":1}` {
		t.Fatalf("echo after a timed-out call = %s", res)
	}
}

func TestF02_B_clientCallKeepsParamsBytesAndProofBeside(t *testing.T) {
	srv := newStubServer(t)
	c := dial(t, baseConfig(srv, srv.url))
	params := json.RawMessage(`{"b": 2,  "a":"x"}`)
	proof := json.RawMessage(`{"nonce":"bm9uY2U","sig":"c2ln"}`)
	call(t, c, "echo", params, proof)
	call(t, c, "echo", json.RawMessage(`{"n":1}`), nil)
	srv.mu.Lock()
	reqs := slices.Clone(srv.requests)
	srv.mu.Unlock()
	var withProof, without map[string]json.RawMessage
	if len(reqs) != 2 || json.Unmarshal(reqs[0], &withProof) != nil || json.Unmarshal(reqs[1], &without) != nil {
		t.Fatalf("server saw %d requests, want 2", len(reqs))
	}
	if !bytes.Equal(withProof["params"], params) {
		t.Fatalf("params bytes changed on the wire: the proof signs the exact params text")
	}
	if !bytes.Equal(withProof["proof"], proof) {
		t.Fatalf("proof member = %s, want %s beside params", withProof["proof"], proof)
	}
	if string(withProof["jsonrpc"]) != `"2.0"` || withProof["id"] == nil || string(withProof["method"]) != `"echo"` {
		t.Fatalf("request is not a JSON-RPC 2.0 request with an id")
	}
	if _, ok := without["proof"]; ok {
		t.Fatalf("a call without proof carries a proof member")
	}
}

func TestF02_B_clientCallErrorCarriesStableCode(t *testing.T) {
	srv := newStubServer(t)
	c := dial(t, baseConfig(srv, srv.url))
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, err := c.Call(ctx, "no.such.method", map[string]any{}, nil)
	var ce *client.CallError
	if !errors.As(err, &ce) || ce.Code != -32601 || ce.DataCode != "permission_denied" {
		t.Fatalf("Call of an unknown method = %v, want CallError -32601 permission_denied", err)
	}
}

func TestF02_B_clientNotificationsInOrder(t *testing.T) {
	srv := newStubServer(t)
	c := dial(t, baseConfig(srv, srv.url))
	const n = 300
	go func() {
		for range n {
			srv.emit()
		}
	}()
	for want := int64(1); want <= n; want++ {
		note := recv(t, c.Notifications(), fmt.Sprintf("notification %d", want))
		var p struct {
			Seq int64 `json:"seq"`
		}
		if note.Method != "session.event" || json.Unmarshal(note.Params, &p) != nil || p.Seq != want {
			t.Fatalf("notification %d: method %q seq %d", want, note.Method, p.Seq)
		}
	}
}

func TestF02_B_clientRejectedHandshakeReturnsReject(t *testing.T) {
	srv := newStubServer(t)
	cfg := baseConfig(srv, srv.url)
	cfg.Static = keypair(t) // not paired
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := client.Dial(ctx, cfg)
	var rej *noise.Reject
	if !errors.As(err, &rej) || rej.Code != noise.CodeDeviceUnknown || c != nil {
		t.Fatalf("Dial with an unpaired key = %v, want *noise.Reject device_unknown and no client", err)
	}
}

// TestF02_B_clientHandshakePayloadMacos reads message 1 with a raw Noise IK responder:
// the Go client identifies as platform macos (the schema enum has no other desktop value).
func TestF02_B_clientHandshakePayloadMacos(t *testing.T) {
	srv := newStubServer(t)
	payloads := make(chan []byte, 2)
	hs := rawResponder(t, srv, payloads)
	for _, variant := range []string{"device", "pair_token"} {
		cfg := baseConfig(srv, hs)
		if variant == "pair_token" {
			cfg.DeviceID, cfg.PairToken = "", pairToken(t)
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		_, _ = client.Dial(ctx, cfg) // the raw responder never answers
		cancel()
		var p struct {
			V         int     `json:"v"`
			DeviceID  *string `json:"device_id"`
			PairToken *string `json:"pair_token"`
			App       struct {
				Platform string `json:"platform"`
				Version  string `json:"version"`
				Protocol int    `json:"protocol"`
			} `json:"app"`
		}
		if err := json.Unmarshal(recv(t, payloads, variant+" message 1"), &p); err != nil {
			t.Fatalf("%s: payload: %v", variant, err)
		}
		if p.V != 1 || p.App.Platform != "macos" || p.App.Version != "1.0.0" || p.App.Protocol != noise.ProtocolVersion {
			t.Fatalf("%s: v %d app %+v, want v 1, platform macos, version 1.0.0, protocol %d", variant, p.V, p.App, noise.ProtocolVersion)
		}
		if variant == "device" && (p.DeviceID == nil || *p.DeviceID != devID || p.PairToken != nil) {
			t.Fatalf("device variant: want device_id set and pair_token null")
		}
		if variant == "pair_token" && (p.PairToken == nil || *p.PairToken != cfg.PairToken || p.DeviceID != nil) {
			t.Fatalf("pair_token variant: want pair_token set and device_id null")
		}
	}
}

func rawResponder(t *testing.T, srv *stubServer, out chan<- []byte) string {
	t.Helper()
	h := newRawServer(t, func(c *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		_, msg1, err := c.Read(ctx)
		if err != nil {
			return
		}
		hs, err := flynn.NewHandshakeState(flynn.Config{
			CipherSuite:   flynn.NewCipherSuite(flynn.DH25519, flynn.CipherChaChaPoly, flynn.HashSHA256),
			Pattern:       flynn.HandshakeIK,
			Prologue:      []byte(brand.ProloguePrefix + srv.serverID),
			StaticKeypair: flynn.DHKey{Private: srv.key.Private, Public: srv.key.Public},
		})
		if err != nil {
			return
		}
		if p, _, _, err := hs.ReadMessage(nil, msg1); err == nil {
			select {
			case out <- p:
			default:
			}
		}
	})
	return h
}

func TestF02_B_clientNeverLogsParamsPayloadsKeysOrTokens(t *testing.T) {
	sec := testkit.NewSecrets()
	logs := sec.NewCapture()
	r := newResumeRig(t, logs.Logger())
	sec.Add(t, "device noise private key", string(r.srv.device.Private))
	secret := sec.New(t, "call param")
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	call(t, r.c, "echo", map[string]string{"v": secret}, nil)
	_, err := r.c.Call(ctx, "no.such.method", map[string]string{"v": secret}, json.RawMessage(`{"nonce":"`+secret+`"}`))
	if err == nil {
		t.Fatalf("unknown method succeeded")
	}
	sec.AssertAbsent(t, "call error", []byte(err.Error()))
	r.drop(t, 0)
	r.waitDelivered(t, r.srv.headSeq())

	tok := sec.Add(t, "pair token", pairToken(t))
	cfg := baseConfig(r.srv, r.srv.url)
	cfg.DeviceID, cfg.PairToken, cfg.Logger = "", tok, logs.Logger()
	pc := dial(t, cfg)
	call(t, pc, "pair.whoami", map[string]any{}, nil)
	_ = pc.Close()
	logs.AssertNoSecrets(t)
}
