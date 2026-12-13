package push_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S41 (F-08 push sender). Readings fixed by PLAN S41, PUSH-WIRE, PUSH-RETRY and
// PUSH-GATEWAY-SCOPE (the gateway itself is M7; pushtest is the double):
//
//   - Notify(ctx, deviceIDs, category, content) filters each device (category toggle,
//     quiet hours through push.Suppressed on the injected clock, no push_reg_id means
//     skip), seals {title, body, ids} to the device Noise key and POSTs /v1/push signed by
//     the server key; it returns as soon as the work is queued.
//   - Withdraw sends kind withdraw, collapse = the approval id, no sealed member.
//   - Retry: memory only, bounded, backoff 1 s to 60 s with jitter, drop at 10 minutes or
//     when ttl elapsed (with an slog warning), Retry-After on 429, 403 clears the device's
//     push_reg_id, other 4xx dropped; nothing blocks the caller.
//   - Delete (member.PushRegistrar) signs DELETE /v1/registrations/{id} with by=server and
//     never blocks the revoke.

const (
	sendMember = "01J00000000000000000000M0M"
	approvalID = "01J0000000000000000000000F"
	sessionID  = "550e8400-e29b-41d4-a716-446655440000"
)

var vectorEpoch = time.UnixMilli(1765000000000).UTC() // 2025-12-06 05:46:40 UTC

type sendRig struct {
	t      *testing.T
	db     *sql.DB
	clk    *clock.Fake
	gw     *pushtest.Gateway
	srv    *identity.Server
	sec    *testkit.Secrets
	logs   *testkit.Capture
	keys   map[string]*ecdh.PrivateKey // device id -> Noise private key
	nextID int
}

func newSendRig(t *testing.T) *sendRig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, sendMember); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(vectorEpoch)
	sec := testkit.NewSecrets()
	return &sendRig{t: t, db: db, clk: clk, gw: pushtest.New(t, clk), srv: srv, sec: sec, logs: sec.NewCapture(), keys: map[string]*ecdh.PrivateKey{}}
}

