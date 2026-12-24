package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
)

// CONFIG-KEYS defaults apply to every key a file omits: update_check stays on, never
// silently off, and an explicit value still wins.
func TestF05_B_configLoadAppliesDefaultsToOmittedKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	got, err := config.Load(write(`{}`))
	if err != nil || got != config.Default(home) {
		t.Fatalf("Load of {} = %+v, %v; want Default %+v", got, err, config.Default(home))
	}

	got, err = config.Load(write(`{"hosted": true}`))
	want := config.Default(home)
	want.Hosted = true
	if err != nil || got != want {
		t.Fatalf("Load of only hosted = %+v, %v; want %+v", got, err, want)
	}
	both := []string{brand.DefaultRelayURL, brand.SecondRelayURL}
	if !got.UpdateCheck || !slices.Equal(got.Relays(), both) {
		t.Errorf("omitted keys lost their defaults: %+v", got)
	}

	got, err = config.Load(write(`{"update_check": false, "workspace_root": "/srv/ws"}`))
	if err != nil || got.UpdateCheck || got.WorkspaceRoot != "/srv/ws" || !slices.Equal(got.Relays(), both) {
		t.Fatalf("explicit values: Load = %+v, %v; want update_check false, workspace_root /srv/ws, default relays", got, err)
	}
}
