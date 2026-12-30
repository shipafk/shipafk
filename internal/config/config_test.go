package config_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/feature"
)

// wantMode checks the permission bits; Windows has none to check (owner-only ACLs are the
// windows package's job), so the check does nothing there.
func wantMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Base(path), err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != want {
		t.Errorf("%s has mode %04o, want %04o", filepath.Base(path), fi.Mode().Perm(), want)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func rawKeys(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s is not a JSON object: %v", filepath.Base(path), err)
	}
	return m
}

// CONFIG-KEYS: workspace root ~/workspaces, the two brand relays in order,
// update check on, hosted off.
func TestF05_B_configDefaultsFromConfigKeys(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "u")
	got := config.Default(home)
	if want := filepath.Join(home, "workspaces"); got.WorkspaceRoot != want {
		t.Errorf("WorkspaceRoot = %q, want %q", got.WorkspaceRoot, want)
	}
	if want := []string{brand.DefaultRelayURL, brand.SecondRelayURL}; !reflect.DeepEqual(got.Relays(), want) {
		t.Errorf("Relays() = %q, want the brand relays %q", got.Relays(), want)
	}
	if !got.UpdateCheck {
		t.Error("UpdateCheck default is false, want true")
	}
	if got.Hosted {
		t.Error("Hosted default is true, want false")
	}
}

func TestF05_B_configSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	want := config.Default(t.TempDir())
	want.WorkspaceRoot = filepath.Join(t.TempDir(), "ws")
	want.SetRelays("wss://relay.example.invalid/custom")
	want.UpdateCheck = false
	want.Hosted = true
	if err := config.Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := config.Load(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %+v, %v; want %+v", got, err, want)
	}
	m := rawKeys(t, path)
	if m["workspace_root"] != want.WorkspaceRoot || m["relay_url"] != want.RelayURL ||
		m["update_check"] != false || m["hosted"] != true {
		t.Errorf("file keys = %v, want workspace_root, relay_url, update_check, hosted as set", m)
	}
}

// The named test of the slice: a closed key set (an unknown key is an error that names it),
// an atomic write (no temp file left, old content replaced whole) and mode 0600.
func TestF05_B_configRejectsUnknownKeysAtomicWrite0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	c := config.Default(t.TempDir())

	if err := config.Save(path, c); err != nil {
		t.Fatalf("Save: %v", err)
	}
	wantMode(t, path, 0o600)
	if got := names(t, dir); !reflect.DeepEqual(got, []string{"config.json"}) {
		t.Errorf("directory after Save = %v, want only config.json (no temp file)", got)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("Load of a saved file: %v", err)
	}

	// An unknown key, built at run time, is an error and the error names it.
	unknown := "no_such_key_q7"
	m := rawKeys(t, path)
	m[unknown] = true
	b, _ := json.Marshal(m)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), unknown) {
		t.Fatalf("Load with unknown key %q = %v, want an error naming it", unknown, err)
	}

	// Saving over the bad file replaces it whole, with no leftover.
	if err := config.Save(path, c); err != nil {
		t.Fatalf("Save over a bad file: %v", err)
	}
	if got, err := config.Load(path); err != nil || got != c {
		t.Errorf("Load after re-Save = %+v, %v; want %+v", got, err, c)
	}
	if _, ok := rawKeys(t, path)[unknown]; ok {
		t.Errorf("re-Save kept the unknown key %q", unknown)
	}
	wantMode(t, path, 0o600)
	if got := names(t, dir); !reflect.DeepEqual(got, []string{"config.json"}) {
		t.Errorf("directory after re-Save = %v, want only config.json", got)
	}
}

func TestF05_B_configSaveReplacesLooseModeWith0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(path, config.Default(t.TempDir())); err != nil {
		t.Fatalf("Save: %v", err)
	}
	wantMode(t, path, 0o600)
}

func TestF05_B_configSaveCreatesMissingParentWith0700(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "data", "nested", "config.json")
	if err := config.Save(path, config.Default(t.TempDir())); err != nil {
		t.Fatalf("Save: %v", err)
	}
	wantMode(t, filepath.Join(base, "data"), 0o700)
	wantMode(t, filepath.Dir(path), 0o700)
	wantMode(t, path, 0o600)
}