// addDevice seeds a device of sendMember. regID "" stores NULL; atGateway registers the
// id with the server key at the fake; settings nil keeps devices.notify at '{}'.
func (r *sendRig) addDevice(regID string, atGateway bool, settings *push.Settings) string {
	r.t.Helper()
	r.nextID++
	id := fmt.Sprintf("01J%023d", r.nextID)
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		r.t.Fatal(err)
	}
	notify := "{}"
	if settings != nil {
		b, _ := json.Marshal(settings)
		notify = string(b)
	}
	var reg any
	if regID != "" {
		reg = regID
	}
	if _, err := r.db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, push_reg_id, notify, created_at)
		VALUES (?, ?, 'phone', 'ios', ?, x'01', x'01', ?, ?, 1)`, id, sendMember, k.PublicKey().Bytes(), reg, notify); err != nil {
		r.t.Fatalf("seed device: %v", err)
	}
	r.keys[id] = k
	if atGateway {
		r.gw.Register(regID, r.srv.SignPublic())
	}
	return id
}

func regID(i int) string { return fmt.Sprintf("pr_01J%023d", i) }

func (r *sendRig) notifier(url string, mod func(*push.NotifierConfig)) *push.Notifier {
	r.t.Helper()
	cfg := push.NotifierConfig{
		DB: r.db, Server: r.srv, Clock: r.clk, Logger: r.logs.Logger(),
		GatewayURL: url, RootCAs: r.gw.RootCAs(), Jitter: mrand.New(mrand.NewPCG(41, 8)),
	}
	if mod != nil {
		mod(&cfg)
	}
	n, err := push.NewNotifier(cfg)
	if err != nil {
		r.t.Fatalf("NewNotifier: %v", err)
	}
	r.t.Cleanup(func() { _ = n.Close() })
	return n
}

// settle gives goroutines started by a clock callback time to reach the gateway.
func settle() { time.Sleep(2 * time.Millisecond) }

// drive advances the fake clock by step until cond holds or total elapsed; it reports
// whether cond held.
func (r *sendRig) drive(total, step time.Duration, cond func() bool) bool {
	settle()
	for elapsed := time.Duration(0); ; elapsed += step {
		if cond != nil && cond() {
			return true
		}
		if elapsed >= total {
			return false
		}
		r.clk.Advance(step)
		settle()
	}
}

func (r *sendRig) pushes() []pushtest.Request {
	var out []pushtest.Request
	for _, q := range r.gw.Requests() {
		if q.Method == http.MethodPost && q.Path == "/v1/push" {
			out = append(out, q)
		}
	}
	return out
}

func (r *sendRig) accepted() []pushtest.Request {
	var out []pushtest.Request
	for _, q := range r.pushes() {
		if q.Status == http.StatusAccepted {
			out = append(out, q)
		}
	}
	return out
}

func (r *sendRig) regOf(deviceID string) sql.NullString {
	r.t.Helper()
	var s sql.NullString
	if err := r.db.QueryRow(`SELECT push_reg_id FROM devices WHERE id = ?`, deviceID).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func plainContent() push.Content {
	return push.Content{
		Title: "Approval needed", Body: "A session asks to run a command",
		IDs:      map[string]string{"session_id": sessionID, "approval_id": approvalID},
		Collapse: approvalID, TTL: time.Hour,
	}
}

func keysOf(m map[string]any) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func TestF08_A1_notifyToFakeGatewayPostWithin5sOnInjectedClock(t *testing.T) {
	r := newSendRig(t)
	dev := r.addDevice(regID(1), true, nil)
	n := r.notifier(r.gw.URL, nil)
	start := r.clk.Now()
	if err := n.Notify(context.Background(), []string{dev}, "approval", plainContent()); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if !r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) == 1 }) {
		t.Fatalf("no accepted POST /v1/push within 5 s of the injected clock; requests: %d", len(r.gw.Requests()))
	}
	got := r.accepted()[0]
	if d := got.At.Sub(start); d > 5*time.Second {
		t.Errorf("POST arrived %v after Notify, want at most 5 s", d)
	}
	b := decodeBody(t, got.Body)
	if b["push_reg_id"] != regID(1) || b["category"] != "approval" || b["kind"] != "alert" {
		t.Errorf("body push_reg_id/category/kind wrong: %v", keysOf(b))
	}
}

func TestF08_A1_filtersToggleQuietHoursNoRegistration(t *testing.T) {
	r := newSendRig(t)
	off := push.Defaults()
	off.Categories.NeedsInput = false
	quiet := push.Defaults()
	quiet.Quiet = &push.Quiet{From: "05:00", To: "07:00"} // vectorEpoch is 05:46 UTC
	quiet.TZ = "UTC"
	dOff := r.addDevice(regID(1), true, &off)
	dQuiet := r.addDevice(regID(2), true, &quiet)
	dNoReg := r.addDevice("", false, nil)
	dOK := r.addDevice(regID(4), true, nil)
	n := r.notifier(r.gw.URL, nil)
	ctx := context.Background()
	if err := n.Notify(ctx, []string{dOff, dQuiet, dNoReg, dOK, "01J99999999999999999999999"}, "needs_input", plainContent()); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) >= 1 })
	r.drive(5*time.Second, time.Second, nil)
	var got []any
	for _, q := range r.pushes() {
		got = append(got, decodeBody(t, q.Body)["push_reg_id"])
	}
	if len(got) != 1 || got[0] != regID(4) {
		t.Fatalf("needs_input reached %v, want only the unfiltered device", got)
	}
	// Approval passes quiet hours.
	if err := n.Notify(ctx, []string{dQuiet}, "approval", plainContent()); err != nil {
		t.Fatalf("Notify approval: %v", err)
	}
	if !r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) == 2 }) {
		t.Fatal("approval during quiet hours was not sent")
	}
	if b := decodeBody(t, r.accepted()[1].Body); b["push_reg_id"] != regID(2) {
		t.Errorf("approval went to %v", b["push_reg_id"])
	}
	if err := n.Notify(ctx, []string{dOK}, "no_such_category", plainContent()); err == nil {
		t.Error("Notify accepted an unknown category")
	}
}

func TestF08_A2_withdrawRequestFieldSentToFakeGateway(t *testing.T) {
	r := newSendRig(t)
	dev := r.addDevice(regID(1), true, nil)
	n := r.notifier(r.gw.URL, nil)
	start := r.clk.Now()
	if err := n.Withdraw(context.Background(), dev, approvalID); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if !r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) == 1 }) {
		t.Fatal("no accepted withdraw within 5 s of the injected clock")
	}
	q := r.accepted()[0]
	if q.At.Sub(start) > 5*time.Second {
		t.Errorf("withdraw arrived after %v", q.At.Sub(start))
	}
	b := decodeBody(t, q.Body)
	want := []string{"category", "collapse", "kind", "push_reg_id", "sig", "ts", "ttl"}
	if !slices.Equal(keysOf(b), want) {
		t.Errorf("withdraw members %v, want %v (no sealed)", keysOf(b), want)
	}
	if b["kind"] != "withdraw" || b["collapse"] != approvalID || b["category"] != "approval" || b["push_reg_id"] != regID(1) {
		t.Errorf("withdraw fields wrong: kind=%v collapse=%v category=%v", b["kind"], b["collapse"], b["category"])
	}
	// A device without a registration gets nothing; a bad collapse key is refused.
	noReg := r.addDevice("", false, nil)
	_ = n.Withdraw(context.Background(), noReg, approvalID)
	if err := n.Withdraw(context.Background(), dev, strings.Repeat("a", 65)); err == nil {
		t.Error("Withdraw accepted a collapse key over 64 characters")
	}
	if err := n.Withdraw(context.Background(), dev, "é"); err == nil {
		t.Error("Withdraw accepted a non-ASCII collapse key")
	}
	r.drive(5*time.Second, time.Second, nil)
	if len(r.pushes()) != 1 {
		t.Errorf("%d pushes, want only the first withdraw", len(r.pushes()))
	}
}

func TestF08_A3_gatewayBodyHasOnlyAllowedFieldsNoSentinelStringsSealedDecryptsInTest(t *testing.T) {
	r := newSendRig(t)
	dev := r.addDevice(regID(1), true, nil)
	prompt := r.sec.Add(t, "prompt", "please refactor the billing module prompt-sentinel-41")
	command := r.sec.Add(t, "command", "rm -rf ./build-command-sentinel-41")
	path := r.sec.Add(t, "path", "/home/dev/src/path-sentinel-41/main.go")
	code := r.sec.Add(t, "code", "func codeSentinel41() { return 41 }")
	c := push.Content{
		Title: "Run " + command, Body: prompt + " in " + path + ": " + code,
		IDs:      map[string]string{"session_id": sessionID, "approval_id": approvalID},
		Collapse: approvalID, TTL: time.Hour,
	}
	n := r.notifier(r.gw.URL, nil)
	if err := n.Notify(context.Background(), []string{dev}, "approval", c); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if !r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) == 1 }) {
		t.Fatal("no accepted POST /v1/push")
	}
	body := r.accepted()[0].Body
	r.sec.AssertAbsent(t, "gateway body", body)
	b := decodeBody(t, body)
	want := []string{"category", "collapse", "kind", "push_reg_id", "sealed", "sig", "ts", "ttl"}
	if !slices.Equal(keysOf(b), want) {
		t.Fatalf("body members %v, want exactly %v", keysOf(b), want)
	}
	if b["kind"] != "alert" || b["category"] != "approval" || b["collapse"] != approvalID || stringOf(b["ttl"]) != "3600" {
		t.Errorf("clear fields wrong: kind=%v category=%v collapse=%v ttl=%v", b["kind"], b["category"], b["collapse"], b["ttl"])
	}
	sealed, err := base64.StdEncoding.DecodeString(stringOf(b["sealed"]))
	if err != nil || len(sealed) > push.MaxSealed {
		t.Fatalf("sealed is not Base64 or over 2,096 bytes (%d): %v", len(sealed), err)
	}
	pt, err := openSealed(t, r.keys[dev], r.srv.ID(), sealed)
	if err != nil {
		t.Fatalf("sealed does not open with the device key: %v", err)
	}
	var p map[string]any
	if err := json.Unmarshal(pt, &p); err != nil {
		t.Fatalf("plaintext is not JSON: %v", err)
	}
	if !slices.Equal(keysOf(p), []string{"body", "ids", "title"}) {
		t.Fatalf("plaintext members %v, want exactly title, body, ids", keysOf(p))
	}
	ids, _ := p["ids"].(map[string]any)
	if p["title"] != c.Title || p["body"] != c.Body || ids["session_id"] != sessionID || ids["approval_id"] != approvalID {
		t.Error("plaintext does not carry the content")
	}
	r.logs.AssertNoSecrets(t)
}

func TestF08_A3_longBodyShortenedAtUTF8BoundaryToFit2048(t *testing.T) {
	r := newSendRig(t)
	dev := r.addDevice(regID(1), true, nil)
	c := plainContent()
	c.Body = strings.Repeat("a€", 1500) // 6,000 bytes, 3-byte runes
	n := r.notifier(r.gw.URL, nil)
	if err := n.Notify(context.Background(), []string{dev}, "approval", c); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if !r.drive(5*time.Second, 100*time.Millisecond, func() bool { return len(r.accepted()) == 1 }) {
		t.Fatal("no accepted POST /v1/push")
	}
	sealed, _ := base64.StdEncoding.DecodeString(stringOf(decodeBody(t, r.accepted()[0].Body)["sealed"]))
	pt, err := openSealed(t, r.keys[dev], r.srv.ID(), sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(pt) > push.MaxPlaintext || len(sealed) > push.MaxSealed {
		t.Errorf("plaintext %d bytes, sealed %d bytes: over the caps", len(pt), len(sealed))
	}
	var p struct {
		Title string            `json:"title"`
		Body  string            `json:"body"`
		IDs   map[string]string `json:"ids"`
	}
	if err := json.Unmarshal(pt, &p); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(p.Body) || !strings.HasPrefix(c.Body, p.Body) || len(p.Body) < 1500 {
		t.Errorf("body not shortened at a UTF-8 boundary (len %d)", len(p.Body))
	}
	if p.Title != c.Title || p.IDs["approval_id"] != approvalID {
		t.Error("title or ids changed while shortening body")
	}
}

// refuser accepts TCP connections and closes them at once: an unreachable gateway whose
// attempts the test can count on the injected clock.
type refuser struct {
	mu  sync.Mutex
	ats []time.Time
	url string
}

func newRefuser(t *testing.T, clk clock.Clock) *refuser {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &refuser{url: "https://" + ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.ats = append(f.ats, clk.Now())
			f.mu.Unlock()
			_ = c.Close()
		}
	}()
	return f
}

func (f *refuser) attempts() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ats)
}

// checkBackoff asserts the attempt times of one push that never succeeds and is dropped
// at cutoff after start.
func checkBackoff(t *testing.T, start time.Time, ats []time.Time, cutoff time.Duration) {
	t.Helper()
	const step = time.Second
	if len(ats) < 5 || len(ats) > 80 {
		t.Fatalf("%d attempts in the retry window, want a backoff schedule (5 to 80)", len(ats))
	}
	if ats[0].Sub(start) > 5*time.Second {
		t.Errorf("first attempt %v after the push was due", ats[0].Sub(start))
	}
	var gaps []time.Duration
	for i := 1; i < len(ats); i++ {
		g := ats[i].Sub(ats[i-1])
		gaps = append(gaps, g)
		if g < push.RetryMin-step/2 || g > push.RetryMax+step {
			t.Errorf("gap %d is %v, want within 1 s to 60 s", i, g)
		}
	}
	if gaps[0] > 4*time.Second || slices.Max(gaps) < 16*time.Second {
		t.Errorf("gaps %v do not grow from about 1 s towards 60 s", gaps)
	}
	last := ats[len(ats)-1].Sub(start)
	if last > cutoff+step {
		t.Errorf("attempt at %v, after the %v cutoff", last, cutoff)
	}
	if cutoff >= push.RetryCutoff && last < cutoff-push.RetryMax-2*step {
		t.Errorf("last attempt at %v: retries stopped before the 10-minute window", last)
	}
}

func TestF08_A4_gatewayUnreachableRetriesBackoffUpTo10MinThenStops(t *testing.T) {
	ctx := context.Background()

	t.Run("refusing", func(t *testing.T) {
		r := newSendRig(t)
		ref := newRefuser(t, r.clk)
		dev := r.addDevice(regID(1), false, nil)
		n := r.notifier(ref.url, nil)
		start := r.clk.Now()
		if err := n.Notify(ctx, []string{dev}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		r.drive(11*time.Minute, time.Second, nil)
		checkBackoff(t, start, ref.attempts(), push.RetryCutoff)
		before := len(ref.attempts())
		r.drive(10*time.Minute, 30*time.Second, nil)
		if len(ref.attempts()) != before {
			t.Error("attempts continued after the 10-minute cutoff")
		}
		if !strings.Contains(r.logs.Text(), "WARN") {
			t.Error("dropping the push logged no warning (PUSH-RETRY)")
		}
		if !r.regOf(dev).Valid {
			t.Error("an unreachable gateway cleared push_reg_id")
		}
	})

	t.Run("5xx", func(t *testing.T) {
		r := newSendRig(t)
		dev := r.addDevice(regID(1), true, nil)
		r.gw.RespondNext(1000, http.StatusServiceUnavailable, 0)
		n := r.notifier(r.gw.URL, nil)
		start := r.clk.Now()
		if err := n.Notify(ctx, []string{dev}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		r.drive(11*time.Minute, time.Second, nil)
		var ats []time.Time
		seen := map[string]bool{}
		for _, q := range r.pushes() {
			ats = append(ats, q.At)
			if q.Status != http.StatusServiceUnavailable {
				t.Errorf("attempt answered %d, want 503 (signature, ts and replay checks passed)", q.Status)
			}
			ts := stringOf(decodeBody(t, q.Body)["ts"])
			if seen[ts] {
				t.Error("a retry reused ts: each attempt must be signed afresh")
			}
			seen[ts] = true
		}
		checkBackoff(t, start, ats, push.RetryCutoff)
	})

	t.Run("ttl elapsed", func(t *testing.T) {
		r := newSendRig(t)
		dev := r.addDevice(regID(1), true, nil)
		r.gw.RespondNext(1000, http.StatusBadGateway, 0)
		n := r.notifier(r.gw.URL, nil)
		start := r.clk.Now()
		c := plainContent()
		c.TTL = 90 * time.Second
		if err := n.Notify(ctx, []string{dev}, "approval", c); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		r.drive(5*time.Minute, time.Second, nil)
		ps := r.pushes()
		if len(ps) < 3 {
			t.Fatalf("%d attempts, want retries until ttl", len(ps))
		}
		if last := ps[len(ps)-1].At.Sub(start); last > 90*time.Second+time.Second {
			t.Errorf("attempt at %v, after the 90 s ttl", last)
		}
		if stringOf(decodeBody(t, ps[0].Body)["ttl"]) != "90" {
			t.Errorf("ttl member %v, want 90", decodeBody(t, ps[0].Body)["ttl"])
		}
	})

	t.Run("429 Retry-After honoured", func(t *testing.T) {
		r := newSendRig(t)
		dev := r.addDevice(regID(1), true, nil)
		r.gw.RespondNext(1, http.StatusTooManyRequests, 30*time.Second)
		n := r.notifier(r.gw.URL, nil)
		if err := n.Notify(ctx, []string{dev}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		if !r.drive(2*time.Minute, time.Second, func() bool { return len(r.accepted()) == 1 }) {
			t.Fatal("push not delivered after the 429")
		}
		ps := r.pushes()
		if len(ps) != 2 || ps[0].Status != http.StatusTooManyRequests {
			t.Fatalf("%d attempts, want a 429 then one accepted retry", len(ps))
		}
		if g := ps[1].At.Sub(ps[0].At); g < 30*time.Second {
			t.Errorf("retry %v after the 429, want at least Retry-After 30 s", g)
		}
	})

	t.Run("403 clears push_reg_id", func(t *testing.T) {
		r := newSendRig(t)
		gone := r.addDevice(regID(1), false, nil) // unknown at the gateway: 403
		kept := r.addDevice(regID(2), true, nil)
		n := r.notifier(r.gw.URL, nil)
		if err := n.Notify(ctx, []string{gone, kept}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		if !r.drive(10*time.Second, 100*time.Millisecond, func() bool { return !r.regOf(gone).Valid }) {
			t.Fatal("push_reg_id not cleared after a 403")
		}
		r.drive(3*time.Minute, time.Second, nil)
		n403 := 0
		for _, q := range r.pushes() {
			if q.Status == http.StatusForbidden {
				n403++
			}
		}
		if n403 != 1 {
			t.Errorf("%d requests answered 403, want 1 (no retry)", n403)
		}
		if !r.regOf(kept).Valid || len(r.accepted()) != 1 {
			t.Error("the other device's registration or push was affected")
		}
	})

	t.Run("other 4xx dropped", func(t *testing.T) {
		r := newSendRig(t)
		dev := r.addDevice(regID(1), true, nil)
		r.gw.RespondNext(1, http.StatusBadRequest, 0)
		n := r.notifier(r.gw.URL, nil)
		if err := n.Notify(ctx, []string{dev}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		r.drive(3*time.Minute, time.Second, nil)
		if ps := r.pushes(); len(ps) != 1 || ps[0].Status != http.StatusBadRequest {
			t.Errorf("%d attempts, want one 400 and no retry", len(ps))
		}
		if !r.regOf(dev).Valid {
			t.Error("a 400 cleared push_reg_id")
		}
	})
}

func TestF08_A4_queueBounded(t *testing.T) {
	r := newSendRig(t)
	var devs []string
	for i := 1; i <= 10; i++ {
		devs = append(devs, r.addDevice(regID(i), true, nil))
	}
	r.gw.RespondNext(100000, http.StatusServiceUnavailable, 0)
	n := r.notifier(r.gw.URL, func(c *push.NotifierConfig) { c.QueueSize = 3 })
	start := r.clk.Now()
	if err := n.Notify(context.Background(), devs, "approval", plainContent()); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	r.drive(2*time.Minute, time.Second, nil)
	retried := map[any]bool{}
	for _, q := range r.pushes() {
		if q.At.Sub(start) > 5*time.Second {
			retried[decodeBody(t, q.Body)["push_reg_id"]] = true
		}
	}
	if len(retried) == 0 || len(retried) > 3 {
		t.Errorf("%d pushes still retried with QueueSize 3", len(retried))
	}
	if push.DefaultQueueSize <= 0 {
		t.Error("DefaultQueueSize must bound the queue")
	}
}

func TestF08_A4_failuresNeverBlockTheCaller(t *testing.T) {
	r := newSendRig(t)
	var devs []string
	for i := 1; i <= 3; i++ {
		devs = append(devs, r.addDevice(regID(i), true, nil))
	}
	r.gw.Hang()
	n, err := push.NewNotifier(push.NotifierConfig{
		DB: r.db, Server: r.srv, Clock: r.clk, Logger: r.logs.Logger(),
		GatewayURL: r.gw.URL, RootCAs: r.gw.RootCAs(), Jitter: mrand.New(mrand.NewPCG(1, 2)),
	})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}
	ctx := context.Background()
	timed := func(what string, limit time.Duration, f func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- f() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(limit):
			t.Errorf("%s blocked for over %v on a hanging gateway", what, limit)
		}
	}
	timed("Notify", 200*time.Millisecond, func() error { return n.Notify(ctx, devs, "approval", plainContent()) })
	r.clk.Advance(time.Second)
	timed("Notify again", 200*time.Millisecond, func() error { return n.Notify(ctx, devs, "finished", plainContent()) })
	timed("Withdraw", 200*time.Millisecond, func() error { return n.Withdraw(ctx, devs[0], approvalID) })
	var reg member.PushRegistrar = n
	var dErr atomic.Value
	timed("Delete (revoke path)", time.Second, func() error {
		if err := reg.Delete(ctx, regID(2)); err != nil {
			dErr.Store(err.Error())
		}
		return nil
	})
	timed("Close", 5*time.Second, n.Close)
}

func TestF08_B_realPushRegistrarDeleteSignedByServer(t *testing.T) {
	r := newSendRig(t)
	r.addDevice(regID(1), true, nil)
	n := r.notifier(r.gw.URL, nil)
	var reg member.PushRegistrar = n
	if err := reg.Delete(context.Background(), regID(1)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var del *pushtest.Request
	r.drive(10*time.Second, 100*time.Millisecond, func() bool {
		for _, q := range r.gw.Requests() {
			if q.Method == http.MethodDelete {
				del = &q
				return true
			}
		}
		return false
	})
	if del == nil {
		t.Fatal("no DELETE reached the gateway")
	}
	if del.Path != "/v1/registrations/"+regID(1) || del.Status != http.StatusNoContent {
		t.Errorf("DELETE %s answered %d, want the registration path and 204", del.Path, del.Status)
	}
	b := decodeBody(t, del.Body)
	if !slices.Equal(keysOf(b), []string{"by", "sig", "ts"}) || b["by"] != "server" {
		t.Errorf("DELETE body members %v by=%v, want exactly by=server, ts, sig", keysOf(b), b["by"])
	}
	if r.gw.Registered(regID(1)) {
		t.Error("registration still present at the gateway")
	}
	// The module providing it sits at OrderPush.
	found := false
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderPush {
			found = true
		}
	}
	if !found {
		t.Error("no daemon module at OrderPush provides the push sender")
	}
}

func TestF08_B_gatewayTLSMinimum12AndVerified(t *testing.T) {
	r := newSendRig(t)
	dev := r.addDevice(regID(1), true, nil)
	var hits atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(http.StatusAccepted) })

	old := httptest.NewUnstartedServer(h)
	old.TLS = &tls.Config{MaxVersion: tls.VersionTLS11}
	old.StartTLS()
	t.Cleanup(old.Close)
	pool := r.gw.RootCAs()
	pool.AddCert(old.Certificate())
	n1 := r.notifier(old.URL, func(c *push.NotifierConfig) { c.RootCAs = pool })

	untrusted := httptest.NewTLSServer(h) // its certificate is not in RootCAs
	t.Cleanup(untrusted.Close)
	n2 := r.notifier(untrusted.URL, nil)

	for _, n := range []*push.Notifier{n1, n2} {
		if err := n.Notify(context.Background(), []string{dev}, "approval", plainContent()); err != nil {
			t.Fatalf("Notify: %v", err)
		}
	}
	r.drive(10*time.Second, time.Second, nil)
	if hits.Load() != 0 {
		t.Errorf("%d requests reached a TLS 1.1 or untrusted gateway", hits.Load())
	}
	if _, err := push.NewNotifier(push.NotifierConfig{DB: r.db, Server: r.srv, Clock: r.clk, GatewayURL: "http://push.example.invalid"}); err == nil {
		t.Error("NewNotifier accepted a plain http gateway URL")
	}
}

func TestF08_B_noPushContentOrFullRegIDInLogsOrErrors(t *testing.T) {
	r := newSendRig(t)
	ref := newRefuser(t, r.clk)
	title := r.sec.Add(t, "title", "title-sentinel-push-41")
	body := r.sec.Add(t, "body", "body-sentinel-push-41")
	idv := r.sec.Add(t, "id", "approval-sentinel-41")
	regs := []string{r.sec.Add(t, "reg1", regID(1)), r.sec.Add(t, "reg2", regID(2)), r.sec.Add(t, "reg3", regID(3))}
	gone := r.addDevice(regs[0], false, nil)   // 403
	failing := r.addDevice(regs[1], true, nil) // 503 then drop
	bad := r.addDevice(regs[2], true, nil)     // 400
	c := push.Content{Title: title, Body: body, IDs: map[string]string{"approval_id": idv}, Collapse: approvalID, TTL: time.Hour}
	ctx := context.Background()
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	n := r.notifier(r.gw.URL, nil)
	r.gw.RespondNext(1, http.StatusBadRequest, 0)
	note(n.Notify(ctx, []string{bad}, "approval", c))
	r.drive(3*time.Second, 100*time.Millisecond, nil)
	r.gw.RespondNext(100000, http.StatusServiceUnavailable, 0)
	note(n.Notify(ctx, []string{gone, failing}, "approval", c))
	note(n.Withdraw(ctx, failing, approvalID))
	note(n.Delete(ctx, regs[0]))
	nr := r.notifier(ref.url, nil)
	note(nr.Notify(ctx, []string{failing}, "approval", c))
	note(nr.Delete(ctx, regs[1]))
	r.drive(11*time.Minute, 5*time.Second, nil)
	if len(r.gw.Requests()) == 0 {
		t.Fatal("no request reached the gateway: nothing was exercised")
	}
	r.logs.AssertNoSecrets(t)
	r.sec.AssertAbsent(t, "returned errors", []byte(strings.Join(errs, "\n")))
}
