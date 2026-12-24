package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
)

// S47 (F-03 AC3, RELAY-MULTI): relay_url may be one string (unchanged) or a list of URLs in
// the order the app tries them; duplicates collapse; at most 8 distinct URLs, more is a
// config error.

func writeRelayConfig(t *testing.T, relay any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"relay_url": relay})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func relayN(n int) []string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("wss://relay-%d.example.invalid", i))
	}
	return out
}

func TestF03_A3_relayURLSingleStringStaysValid(t *testing.T) {
	c, err := config.Load(writeRelayConfig(t, "wss://relay-1.example.invalid"))
	if err != nil {
		t.Fatalf("Load single relay_url string: %v", err)
	}
	if got, want := c.Relays(), []string{"wss://relay-1.example.invalid"}; !slices.Equal(got, want) {
		t.Errorf("Relays() = %q, want %q", got, want)
	}
}

func TestF03_A3_relayURLDefaultAndEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(p)
	if err != nil {
		t.Fatalf("Load {}: %v", err)
	}
	both := []string{brand.DefaultRelayURL, brand.SecondRelayURL}
	if got := c.Relays(); !slices.Equal(got, both) {
		t.Errorf("missing relay_url: Relays() = %q, want the brand relays %q", got, both)
	}
	if got := config.Default(t.TempDir()).Relays(); !slices.Equal(got, both) {
		t.Errorf("Default().Relays() = %q, want %q", got, both)
	}
	c, err = config.Load(writeRelayConfig(t, nil))
	if err != nil {
		t.Fatalf("Load relay_url null: %v", err)
	}
	if got := c.Relays(); !slices.Equal(got, both) {
		t.Errorf("null relay_url: Relays() = %q, want %q", got, both)
	}
	// One string means exactly that relay, the default one included.
	c, err = config.Load(writeRelayConfig(t, brand.DefaultRelayURL))
	if err != nil {
		t.Fatalf("Load one relay_url: %v", err)
	}
	if got, want := c.Relays(), []string{brand.DefaultRelayURL}; !slices.Equal(got, want) {
		t.Errorf("one relay_url string: Relays() = %q, want %q", got, want)
	}
	for _, empty := range []any{"", []string{}} {
		c, err := config.Load(writeRelayConfig(t, empty))
		if err != nil {
			t.Fatalf("Load relay_url %#v: %v", empty, err)
		}
		if got := c.Relays(); len(got) != 0 {
			t.Errorf("relay_url %#v: Relays() = %q, want none (no relay)", empty, got)
		}
	}
}

func TestF03_A3_defaultRelaysAreANewSliceEachTime(t *testing.T) {
	want := []string{brand.DefaultRelayURL, brand.SecondRelayURL}
	first := config.DefaultRelays()
	if !slices.Equal(first, want) {
		t.Fatalf("DefaultRelays() = %q, want %q", first, want)
	}
	first[0] = "wss://changed.example.invalid"
	if got := config.DefaultRelays(); !slices.Equal(got, want) {
		t.Errorf("DefaultRelays() after a caller changed its slice = %q, want %q", got, want)
	}
}

func TestF03_A3_setRelaysReplacesTheWholeList(t *testing.T) {
	n := relayN(3)
	c := config.Default(t.TempDir())
	c.SetRelays(n...)
	if got := c.Relays(); !slices.Equal(got, n) {
		t.Fatalf("Relays() = %q, want %q", got, n)
	}
	c.SetRelays(n[2])
	if got := c.Relays(); !slices.Equal(got, n[2:]) {
		t.Errorf("after one relay: Relays() = %q, want %q", got, n[2:])
	}
	one := config.Default(t.TempDir())
	one.SetRelays(n[2])
	other := config.Default(t.TempDir())
	other.WorkspaceRoot = one.WorkspaceRoot
	other.SetRelays(n[2], n[2])
	if one != other {
		t.Errorf("a repeated relay is not collapsed: %+v and %+v", one, other)
	}
	c.SetRelays()
	if got := c.Relays(); len(got) != 0 || c.RelayURL != "" {
		t.Errorf("after no relay: Relays() = %q, RelayURL %q; want none", got, c.RelayURL)
	}
}

func TestF03_A3_relayURLListLoadsInOrder(t *testing.T) {
	want := []string{"wss://relay-2.example.invalid", "wss://relay-1.example.invalid", "ws://127.0.0.1:4242"}
	c, err := config.Load(writeRelayConfig(t, want))
	if err != nil {
		t.Fatalf("Load relay_url list: %v", err)
	}
	if got := c.Relays(); !slices.Equal(got, want) {
		t.Errorf("Relays() = %q, want %q in file order", got, want)
	}
}

func TestF03_A3_relayURLDuplicatesCollapsed(t *testing.T) {
	a, b := "wss://relay-1.example.invalid", "wss://relay-2.example.invalid"
	c, err := config.Load(writeRelayConfig(t, []string{a, a, b, a, b}))
	if err != nil {
		t.Fatalf("Load relay_url with duplicates: %v", err)
	}
	if got, want := c.Relays(), []string{a, b}; !slices.Equal(got, want) {
		t.Errorf("Relays() = %q, want %q (first occurrence kept, order kept)", got, want)
	}
}

func TestF03_A3_relayURLMoreThanEightIsConfigError(t *testing.T) {
	c, err := config.Load(writeRelayConfig(t, relayN(8)))
	if err != nil {
		t.Fatalf("Load 8 relays: %v, want accepted", err)
	}
	if got := c.Relays(); !slices.Equal(got, relayN(8)) {
		t.Errorf("8 relays: Relays() = %q, want %q", got, relayN(8))
	}
	if _, err := config.Load(writeRelayConfig(t, relayN(9))); err == nil {
		t.Error("Load 9 distinct relays: nil error, want a config error (at most 8)")
	}
}

func TestF03_A3_relayURLWrongTypesRefused(t *testing.T) {
	for _, bad := range []any{[]any{1}, []any{"wss://relay-1.example.invalid", true}, map[string]string{"a": "b"}, 7} {
		if _, err := config.Load(writeRelayConfig(t, bad)); err == nil {
			t.Errorf("Load relay_url %#v: nil error, want refused", bad)
		}
	}
}

func TestF03_A3_relayURLListSurvivesSaveAndLoad(t *testing.T) {
	want := relayN(3)
	c, err := config.Load(writeRelayConfig(t, want))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(p, c); err != nil {
		t.Fatalf("Save: %v", err)
	}
	back, err := config.Load(p)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if got := back.Relays(); !slices.Equal(got, want) {
		t.Errorf("after Save and Load: Relays() = %q, want %q", got, want)
	}
}
