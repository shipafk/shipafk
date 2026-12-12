package darwin_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform/darwin"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
)

type keychainFixture struct {
	state   string
	cfg     darwin.Config
	secrets *testkit.Secrets
	logs    *testkit.Capture
}

func newKeychainFixture(t *testing.T) *keychainFixture {
	t.Helper()
	f := &keychainFixture{state: t.TempDir(), secrets: testkit.NewSecrets()}
	f.logs = f.secrets.NewCapture()
	f.cfg = darwin.Config{
		Home:      t.TempDir(),
		UID:       501,
		Euid:      501,
		Security:  fakeTool(t, "security", f.state),
		Launchctl: fakeTool(t, "launchctl", f.state),
		Logger:    f.logs.Logger(),
	}
	return f
}

func (f *keychainFixture) provider() *darwin.KeychainProvider {
	return darwin.NewKeychainProvider(f.cfg)
}

// keyForms are the encodings of b a provider could put on a command line or in the
// environment by mistake.
func keyForms(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return []string{
		string(b),
		hex.EncodeToString(b),
		strings.ToUpper(hex.EncodeToString(b)),
		base64.StdEncoding.EncodeToString(b),
		base64.RawStdEncoding.EncodeToString(b),
		base64.URLEncoding.EncodeToString(b),
		base64.RawURLEncoding.EncodeToString(b),
	}
}

// register adds every form of b to the fixture's secrets for the log and error scans.
func (f *keychainFixture) register(t *testing.T, label string, b []byte) {
	t.Helper()
	for _, s := range keyForms(b) {
		if len(s) >= testkit.MinSecretLen {
			f.secrets.Add(t, label, s)
		}
	}
}

// assertNotOnArgvOrEnv fails if any recorded tool run carried a form of b in an argument
// or an environment variable.
func assertNotOnArgvOrEnv(t *testing.T, calls []invocation, what string, b []byte) {
	t.Helper()
	for i, c := range calls {
		for _, form := range keyForms(b) {
			for _, a := range c.Args {
				if strings.Contains(a, form) {
					t.Errorf("call %d (%s): %s appears in an argument", i, c.Tool, what)
				}
			}
			for _, e := range c.Env {
				if strings.Contains(e, form) {
					t.Errorf("call %d (%s): %s appears in the environment", i, c.Tool, what)
				}
			}
		}
	}
}

// itemCommands counts the add and delete commands the fake security saw, on argv or stdin.
func itemCommands(calls []invocation) (adds, deletes int) {
	for _, c := range calls {
		if c.Tool != "security" {
			continue
		}
		text := strings.Join(c.Args, " ") + "\n" + c.Stdin
		adds += strings.Count(text, "add-generic-password")
		deletes += strings.Count(text, "delete-generic-password")
	}
	return adds, deletes
}

// assertNoFilesUnder fails if dir holds any regular file: the master key has no file
// fallback on macOS.
func assertNoFilesUnder(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("file %s written under the home directory; the master key has no file fallback", p)
		}
		return nil
	})
}

func TestF05_A1_keychainProviderDrivesSecurityCliThroughStdinNotArgv(t *testing.T) {
	f := newKeychainFixture(t)
	key, err := f.provider().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey on an empty keychain: %v", err)
	}
	f.register(t, "master key", key)
	if len(key) != secret.MasterKeySize {
		t.Fatalf("master key is %d bytes, want %d", len(key), secret.MasterKeySize)
	}
	if bytes.Equal(key, make([]byte, len(key))) {
		t.Fatalf("master key is all zero")
	}

	items := readKeychain(t, f.state)
	if len(items) != 1 {
		t.Fatalf("keychain holds %d items after the first MasterKey, want 1", len(items))
	}
	if items[0].Label != brand.KeychainLabel {
		t.Errorf("keychain item label = %q, want brand.KeychainLabel %q", items[0].Label, brand.KeychainLabel)
	}
	stored := items[0].Password
	f.register(t, "stored item", stored)

	calls := readCalls(t, f.state)
	assertNotOnArgvOrEnv(t, calls, "the master key", key)
	assertNotOnArgvOrEnv(t, calls, "the stored keychain password", stored)
	viaStdin := false
	for _, c := range calls {
		if c.Tool != "security" {
			continue
		}
		if contains(c.Args, "add-generic-password") {
			t.Errorf("add-generic-password run on the argument list %q; it must go through security -i on stdin", c.Args)
		}
		if contains(c.Args, "-i") && strings.Contains(c.Stdin, "add-generic-password") {
			viaStdin = true
		}
	}
	if !viaStdin {
		t.Errorf("the key was not written with add-generic-password through the stdin of security -i")
	}

	again, err := f.provider().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey with the item present: %v", err)
	}
	if !bytes.Equal(again, key) {
		t.Errorf("a second provider returned a different master key")
	}
	if n := len(readKeychain(t, f.state)); n != 1 {
		t.Errorf("keychain holds %d items after the second MasterKey, want 1", n)
	}
	if adds, deletes := itemCommands(readCalls(t, f.state)); adds != 1 || deletes != 0 {
		t.Errorf("security saw %d add and %d delete commands, want 1 and 0", adds, deletes)
	}
	assertNotOnArgvOrEnv(t, readCalls(t, f.state), "the master key", key)
	assertNoFilesUnder(t, f.cfg.Home)
	f.logs.AssertNoSecrets(t)
}

