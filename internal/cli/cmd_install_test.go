package cli_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/platform"
)

// S35: the install and uninstall commands are registered by cmd_install.go and
// cmd_uninstall.go. These tests replace the registered service manager and master key
// provider and point HOME at a temp directory, so even a wrong implementation could not
// register a real service or touch the real home directory. The install flow itself is
// tested in internal/install through an injected Env.

// safeMachine swaps in a fake service manager and master key provider and a temp HOME for
// the test, and returns the HOME.
func safeMachine(t *testing.T) string {
	t.Helper()
	oldSM, smErr := platform.CurrentServiceManager()
	oldKey, keyErr := platform.CurrentMasterKeyProvider()
	platform.RegisterServiceManager(platform.NewFakeServiceManager())
	platform.RegisterMasterKeyProvider(zeroKey{})
	t.Cleanup(func() {
		if smErr == nil {
			platform.RegisterServiceManager(oldSM)
		} else {
			platform.RegisterServiceManager(nil)
		}
		if keyErr == nil {
			platform.RegisterMasterKeyProvider(oldKey)
		} else {
			platform.RegisterMasterKeyProvider(nil)
		}
	})
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(k, "")
	}
	return home
}

type zeroKey struct{}

func (zeroKey) MasterKey() ([]byte, error) { return make([]byte, 32), nil }

func TestF05_A1_installAndUninstallCommandsAreListedInHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"help"}, &out, &errOut); code != 0 {
		t.Fatalf("help exited %d: %s", code, errOut.String())
	}
	for _, name := range []string{"install", "uninstall"} {
		if !strings.Contains(out.String(), name) {
			t.Errorf("help does not list the %s command:\n%s", name, out.String())
		}
	}
}

func TestF05_A1_installHelpListsEveryFlagOfTheSynopsis(t *testing.T) {
	safeMachine(t)
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"install", "--help"}, &out, &errOut); code != 0 {
		t.Fatalf("install --help exited %d, stderr %q, want 0", code, errOut.String())
	}
	if want := "Usage: " + brand.CLIBinary + " install"; !strings.Contains(out.String(), want) {
		t.Errorf("install --help prints %q, want it to hold %q", out.String(), want)
	}
	for _, f := range []string{"workspace-root", "relay", "direct-domain", "tls-cert", "tls-key", "behind-proxy", "force-root"} {
		if !strings.Contains(out.String(), f) {
			t.Errorf("install --help does not list --%s:\n%s", f, out.String())
		}
	}
}

func TestF05_edge_uninstallHelpListsKeepData(t *testing.T) {
	safeMachine(t)
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"uninstall", "--help"}, &out, &errOut); code != 0 {
		t.Fatalf("uninstall --help exited %d, stderr %q, want 0", code, errOut.String())
	}
	if want := "Usage: " + brand.CLIBinary + " uninstall"; !strings.Contains(out.String(), want) {
		t.Errorf("uninstall --help prints %q, want it to hold %q", out.String(), want)
	}
	if !strings.Contains(out.String(), "keep-data") {
		t.Errorf("uninstall --help does not list --keep-data:\n%s", out.String())
	}
}

// SPEC 6.6: --direct-domain HOST | --tls-cert F --tls-key F: the certificate and its key
// come as a pair. D-57 (b) withdrew "the domain excludes the certificate" (the domain then
// names only the public host of the pairing string), so that case became "behind proxy
// and certificate" (the proxy terminates TLS). Each case must fail as a usage error of the
// command itself (stderr names the problem), not as an unknown command.
func TestF05_A1_installRejectsIncompleteOrConflictingDirectFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		hint string // text the usage error must hold
	}{
		{"cert without key", []string{"install", "--tls-cert", "c.pem"}, "tls"},
		{"key without cert", []string{"install", "--tls-key", "k.pem"}, "tls"},
		{"behind proxy and certificate", []string{"install", "--behind-proxy", "--tls-cert", "c.pem", "--tls-key", "k.pem"}, "behind-proxy"},
		{"unknown flag", []string{"install", "--no-such-flag"}, "no-such-flag"},
		{"uninstall unknown flag", []string{"uninstall", "--no-such-flag"}, "no-such-flag"},
		{"uninstall extra arguments", []string{"uninstall", "--keep-data", "extra"}, "extra"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := safeMachine(t)
			var out, errOut bytes.Buffer
			code := cli.Main(c.args, &out, &errOut)
			if code != 2 || strings.Contains(errOut.String(), "unknown command") || !strings.Contains(errOut.String(), c.hint) {
				t.Errorf("%v exited %d, stderr %q; want the command's own usage error 2 naming %q", c.args, code, errOut.String(), c.hint)
			}
			if left, _ := os.ReadDir(home); len(left) != 0 {
				t.Errorf("%v left %d entries in HOME, want a usage error before any work", c.args, len(left))
			}
		})
	}
}