// A failed Save leaves nothing behind: the target here is a non-empty directory, so the
// final rename must fail, and the temp file written before it must be removed.
func TestF05_B_configSaveFailureLeavesNoTempFile(t *testing.T) {
	if err := config.Save(filepath.Join(t.TempDir(), "config.json"), config.Default(t.TempDir())); err != nil {
		t.Fatalf("Save to a good path: %v", err)
	}
	base := t.TempDir()
	target := filepath.Join(base, "config.json")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(target, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(target, config.Default(t.TempDir())); err == nil {
		t.Fatal("Save over a non-empty directory succeeded")
	}
	if got := names(t, base); !reflect.DeepEqual(got, []string{"config.json"}) {
		t.Errorf("directory after failed Save = %v, want only config.json", got)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("failed Save disturbed the target: %v", err)
	}
}

func TestF05_B_configMalformedFilesRejected(t *testing.T) {
	control := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(control, config.Default(t.TempDir())); err != nil {
		t.Fatalf("Save of a valid file: %v", err)
	}
	if _, err := config.Load(control); err != nil {
		t.Fatalf("Load of a valid file: %v", err)
	}
	for name, body := range map[string]string{
		"truncated JSON":  `{"hosted": tr`,
		"not an object":   `[]`,
		"wrong type":      `{"hosted": "yes"}`,
		"wrong type text": `{"workspace_root": 7}`,
		"empty file":      ``,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err == nil {
				t.Errorf("Load accepted %q", body)
			}
		})
	}
}

func TestF05_B_configFeaturesRoundTripAndCompare(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	want := config.Default(t.TempDir())
	// The field's type is unexported, so a built string is set through reflect.
	reflect.ValueOf(&want.Features).Elem().SetString("git,sessions," + string(feature.Agent) + ",from-a-newer-program")
	if err := config.Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	names := []any{"git", "sessions", string(feature.Agent), "from-a-newer-program"}
	if got := rawKeys(t, path)["features"]; !reflect.DeepEqual(got, names) {
		t.Errorf("features in the file = %#v, want the array %v", got, names)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got != want {
		t.Errorf("Load = %+v, want %+v", got, want)
	}
	again, err := config.Load(path)
	if err != nil || again != got {
		t.Errorf("two loads of one file = %+v, %v; want equal configs", again, err)
	}
	wantNames := []string{"git", "sessions", string(feature.Agent), "from-a-newer-program"}
	if !reflect.DeepEqual(got.FeatureNames(), wantNames) {
		t.Errorf("FeatureNames = %v, want %v", got.FeatureNames(), wantNames)
	}
}

func TestF05_B_configWithoutFeaturesLoadsNone(t *testing.T) {
	for name, body := range map[string]string{
		"no key": `{}`,
		"null":   `{"features": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := c.FeatureNames(); got != nil {
				t.Errorf("FeatureNames = %v, want nil: the file has no list", got)
			}
			if err := config.Save(path, c); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if _, ok := rawKeys(t, path)["features"]; ok {
				t.Error("a features list was written, want the key omitted")
			}
		})
	}
}

// An empty list turns everything off, and no list turns everything on, so saving must not
// make one of the other.
func TestF05_B_configKeepsAnEmptyFeaturesList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"features": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := c.FeatureNames(); got == nil || len(got) != 0 {
		t.Errorf("FeatureNames = %#v, want an empty list", got)
	}
	if err := config.Save(path, c); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := rawKeys(t, path)["features"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("features in the file = %#v, want []", got)
	}
}

func TestF05_B_configRejectsBadFeatures(t *testing.T) {
	for name, body := range map[string]string{
		"not a list":     `{"features": "git"}`,
		"not strings":    `{"features": [1]}`,
		"empty name":     `{"features": [""]}`,
		"null entry":     `{"features": [null]}`,
		"upper case":     `{"features": ["Git"]}`,
		"space":          `{"features": [" git"]}`,
		"comma":          `{"features": ["git,sessions"]}`,
		"leading digit":  `{"features": ["1git"]}`,
		"underscore":     `{"features": ["agent_config"]}`,
		"good then bad":  `{"features": ["git", "-x"]}`,
		"trailing space": `{"features": ["git "]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "features") {
				t.Errorf("Load of %s = %v, want an error naming features", body, err)
			}
		})
	}
}

// A relay list and a features list are read from one file together.
func TestF05_B_configFeaturesBesideARelayList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"relay_url": ["wss://a.example.invalid", "wss://b.example.invalid"], "features": ["git"]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.Relays()) != 2 || !reflect.DeepEqual(c.FeatureNames(), []string{"git"}) {
		t.Errorf("relays %v, features %v; want two relays and git", c.Relays(), c.FeatureNames())
	}
}

func TestF05_B_configMissingFileIsNotExist(t *testing.T) {
	_, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a missing file = %v, want an error satisfying fs.ErrNotExist", err)
	}
}
