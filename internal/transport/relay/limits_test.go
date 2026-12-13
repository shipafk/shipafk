package relay

// F-03 AC5 (fair-use throttle, monthly counters) and the edge case "more than 20 connection
// attempts per minute to one server id from one IP are refused with 4429" (S43). Real
// loopback WebSockets and the injected fake clock; rates are measured as bytes delivered
// over fake time.

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/brand"
)

const (
	step    = 50 * time.Millisecond // fake time per step while measuring a rate
	msgSize = 500                   // bytes per flood message, so one message is a fraction of a step window
	kbps    = 16                    // throttle used by the rate tests
	rate    = kbps * 125            // the same, in bytes per second
	allow   = 10_000                // monthly allowance used by the rate tests, in bytes
	pump    = 8_000                 // bytes sent while still safely under the allowance
)

func ip(i int) string { return fmt.Sprintf("192.0.2.%d", i) }

// ---- the 20 attempts per minute limit (edge case) ----

func TestF03_edge_21stAttemptPerMinuteGets4429(t *testing.T) {
	e := newLimitEnv(t, Limits{ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	for i := range 20 {
		if _, _, throttled := e.pipeAs(t, ctl, k, ip(1)); throttled {
			t.Fatalf("attempt %d: connected says throttled with no allowance configured", i+1)
		}
	}
	e.refused(t, k.id, ip(1))

	// The budget is per server id and per IP: another IP and another server are unaffected.
	e.pipeAs(t, ctl, k, ip(2))
	k2 := newKey(t)
	ctl2 := e.control(t, k2)
	e.pipeAs(t, ctl2, k2, ip(1))
}

func TestF03_edge_windowSlidesInsteadOfResettingEveryMinute(t *testing.T) {
	e := newLimitEnv(t, Limits{ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	for range 10 { // ten at t=0
		e.pipeAs(t, ctl, k, ip(1))
	}
	e.clk.Advance(30 * time.Second)
	for range 10 { // ten at t=30 s: twenty within one minute
		e.pipeAs(t, ctl, k, ip(1))
	}
	e.clk.Advance(29 * time.Second) // t=59 s: all twenty still inside the window
	e.refused(t, k.id, ip(1))
	e.clk.Advance(2 * time.Second) // t=61 s: the ten from t=0 have left the window, the ten from t=30 s have not
	for range 10 {
		e.pipeAs(t, ctl, k, ip(1))
	}
	e.refused(t, k.id, ip(1))
}

func TestF03_edge_clientIPHeaderIsIgnoredUnlessConfigured(t *testing.T) {
	e := newLimitEnv(t, Limits{}) // no trusted header: a client cannot pick its own bucket
	k := newKey(t)
	ctl := e.control(t, k)
	for i := range 20 {
		e.pipeAs(t, ctl, k, ip(i+1)) // twenty different claimed addresses, one real peer
	}
	e.refused(t, k.id, ip(99))
}

func TestF03_edge_successfulAcceptsFromOneDaemonAddressAreNotLimited(t *testing.T) {
	e := newLimitEnv(t, Limits{ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	for i := range 25 { // 25 accept sockets from one daemon address, each for a different app address
		e.pipeAs(t, ctl, k, ip(i+1))
	}
}

// ---- counters (AC5: per-server fair-use accounting) ----

func TestF03_A5_countsRelayedBytesBothDirectionsPerServer(t *testing.T) {
	e := newLimitEnv(t, Limits{})
	a, b := newKey(t), newKey(t)
	ctlA, ctlB := e.control(t, a), e.control(t, b)
	appA, daemonA := e.pipe(t, ctlA, a)
	e.pipe(t, ctlB, b)
	if n := e.srv.MonthBytes(a.id); n != 0 {
		t.Fatalf("count before any traffic: %d, want 0 (relay status messages are not relayed bytes)", n)
	}
	appA.send(t, websocket.MessageBinary, make([]byte, 1000))
	appA.send(t, websocket.MessageBinary, make([]byte, 200))
	daemonA.send(t, websocket.MessageBinary, make([]byte, 500))
	daemonA.next(t)
	daemonA.next(t)
	appA.next(t)
	eventually(t, "server A counts 1700 bytes, each message once", func() bool { return e.srv.MonthBytes(a.id) == 1700 })
	time.Sleep(50 * time.Millisecond)
	if n := e.srv.MonthBytes(a.id); n != 1700 {
		t.Fatalf("server A count settled at %d, want 1700", n)
	}
	if n := e.srv.MonthBytes(b.id); n != 0 {
		t.Fatalf("server B count %d, want 0: counters are per server", n)
	}
	if n := e.srv.MonthBytes(newKey(t).id); n != 0 {
		t.Fatalf("unknown server count %d, want 0", n)
	}
}

func TestF03_A5_countersResetWhenTheMonthEnds(t *testing.T) {
	e := newLimitEnv(t, Limits{})
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	app.send(t, websocket.MessageBinary, make([]byte, 1000))
	daemon.next(t)
	eventually(t, "December count 1000", func() bool { return e.srv.MonthBytes(k.id) == 1000 })
	e.clk.Advance(31 * 24 * time.Hour) // 2026-12-01 00:00 UTC to 2027-01-01 00:00 UTC
	if n := e.srv.MonthBytes(k.id); n != 0 {
		t.Fatalf("count in the new month: %d, want 0", n)
	}
	app.send(t, websocket.MessageBinary, make([]byte, 300))
	daemon.next(t)
	eventually(t, "January count 300", func() bool { return e.srv.MonthBytes(k.id) == 300 })
}

func TestF03_A5_usageSeamReceivesTheCounts(t *testing.T) {
	u := newFakeUsage()
	e := newLimitEnv(t, Limits{Usage: u})
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	app.send(t, websocket.MessageBinary, make([]byte, 1000))
	daemon.send(t, websocket.MessageBinary, make([]byte, 500))
	daemon.next(t)
	app.next(t)
	eventually(t, "the Usage implementation was given 1500 bytes", func() bool { return u.addedBytes() == 1500 })
	eventually(t, "MonthBytes reads through the Usage seam", func() bool { return e.srv.MonthBytes(k.id) == 1500 })
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, m := range u.months {
		if m != time.December {
			t.Fatalf("Add was given a time in %v, want December (the injected clock)", m)
		}
	}
}

func TestF03_A5_usageSeamDecidesWhetherAServerIsOverTheAllowance(t *testing.T) {
	u := newFakeUsage()
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps, Usage: u})
	k := newKey(t)
	ctl := e.control(t, k)
	if _, _, throttled := e.pipeAs(t, ctl, k, "192.0.2.1"); throttled {
		t.Fatal("throttled with no usage recorded")
	}
	u.Add(k.id, e.clk.Now(), allow+1) // the control plane says this server already used its allowance
	_, _, throttled := e.pipeAs(t, ctl, k, "192.0.2.2")
	if !throttled {
		t.Fatal("connected did not say throttled:true for a server the Usage seam reports over its allowance")
	}
}

// ---- throttle (AC5) ----

func TestF03_A5_underAllowanceNotThrottled(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: 1_000_000, ThrottleKbps: kbps})
	k := newKey(t)
	app, daemon, throttled := e.pipeAs(t, e.control(t, k), k, "192.0.2.1")
	if throttled {
		t.Fatal("connected says throttled:true for a server under its allowance")
	}
	up, down := drain(daemon), drain(app)
	for range 200 {
		app.send(t, websocket.MessageBinary, make([]byte, 1000))
	}
	for range 100 {
		daemon.send(t, websocket.MessageBinary, make([]byte, 1000))
	}
	// The fake clock never moves: any wait the throttle imposed would never end.
	eventually(t, "300,000 bytes delivered with the clock stopped", func() bool { return up.Load() == 200_000 && down.Load() == 100_000 })
}

func TestF03_A5_throttleLimitsThroughputAfterAllowance(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps})
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	got := drain(daemon)
	for range pump / msgSize {
		app.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "the bytes under the allowance pass at full speed with the clock stopped", func() bool { return got.Load() == pump })

	flood(t, app, msgSize, 400)
	within(t, "app to daemon after the allowance", e.rateBetween(step, 10*time.Second, 30*time.Second, got), rate)
	if app.isDone() || daemon.isDone() {
		t.Fatal("the pipe was closed instead of throttled (4403 is never sent)")
	}
}

