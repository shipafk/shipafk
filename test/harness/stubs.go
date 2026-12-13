package harness

import (
	"os"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
)

// Stubs is a temp directory of stub executables (git, gh or other external tools), written
// at run time by testkit.StubTool: sh scripts on Unix, .cmd files on Windows.
type Stubs struct {
	Dir string
	t   testing.TB
}

// NewStubs makes an empty stub directory under t.TempDir.
func NewStubs(t testing.TB) *Stubs {
	t.Helper()
	return &Stubs{Dir: t.TempDir(), t: t}
}

// Add writes the stub name with a fixed behaviour.
func (s *Stubs) Add(name string, spec testkit.StubSpec) *Stubs {
	s.t.Helper()
	testkit.StubTool(s.t, s.Dir, name, spec)
	return s
}

// Calls returns the argument lines the stub recorded, oldest first.
func (s *Stubs) Calls(name string) []string {
	s.t.Helper()
	return testkit.Calls(s.t, s.Dir, name)
}

// Env returns base (nil: the test process environment) with the stub directory first on
// PATH, for exec.Cmd.Env of a child process. The test process itself does not see the
// stubs.
func (s *Stubs) Env(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+1)
	path := ""
	for _, kv := range base {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") {
			path = v
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PATH="+s.Dir+string(os.PathListSeparator)+path)
}

// Install puts the stub directory first on PATH of the whole process until the test
// ends, which is the environment the in-process daemon and its children inherit. The test
// process sees the stubs too, and the test cannot run in parallel.
func (s *Stubs) Install() {
	s.t.Helper()
	testkit.UsePath(s.t, s.Dir)
}
