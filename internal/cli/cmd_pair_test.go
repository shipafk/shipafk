package cli_test

import (
	"bytes"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
)

// S37: `<cli> pair` is registered by cmd_pair.go. It takes no arguments and no flags (the
// slice names none), so the pairing secret only ever arrives over the control socket,
// never through argv. The end to end run against a daemon is in
// internal/daemon/wire_pair_test.go.

func mustListPair(t *testing.T) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"help"}, &out, &errOut); code != 0 {
		t.Fatalf("help exited %d: %s", code, errOut.String())
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "pair" {
			return
		}
	}
	t.Fatalf("help does not list the pair command:\n%s", out.String())
}

func TestF06_A1_pairCommandIsRegisteredAndListedInHelp(t *testing.T) {
	mustListPair(t)
}

func TestF06_A1_pairTakesNoArgumentsOrFlags(t *testing.T) {
	mustListPair(t)
	for _, args := range [][]string{{"extra"}, {"--member"}, {"--token", "x"}} {
		var out, errOut bytes.Buffer
		if code := cli.Main(append([]string{"pair"}, args...), &out, &errOut); code != 2 {
			t.Errorf("pair %q exited %d, want 2 (usage error)", args, code)
		}
		if strings.Contains(out.String(), brand.URLScheme+"://") {
			t.Errorf("pair %q printed a pairing string", args)
		}
	}
}

func TestF06_A1_pairWithoutARunningDaemonFailsAndPrintsNoString(t *testing.T) {
	mustListPair(t)
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "pair")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
		t.Setenv(k, v)
	}
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"pair"}, &out, &errOut); code != 1 {
		t.Errorf("pair without a daemon exited %d, want 1", code)
	}
	if strings.Contains(out.String(), brand.URLScheme+"://") {
		t.Error("pair without a daemon printed a pairing string")
	}
	if errOut.Len() == 0 {
		t.Error("pair without a daemon printed no reason on stderr")
	}
}
