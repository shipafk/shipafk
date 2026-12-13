//go:build integration

package relay_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-03 AC3: given two relay instances, when one is killed, then daemons and apps reconnect
// to the other within 10 s. RELAY-MULTI: the daemon keeps a control socket to every listed
// relay, the client tries them in pairing order. Real timers; polling with a deadline.
func TestF03_A3_killOneRelayDaemonAndClientReconnectWithin10s(t *testing.T) {
	bin := buildRelay(t)
	a, b := startRelay(t, bin), startRelay(t, bin)
	rig := startWithRelays(t, []string{a.url, b.url}, true)
	owner := rig.PairOwner(t)

	// The daemon is reachable through either instance.
	reachable(t, rig, owner, a.url)
	reachable(t, rig, owner, b.url)

	eps, err := client.Endpoints("", []string{a.url, b.url}, rig.Server.ID())
	if err != nil {
		t.Fatalf("Endpoints: %v", err)
	}
	rec := &recDialer{}
	policy := client.NewEndpointPolicy(client.EndpointConfig{Endpoints: eps, Relay: rec})
	c := dialDevice(t, rig, owner, policy, eps[0].URL)
	hello(t, c, harness.Wait)
	if got := rec.lastBase(); got != a.url {
		t.Fatalf("first connect went through %q, want relay A %q (pairing order)", got, a.url)
	}

	a.kill(t)
	killed := time.Now()
	deadline := killed.Add(10 * time.Second)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, lastErr = c.Call(ctx, "hello", map[string]any{}, nil)
		cancel()
		if lastErr == nil && rec.lastBase() == b.url {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("client not answering hello through relay B within 10 s of killing relay A (last relay %q, last error %v)",
				rec.lastBase(), lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("client answered hello through relay B %v after relay A was killed", time.Since(killed).Round(time.Millisecond))

	// The daemon stays on B: a fresh device connection through B alone works at once.
	fresh := dialDevice(t, rig, owner, client.RelayDialer{}, b.url+"/v1/client/"+rig.Server.ID())
	hello(t, fresh, time.Until(deadline.Add(harness.Wait)))

	// A's death never touched the daemon's control socket on B: it came up once and was
	// neither dropped nor replaced (independent supervisors, no reconnect storm).
	if up, down, repl := b.count("relay: control socket up"), b.count("relay: control socket down"),
		b.count("relay: control socket replaced"); up != 1 || down != 0 || repl != 0 {
		t.Errorf("relay B control socket: up %d, down %d, replaced %d; want 1, 0, 0", up, down, repl)
	}
}

// Duplicate URLs in relay_url collapse: the daemon keeps exactly one control socket per
// instance, so two supervisors never fight over (replace) each other's socket.
func TestF03_A3_duplicateRelayURLsOneControlSocketEach(t *testing.T) {
	bin := buildRelay(t)
	a, b := startRelay(t, bin), startRelay(t, bin)
	rig := startWithRelays(t, []string{a.url, b.url, a.url, b.url}, true)
	owner := rig.PairOwner(t)
	reachable(t, rig, owner, a.url)
	reachable(t, rig, owner, b.url)

	// Observation window for a duplicate supervisor: its first connect would replace the
	// socket within one backoff step (well under 3 s) after the daemon started.
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		if a.count("relay: control socket replaced") > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for name, r := range map[string]*childRelay{"A": a, "B": b} {
		if up, repl := r.count("relay: control socket up"), r.count("relay: control socket replaced"); up != 1 || repl != 0 {
			t.Errorf("relay %s: control socket up %d, replaced %d; want 1 and 0", name, up, repl)
		}
	}
}

// The pairing string carries every configured relay, in the configured order (PROTOCOL 2.5:
// one relay= parameter per URL, in the order the app tries them).
func TestF03_A3_pairingStringListsEveryConfiguredRelayInOrder(t *testing.T) {
	want := []string{"wss://relay-2.example.invalid", "wss://relay-1.example.invalid"}
	rig := startWithRelays(t, want, false)
	owner := rig.PairOwner(t)
	if got := inviteRelays(t, owner); !slices.Equal(got, want) {
		t.Errorf("pairing string relays = %q, want %q", got, want)
	}
}

// The largest relay list (8) of ordinary host names fits the 1,024-byte pairing string.
func TestF03_A3_pairingStringCarriesEightRelaysWithin1024Bytes(t *testing.T) {
	var want []string
	for i := 1; i <= 8; i++ {
		want = append(want, fmt.Sprintf("wss://relay-%d.example.invalid", i))
	}
	rig := startWithRelays(t, want, false)
	owner := rig.PairOwner(t)
	if got := inviteRelays(t, owner); !slices.Equal(got, want) {
		t.Errorf("pairing string relays = %q, want all 8 in order %q", got, want)
	}
}

// inviteRelays calls device.invite and returns the relay= values of the pairing string. The
// string carries a pairing secret: only its length and relay values are ever reported.
func inviteRelays(t *testing.T, dev *harness.Device) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := dev.Client.Call(ctx, "device.invite", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("device.invite: %v", err)
	}
	var res struct {
		InviteURI string `json:"invite_uri"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("device.invite result does not decode")
	}
	if n := len(res.InviteURI); n > 1024 {
		t.Errorf("pairing string is %d bytes, want at most 1,024", n)
	}
	u, err := url.Parse(res.InviteURI)
	if err != nil || !strings.Contains(res.InviteURI, "relay=") && u == nil {
		t.Fatalf("pairing string does not parse as a URL")
	}
	return u.Query()["relay"]
}
