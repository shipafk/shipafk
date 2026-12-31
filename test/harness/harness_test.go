package harness_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// recorder is a testkit.Reporter that keeps what would fail a test.
type recorder struct{ msgs []string }

func (*recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

type hello struct {
	Server struct {
		ID string `json:"id"`
	} `json:"server"`
	Member struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"member"`
}

func callHello(t *testing.T, c *client.Client) hello {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, "hello", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	var h hello
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func hostOf(t *testing.T, wsURL string) string {
	t.Helper()
	u, err := url.Parse(wsURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

// cycle runs one rig through pairing and Stop and returns every loopback address it listened on.
func cycle(t *testing.T, viaRelay bool) []string {
	t.Helper()
	rig := harness.Start(t, harness.Options{})
	addrs := []string{hostOf(t, rig.URL)}
	if viaRelay {
		addrs = append(addrs, hostOf(t, rig.Relay(t)))
	}
	callHello(t, rig.PairOwner(t).Client)
	rig.Stop(t)
	return addrs
}

func TestHarness_StartStopLeavesNoGoroutinesOrSockets(t *testing.T) {
	cycle(t, false) // warm-up: goroutines the runtime and packages start once and keep
	cycle(t, true)
	base := harness.NewBaseline()
	for _, viaRelay := range []bool{false, true} {
		for _, addr := range cycle(t, viaRelay) {
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = c.Close()
				t.Errorf("a socket on %s still accepts connections after Stop (relay %v)", addr, viaRelay)
			}
		}
	}
	base.Check(t)
}

func TestHarness_TwoRigsDoNotShareState(t *testing.T) {
	a := harness.Start(t, harness.Options{})
	b := harness.Start(t, harness.Options{})
	if a.Layout.Data == b.Layout.Data || a.URL == b.URL || a.Server.ID() == b.Server.ID() {
		t.Fatal("two rigs share a data dir, a listener or a server identity")
	}
	devA := a.PairOwner(t)
	count := func(r *harness.Rig) (n int) {
		if err := r.DB.QueryRow(`SELECT count(*) FROM devices`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(a) != 1 || count(b) != 0 {
		t.Errorf("devices in A and B: %d and %d, want 1 and 0", count(a), count(b))
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	if c, err := client.Dial(ctx, client.Config{
		URL: b.URL, Static: devA.Key, ServerStatic: b.Server.NoisePublic(), ServerID: b.Server.ID(),
		DeviceID: devA.DeviceID, AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
	}); err == nil {
		_ = c.Close()
		t.Error("a device paired with rig A connected to rig B")
	}
	devB := b.PairOwner(t)
	a.Stop(t)
	if h := callHello(t, devB.Client); h.Member.ID != devB.MemberID || h.Server.ID != b.Server.ID() {
		t.Errorf("rig B answered hello as member %q on server %q after A stopped", h.Member.ID, h.Server.ID)
	}
	if _, err := os.Stat(b.Layout.DB); err != nil {
		t.Errorf("rig B lost its database: %v", err)
	}
}

func TestHarness_PairOwnerAndMemberRolesHelloSucceeds(t *testing.T) {
	rig := harness.Start(t, harness.Options{})
	owner := rig.PairOwner(t)
	if h := callHello(t, owner.Client); h.Member.Role != "owner" || h.Member.ID != owner.MemberID || h.Server.ID != rig.Server.ID() {
		t.Errorf("owner hello: member %q role %q server %q", h.Member.ID, h.Member.Role, h.Server.ID)
	}
	if rig.PairOwner(t) != owner {
		t.Error("a second PairOwner did not return the first owner")
	}
	for _, role := range []string{"admin", "member", "viewer"} {
		d := rig.PairMember(t, role)
		if d.Role != role || d.MemberID == owner.MemberID {
			t.Errorf("PairMember(%s): role %q member %q", role, d.Role, d.MemberID)
		}
		if h := callHello(t, d.Client); h.Member.Role != role || h.Member.ID != d.MemberID {
			t.Errorf("hello on the pairing connection of a %s: member %q role %q", role, h.Member.ID, h.Member.Role)
		}
		if h := callHello(t, rig.Dial(t, d)); h.Member.Role != role {
			t.Errorf("hello on a fresh connection of a %s: role %q", role, h.Member.Role)
		}
		var stored string
		if err := rig.DB.QueryRow(`SELECT role FROM members WHERE id = ?`, d.MemberID).Scan(&stored); err != nil || stored != role {
			t.Errorf("stored role of the %s is %q (%v)", role, stored, err)
		}
	}
	second := rig.PairDevice(t, owner)
	if second.MemberID != owner.MemberID || second.DeviceID == owner.DeviceID || second.Role != "owner" {
		t.Errorf("PairDevice: member %q device %q role %q", second.MemberID, second.DeviceID, second.Role)
	}
	callHello(t, second.Client)
}

func TestHarness_RelayPathDaemonListensOnNoPort(t *testing.T) {
	rig := harness.Start(t, harness.Options{})
	direct := hostOf(t, rig.URL)
	relayURL := rig.Relay(t)
	if rig.URL != "" || rig.Relay(t) != relayURL {
		t.Fatalf("after Relay the rig still has a listener %q, or Relay is not repeatable", rig.URL)
	}
	if c, err := net.DialTimeout("tcp", direct, time.Second); err == nil {
		_ = c.Close()
		t.Errorf("the daemon still listens on %s after Relay", direct)
	}
	cfg, err := os.ReadFile(rig.Layout.Config)
	if err != nil || !strings.Contains(string(cfg), relayURL) {
		t.Errorf("config.json does not name the relay (%v)", err)
	}
	owner := rig.PairOwner(t)
	if h := callHello(t, owner.Client); h.Member.Role != "owner" || h.Server.ID != rig.Server.ID() {
		t.Errorf("hello through the relay: role %q server %q", h.Member.Role, h.Server.ID)
	}
	if h := callHello(t, rig.Dial(t, owner)); h.Member.ID != owner.MemberID {
		t.Errorf("a new connection through the relay answered as member %q", h.Member.ID)
	}
	if d := rig.PairMember(t, "viewer"); callHello(t, d.Client).Member.Role != "viewer" {
		t.Error("a viewer paired through the relay did not get the viewer role")
	}
}

func TestHarness_StubsVisibleToChildNotToTestProcess(t *testing.T) {
	const name = "harnessstub"
	stubs := harness.NewStubs(t).Add(name, testkit.StubSpec{Stdout: "stub-output"})
	run := func(env []string) (string, error) {
		line := name
		shell := []string{"sh", "-c", line}
		if runtime.GOOS == "windows" {
			shell = []string{"cmd", "/c", line}
		}
		cmd := exec.Command(shell[0], shell[1:]...)
		cmd.Env = env
		out, err := cmd.Output()
		return string(out), err
	}
	out, err := run(stubs.Env(nil))
	if err != nil || !strings.Contains(out, "stub-output") {
		t.Fatalf("the child did not run the stub: %q %v", out, err)
	}
	if calls := stubs.Calls(name); len(calls) != 1 {
		t.Errorf("the stub recorded %d calls, want 1", len(calls))
	}
	if _, err := exec.LookPath(name); err == nil {
		t.Error("the test process sees the stub")
	}
	if _, err := run(nil); err == nil {
		t.Error("a child with the plain environment ran the stub")
	}
	t.Run("install", func(t *testing.T) {
		harness.NewStubs(t).Add(name, testkit.StubSpec{}).Install()
		if _, err := exec.LookPath(name); err != nil {
			t.Errorf("after Install the process does not see the stub: %v", err)
		}
	})
	if _, err := exec.LookPath(name); err == nil {
		t.Error("Install outlived its test")
	}
}

func TestHarness_SecretScanFailsOnLeak(t *testing.T) {
	rig := harness.Start(t, harness.Options{})
	rig.PairOwner(t)
	clean := &recorder{}
	rig.ScanSecrets(clean)
	if len(clean.msgs) != 0 {
		t.Fatalf("a clean rig fails the scan: %v", clean.msgs)
	}
	rig.Stop(t) // runs the scan against t: clean so far

	leak := rig.Secrets.New(t, "deliberate leak")
	rig.Logs.Logger().Info("oops", "value", leak)
	f, err := os.OpenFile(rig.Layout.Log, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(leak + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	dirty := &recorder{}
	rig.ScanSecrets(dirty)
	report := strings.Join(dirty.msgs, "\n")
	for _, want := range []string{"captured log", "daemon log", "deliberate leak"} {
		if !strings.Contains(report, want) {
			t.Errorf("the scan report lacks %q: %s", want, report)
		}
	}
	if strings.Contains(report, leak) {
		t.Error("the scan report prints the secret value")
	}
}

func TestHarness_BaselineReportsALeakedGoroutine(t *testing.T) {
	base := harness.NewBaseline()
	base.Wait = 50 * time.Millisecond
	stop := make(chan struct{})
	go func() { <-stop }()
	rec := &recorder{}
	base.Check(rec)
	if len(rec.msgs) != 1 || !strings.Contains(rec.msgs[0], "goroutines running") {
		t.Errorf("a leaked goroutine was not reported: %v", rec.msgs)
	}
	close(stop)
	base.Wait = harness.Wait
	base.Check(t)
}

func TestHarness_ReachesThisComputerOnly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dial := http.DefaultTransport.(*http.Transport).DialContext
	c, err := dial(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("a listener on this computer: %v", err)
	}
	_ = c.Close()
	// A name and an address that exist nowhere, so a missing guard reaches nobody either.
	for _, addr := range []string{"host.invalid:443", "192.0.2.1:443"} {
		if c, err := dial(t.Context(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "this computer only") {
			t.Errorf("dial %s: connection %v, error %v, want the refusal of the harness", addr, c, err)
		}
	}
}