func TestF03_A5_throttleAppliesToDaemonToAppToo(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps})
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	got := drain(app)
	for range pump / msgSize {
		daemon.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "the bytes under the allowance pass at full speed with the clock stopped", func() bool { return got.Load() == pump })

	flood(t, daemon, msgSize, 400)
	within(t, "daemon to app after the allowance", e.rateBetween(step, 10*time.Second, 30*time.Second, got), rate)
}

func TestF03_A5_throttleIsPerServerNotPerPipe(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps, ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	app1, daemon1, _ := e.pipeAs(t, ctl, k, ip(1))
	app2, daemon2, _ := e.pipeAs(t, ctl, k, ip(2))
	got1, got2 := drain(daemon1), drain(daemon2)
	for range pump / msgSize {
		app1.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "the bytes under the allowance pass with the clock stopped", func() bool { return got1.Load() == pump })

	flood(t, app1, msgSize, 300)
	flood(t, app2, msgSize, 300)
	// One bucket per server: two flooding pipes share the rate, they do not each get it.
	within(t, "two pipes of one server together", e.rateBetween(step, 10*time.Second, 30*time.Second, got1, got2), rate)
}

func TestF03_A5_otherServerUnderItsAllowanceIsNotThrottled(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps})
	a, b := newKey(t), newKey(t)
	appA, daemonA := e.pipe(t, e.control(t, a), a)
	appB, daemonB := e.pipe(t, e.control(t, b), b)
	gotA, gotB := drain(daemonA), drain(daemonB)
	for range pump / msgSize {
		appA.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "server A under its allowance", func() bool { return gotA.Load() == pump })
	flood(t, appA, msgSize, 100) // server A goes over and stalls; the clock does not move

	for range 18 { // 9,000 bytes: under B's own allowance, over what A and B use together
		appB.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "server B's 9,000 bytes pass at full speed beside a throttled server A", func() bool { return gotB.Load() == 9000 })
	if n := e.srv.MonthBytes(b.id); n != 9000 {
		t.Fatalf("server B count %d, want 9000 (its own traffic only)", n)
	}
	if gotA.Load() >= pump+100*msgSize {
		t.Fatal("server A's flood passed unthrottled")
	}
}

