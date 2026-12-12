package testkit

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStubTool_PrintsRecordsAndExits(t *testing.T) {
	dir := t.TempDir()
	StubTool(t, dir, "fakegit", StubSpec{Stdout: "out line\n", Stderr: "err line\n", Exit: 3})
	UsePath(t, dir)
	if got := Calls(t, dir, "fakegit"); got != nil {
		t.Fatalf("calls before any call = %v", got)
	}

	cmd := exec.Command("fakegit", "status", "--short")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var ee *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("err = %v, want exit code 3", err)
	}
	if got := strings.ReplaceAll(stdout.String(), "\r\n", "\n"); got != "out line\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := strings.ReplaceAll(stderr.String(), "\r\n", "\n"); got != "err line\n" {
		t.Fatalf("stderr = %q", got)
	}

	_ = exec.Command("fakegit").Run() // a call without arguments is still a call
	got := Calls(t, dir, "fakegit")
	if len(got) != 2 || got[0] != "status --short" || got[1] != "" {
		t.Fatalf("calls = %q, want [status --short, empty]", got)
	}
}

func TestStubTool_ExitZeroSucceedsAndEmptyOutputIsEmpty(t *testing.T) {
	dir := t.TempDir()
	StubTool(t, dir, "quiet", StubSpec{})
	UsePath(t, dir)
	out, err := exec.Command("quiet", "x").CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestStubTool_StubBeatsTheInstalledTool(t *testing.T) {
	dir := t.TempDir()
	StubTool(t, dir, "git", StubSpec{Stdout: "stub\n"})
	UsePath(t, dir)
	p, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(p) != dir {
		t.Fatalf("git resolves to %s, not the stub in %s", p, dir)
	}
}

func TestStubTool_UsePathIsRestoredWhenTheTestEnds(t *testing.T) {
	before := os.Getenv("PATH")
	t.Run("inner", func(t *testing.T) {
		UsePath(t, t.TempDir())
		if os.Getenv("PATH") == before {
			t.Fatal("PATH was not changed")
		}
	})
	if os.Getenv("PATH") != before {
		t.Fatal("PATH leaked out of the test")
	}
}

func TestStubTool_PlainName(t *testing.T) {
	for _, ok := range []string{"git", "gh", "rg", "my-tool_2"} {
		if !plainName(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "a.b", "../x", "a b", `a"b`, "a/b", "a;b"} {
		if plainName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
