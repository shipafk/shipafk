//go:build !windows

package linux_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/platform/linux"
)

// The real runner is exercised with harmless commands only; it never runs systemctl.

func TestF05_A1_defaultRunnerRunsArgumentListsWithoutAShell(t *testing.T) {
	run := linux.DefaultConfig(envOf(nil), "/home/alice").Run
	if run == nil {
		t.Fatal("no command runner")
	}
	out, code, err := run("true")
	if err != nil || code != 0 {
		t.Errorf("true: code %d, err %v, output %q", code, err, out)
	}
	if _, code, err := run("false"); err != nil || code != 1 {
		t.Errorf("false: code %d, err %v, want exit status 1 and no error", code, err)
	}
	if _, _, err := run("no-such-command-for-this-test"); err == nil {
		t.Error("a command that cannot be started returned no error")
	}
	const arg = "a;b $HOME `id` $(id) 'q'"
	out, code, err = run("echo", arg)
	if err != nil || code != 0 || string(out) != arg+"\n" {
		t.Errorf("echo returned %q, code %d, err %v; the argument must arrive unchanged", out, code, err)
	}
}