func TestF03_A5_overAllowanceNewPipeConnectsWithThrottledTrueNever4403(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps, ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	app, daemon, throttled := e.pipeAs(t, ctl, k, ip(1))
	if throttled {
		t.Fatal("the first pipe, made under the allowance, says throttled:true")
	}
	got := drain(daemon)
	for range 19 { // 9,500 bytes
		app.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	app.send(t, websocket.MessageBinary, make([]byte, 1000)) // crosses the allowance
	for waited := time.Duration(0); got.Load() < 10_500; waited += step {
		if waited > 5*time.Second {
			t.Fatalf("only %d of 10,500 bytes arrived after 5 s of fake time at %d kbit/s", got.Load(), kbps)
		}
		e.clk.Advance(step)
		time.Sleep(2 * time.Millisecond)
	}
	eventually(t, "the count passes the allowance", func() bool { return e.srv.MonthBytes(k.id) >= 10_500 })

	app2, _, throttled := e.pipeAs(t, ctl, k, ip(2))
	if !throttled {
		t.Fatal("connected did not say throttled:true for a server over its allowance")
	}
	for _, p := range []*peer{app, app2} {
		if p.isDone() {
			t.Fatalf("a pipe was closed with %d: over the allowance the relay throttles, it never closes (4403 is reserved)", p.code)
		}
	}
}

func TestF03_A5_throttleEndsWhenTheMonthEnds(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: allow, ThrottleKbps: kbps, ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	app, daemon, _ := e.pipeAs(t, ctl, k, ip(1))
	got := drain(daemon)
	for range 19 {
		app.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	app.send(t, websocket.MessageBinary, make([]byte, 1000))
	for waited := time.Duration(0); got.Load() < 10_500; waited += step {
		if waited > 5*time.Second {
			t.Fatalf("only %d of 10,500 bytes arrived after 5 s of fake time", got.Load())
		}
		e.clk.Advance(step)
		time.Sleep(2 * time.Millisecond)
	}
	if _, _, throttled := e.pipeAs(t, ctl, k, ip(2)); !throttled {
		t.Fatal("not throttled over the allowance, so the month-end check proves nothing")
	}

	e.clk.Advance(31 * 24 * time.Hour) // to 2027-01-01 00:00 UTC: the month ended
	app3, daemon3, throttled := e.pipeAs(t, ctl, k, ip(3))
	if throttled {
		t.Fatal("a new pipe in the new month still says throttled:true")
	}
	got3 := drain(daemon3)
	before := got.Load()
	for range 10 { // 5,000 bytes on a new pipe and on the old one (10,000 in all: the new month's allowance), the clock stopped
		app3.send(t, websocket.MessageBinary, make([]byte, msgSize))
		app.send(t, websocket.MessageBinary, make([]byte, msgSize))
	}
	eventually(t, "5,000 bytes on each pipe delivered at full speed in the new month", func() bool {
		return got3.Load() == 5_000 && got.Load()-before == 5_000
	})
}

// ---- logs ----

func TestF03_edge_noPayloadBytesInLogs(t *testing.T) {
	e := newLimitEnv(t, Limits{AllowanceBytes: 4000, ThrottleKbps: kbps, ClientIPHeader: ipHeader})
	k := newKey(t)
	ctl := e.control(t, k)
	v4, v6 := "203.0.113.77", "2001:db8:aaaa:bbbb:cccc:dddd:eeee:ffff"

	// Throttled traffic carrying a registered fixture secret in every message.
	app, daemon, _ := e.pipeAs(t, ctl, k, "192.0.2.1")
	payload := []byte(e.secrets.New(t, "payload"))
	got := drain(daemon)
	for range 100 { // 4,700 bytes: past the 4,000 allowance, so the throttle logs, if it logs
		app.send(t, websocket.MessageBinary, payload)
	}
	for waited := time.Duration(0); got.Load() < 100*int64(len(payload)); waited += step {
		if waited > 60*time.Second {
			t.Fatalf("only %d of %d bytes arrived after 60 s of fake time", got.Load(), 100*len(payload))
		}
		e.clk.Advance(step)
		time.Sleep(2 * time.Millisecond)
	}

	// Rate-limit refusals, the place an address is most likely to be logged.
	for _, addr := range []string{v4, v6} {
		for range 20 {
			e.pipeAs(t, ctl, k, addr)
		}
		e.refused(t, k.id, addr)
	}
	e.log.AssertNoSecrets(t)
	logs := e.log.Text()
	for _, full := range []string{v4, v6, "aaaa:bbbb:cccc:dddd:eeee:ffff"} {
		if strings.Contains(logs, full) {
			t.Fatalf("the log holds the client address fragment %q: truncate addresses in logs", full)
		}
	}
	if strings.Contains(logs, string(payload)) {
		t.Fatal("the log holds payload bytes")
	}
}

// ---- the relay program: flags ----

func TestF03_A5_mainTakesTheFairUseFlagsAndDefaultsFromTheBrandConstants(t *testing.T) {
	var out bytes.Buffer
	args := []string{"-throttle-kbps", "128", "-free-gb", "1", "-client-ip-header", "Fly-Client-IP", "-h"}
	if code := Main(args, io.Discard, &out); code != 0 {
		t.Fatalf("exit %d with -throttle-kbps, -free-gb and -client-ip-header, want 0: %s", code, out.String())
	}
	usage := out.String()
	for _, want := range []string{
		"-throttle-kbps", "(default " + strconv.Itoa(brand.SelfHostRelayThrottleKbps) + ")",
		"-free-gb", "(default " + strconv.Itoa(brand.SelfHostRelayFreeGBMonth) + ")",
		"-client-ip-header",
	} {
		if !strings.Contains(usage, want) {
			t.Fatalf("usage does not show %q:\n%s", want, usage)
		}
	}
}

func TestF03_A5_mainRejectsNegativeFairUseValues(t *testing.T) {
	for _, bad := range [][]string{{"-throttle-kbps", "-1"}, {"-free-gb", "-1"}} {
		var out bytes.Buffer
		code := Main(append([]string{"-listen", "127.0.0.1:0"}, bad...), io.Discard, &out)
		if code != 2 {
			t.Fatalf("%v: exit %d, want 2", bad, code)
		}
		if strings.Contains(out.String(), "not defined") {
			t.Fatalf("%v: the flag does not exist: %s", bad, out.String())
		}
	}
}
