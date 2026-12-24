package daemon_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/relay"
)

// S45 (F-03 AC1): a daemon with no listener of its own (core, member, ctl, pair and the
// relay module of wire_relay.go at daemon.OrderRelay; no direct or probe listener) dials
// out to a real loopback relay named by relay_url in config.json. A device pairs through
// the committed invite flow (`<cli> pair`, the printed string, pair.complete) and then,
// as the paired device, calls hello; every connection goes through the relay.

// relayDial dials the server through the relay, retrying while the relay reports the
// server offline (the daemon's control socket may still be coming up). The relay allows
// 20 attempts a minute per server and address, so it polls slowly.
func relayDial(t *testing.T, cfg client.Config) *client.Client {
	t.Helper()
	cfg.Dialer = client.RelayDialer{}
	deadline := time.Now().Add(wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		c, err := client.Dial(ctx, cfg)
		cancel()
		if err == nil {
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		if !errors.Is(err, client.ErrServerOffline) || time.Now().After(deadline) {
			t.Fatalf("dial through the relay: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// fixedUsage is a relay.Usage that already counted n bytes for every server.
type fixedUsage int64

func (u fixedUsage) Add(string, time.Time, int64) int64 { return int64(u) }
func (u fixedUsage) Total(string, time.Time) int64      { return int64(u) }

// F-29: the daemon's RelaySource is the relay with the highest used number, with that
// relay's allowance.
func TestF29_relaySourceIsTheRelayWithTheHighestUsedNumber(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	home := shortHome(t)
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
		t.Setenv(k, v)
	}
	l := platform.Paths(runtime.GOOS, os.Getenv, home)
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	start := func(limits relay.Limits) string {
		hs := httptest.NewServer(relay.New(relay.Config{Logger: slog.New(slog.DiscardHandler), Limits: limits}))
		t.Cleanup(hs.Close)
		return "ws" + strings.TrimPrefix(hs.URL, "http")
	}
	low := start(relay.Limits{Usage: fixedUsage(500)})
	high := start(relay.Limits{Usage: fixedUsage(900), AllowanceBytes: 5000, ThrottleKbps: 100})
	cfg, err := json.Marshal(map[string][]string{"relay_url": {low, high}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	sources := make(chan status.RelaySource, 1)
	probe := daemon.Module{Name: "probe-relay-source", Order: daemon.OrderDirect, Init: func(d *daemon.Deps) error {
		src, ok := daemon.Lookup[status.RelaySource](d)
		if !ok {
			return errors.New("no RelaySource")
		}
		sources <- src
		return nil
	}}
	stop := sync.OnceValue(startDaemon(t, coreOpts(l), []daemon.Module{
		coreModule(t), auditModule(t), memberModule(t),
		moduleAt(t, daemon.OrderRelay, "the relay module of wire_relay.go"),
		probe,
	}))
	t.Cleanup(func() { _ = stop() })

	var src status.RelaySource
	select {
	case src = <-sources:
	case <-time.After(wait):
		t.Fatal("the daemon did not start")
	}
	deadline := time.Now().Add(wait)
	for {
		u, ok := src.RelayUse()
		if ok && u.UsedBytes == 900 {
			if u.AllowanceBytes == nil || *u.AllowanceBytes != 5000 {
				t.Fatalf("allowance = %v, want 5000", u.AllowanceBytes)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay use = %+v (known %v), want 900 used", u, ok)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestF03_A1_pairedDeviceHelloThroughRelayDaemonNoListener(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	home := shortHome(t)
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
		t.Setenv(k, v)
	}
	l := platform.Paths(runtime.GOOS, os.Getenv, home)
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}

	// Everything logged by the relay, the app client and the daemon is scanned for the
	// pairing token and the device key that cross the relay.
	sec := testkit.NewSecrets()
	logs := sec.NewCapture()
	hs := httptest.NewServer(relay.New(relay.Config{Logger: logs.Logger()}))
	t.Cleanup(hs.Close)
	relayURL := "ws" + strings.TrimPrefix(hs.URL, "http")
	cfg, err := json.Marshal(map[string]string{"relay_url": relayURL})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	stop := sync.OnceValue(startDaemon(t, coreOpts(l), []daemon.Module{
		coreModule(t), auditModule(t), memberModule(t),
		moduleAt(t, daemon.OrderCtl, "the ctl module of wire_ctl.go"),
		moduleAt(t, daemon.OrderPair, "the pair module of wire_pair.go"),
		moduleAt(t, daemon.OrderRelay, "the relay module of wire_relay.go"),
	}))
	t.Cleanup(func() { _ = stop() })

	p := (&pairCLIRig{}).pair(t)
	sec.Add(t, "pair token", p.info.Token)
	sec.Add(t, "pair token secret", p.secret)
	if len(p.info.Relays) == 0 || p.info.Relays[0] != relayURL {
		t.Fatalf("the pairing string lists relays %v, want the configured %s first", p.info.Relays, relayURL)
	}
	sid := identity.ServerID(ed25519.PublicKey(p.info.Sign))
	pipe := relayURL + "/v1/client/" + sid

	key := coreDeviceKey(t)
	sec.Add(t, "device static private key", string(key.Private))
	pc := relayDial(t, client.Config{
		URL: pipe, Static: key, ServerStatic: p.info.Noise, ServerID: sid,
		PairToken: p.info.Token, AppVersion: "1.0.0", Logger: logs.Logger(),
	})
	app := &pairApp{c: pc, key: key, sign: p256SPKI(t), proof: p256SPKI(t)}
	res := app.mustComplete(t, nil)
	_ = pc.Close()

	dc := relayDial(t, client.Config{
		URL: pipe, Static: key, ServerStatic: p.info.Noise, ServerID: sid,
		DeviceID: res.DeviceID, AppVersion: "1.0.0", Logger: logs.Logger(),
	})
	raw, err := call(dc, "hello", map[string]any{})
	if err != nil {
		t.Fatalf("hello through the relay: %v (code %q)", err, callCode(err))
	}
	var hello struct {
		Server struct {
			ID string `json:"id"`
		} `json:"server"`
		Member struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	if err := json.Unmarshal(raw, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Server.ID != sid || hello.Member.ID != res.MemberID {
		t.Fatalf("hello answered server %q member %q, want %q and %q", hello.Server.ID, hello.Member.ID, sid, res.MemberID)
	}

	_ = dc.Close()
	if err := stop(); err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	daemonLog, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatalf("daemon log: %v", err)
	}
	sec.AssertAbsent(t, "daemon log", daemonLog)
	logs.AssertNoSecrets(t)
}