func TestF05_A1_lockedOrUnavailableKeychainReportedNoPlaintextFallback(t *testing.T) {
	cases := []struct {
		name   string
		seeded bool   // an item exists before the failure
		mode   string // fake security mode; "" with missing means the tool is absent
		absent bool
	}{
		{name: "locked with the item present", seeded: true, mode: "locked"},
		{name: "locked before any item exists", mode: "locked"},
		{name: "no default keychain", mode: "nokeychain"},
		{name: "security tool missing", absent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKeychainFixture(t)
			var before []kcItem
			if tc.seeded {
				key, err := f.provider().MasterKey()
				if err != nil {
					t.Fatalf("seeding MasterKey: %v", err)
				}
				f.register(t, "master key", key)
				before = readKeychain(t, f.state)
			}
			nCalls := len(readCalls(t, f.state))
			if tc.mode != "" {
				setMode(t, f.state, tc.mode)
			}
			if tc.absent {
				f.cfg.Security = filepath.Join(t.TempDir(), "no-such-security")
			}

			key, err := f.provider().MasterKey()
			if err == nil {
				f.register(t, "returned key", key)
				t.Fatalf("MasterKey = %d bytes and nil error, want an error", len(key))
			}
			if key != nil {
				t.Errorf("MasterKey returned %d bytes beside the error", len(key))
			}
			if !errors.Is(err, darwin.ErrKeychainUnavailable) {
				t.Errorf("MasterKey error = %v, want one wrapping darwin.ErrKeychainUnavailable", err)
			}
			f.secrets.AssertAbsent(t, "MasterKey error", []byte(err.Error()))

			after := readCalls(t, f.state)[nCalls:]
			if adds, deletes := itemCommands(after); adds != 0 || deletes != 0 {
				t.Errorf("after the failure security saw %d add and %d delete commands, want none (never replace or create a key the keychain could not confirm)", adds, deletes)
			}
			if got := readKeychain(t, f.state); len(got) != len(before) || (len(before) > 0 && !bytes.Equal(got[0].Password, before[0].Password)) {
				t.Errorf("keychain items changed by a failed MasterKey")
			}
			assertNoFilesUnder(t, f.cfg.Home)
			f.logs.AssertNoSecrets(t)
		})
	}
}

func TestF05_A1_keychainItemOfWrongSizeIsAnErrorAndNeverReplaced(t *testing.T) {
	f := newKeychainFixture(t)
	key, err := f.provider().MasterKey()
	if err != nil {
		t.Fatalf("seeding MasterKey: %v", err)
	}
	f.register(t, "master key", key)
	items := readKeychain(t, f.state)
	if len(items) != 1 {
		t.Fatalf("keychain holds %d items, want 1", len(items))
	}
	corrupt := []byte("corrupt-item-text")
	f.secrets.Add(t, "corrupt item", string(corrupt))
	items[0].Password = corrupt
	writeKeychain(t, f.state, items)
	nCalls := len(readCalls(t, f.state))

	got, err := f.provider().MasterKey()
	if err == nil {
		t.Fatalf("MasterKey over a corrupt item = %d bytes and nil error, want an error", len(got))
	}
	f.secrets.AssertAbsent(t, "MasterKey error", []byte(err.Error()))
	if adds, deletes := itemCommands(readCalls(t, f.state)[nCalls:]); adds != 0 || deletes != 0 {
		t.Errorf("security saw %d add and %d delete commands over a corrupt item, want none", adds, deletes)
	}
	if after := readKeychain(t, f.state); len(after) != 1 || !bytes.Equal(after[0].Password, corrupt) {
		t.Errorf("the corrupt item was replaced or removed")
	}
	assertNoFilesUnder(t, f.cfg.Home)
	f.logs.AssertNoSecrets(t)
}

// The provider never reads its tool from PATH: a security earlier on PATH is not run.
func TestF05_A1_keychainProviderRunsTheConfiguredToolNotPath(t *testing.T) {
	f := newKeychainFixture(t)
	decoy := t.TempDir()
	testkit.StubTool(t, decoy, "security", testkit.StubSpec{Exit: 1})
	testkit.UsePath(t, decoy)
	if _, err := f.provider().MasterKey(); err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if calls := testkit.Calls(t, decoy, "security"); len(calls) != 0 {
		t.Errorf("security on PATH ran %d times; the provider must run the configured path", len(calls))
	}
	if _, err := os.Stat(f.cfg.Security); err != nil {
		t.Fatalf("configured tool: %v", err)
	}
}
