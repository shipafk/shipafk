package testkit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// StubSpec is the fixed behaviour of a stub tool.
type StubSpec struct {
	Stdout string // written to standard output on every call
	Stderr string // written to standard error on every call
	Exit   int    // exit code
}

// StubTool writes an executable called name into dir. Every call prints spec.Stdout and
// spec.Stderr, appends its arguments to a call log (read it with Calls) and exits with
// spec.Exit. The script is sh on Unix and a .cmd file on Windows, so no helper binary has
// to be built. Put dir on PATH with UsePath.
//
// The call log has one line per call with the arguments joined by single spaces, so
// stubs are for tests whose arguments contain no spaces or shell metacharacters. A stub
// with richer behaviour belongs in a helper process (HelperMain).
func StubTool(t testing.TB, dir, name string, spec StubSpec) {
	t.Helper()
	if !plainName(name) {
		t.Fatalf("testkit: %q is not a plain tool name (letters, digits, _ and -)", name)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("testkit: stub dir: %v", err)
	}
	write := func(file, content string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), mode); err != nil {
			t.Fatalf("testkit: writing stub %s: %v", name, err)
		}
	}
	write(name+".out", spec.Stdout, 0o644)
	write(name+".err", spec.Stderr, 0o644)
	write(name+".calls", "", 0o644)
	write(stubFile(name), stubScript(name, spec.Exit), 0o755) // last, so it never runs half written
}

func plainName(name string) bool {
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return name != ""
}

// Calls returns the argument lines the stub name in dir recorded, oldest first, or nil if
// it was never called.
func Calls(t testing.TB, dir, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name+".calls"))
	if err != nil {
		t.Fatalf("testkit: reading the calls of %s: %v", name, err)
	}
	if len(b) == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

// UsePath puts dir first on PATH until the test ends. It cannot be used in a parallel
// test, because it sets an environment variable.
func UsePath(t testing.TB, dir string) {
	t.Helper()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("testkit: path dir: %v", err)
	}
	t.Setenv("PATH", abs+string(os.PathListSeparator)+os.Getenv("PATH"))
}
