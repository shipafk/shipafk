package testkit

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// helperEnv names the helper a re-executed test binary must run instead of its tests.
const helperEnv = "TESTKIT_HELPER"

// HelperFunc is the body of a helper process. It receives the arguments given to
// HelperCommand and returns the process exit code.
type HelperFunc func(args []string) int

// HelperMain is the whole of a package's TestMain when its tests need helper
// processes:
//
//	func TestMain(m *testing.M) {
//		testkit.HelperMain(m, map[string]testkit.HelperFunc{"serve": serve})
//	}
//
// In a normal test run it runs the tests and exits. When the binary was started by
// HelperCommand it runs the named helper instead and exits with its code; an unknown
// name exits 2. It never returns.
func HelperMain(m *testing.M, helpers map[string]HelperFunc) {
	name := os.Getenv(helperEnv)
	if name == "" {
		os.Exit(m.Run())
	}
	os.Unsetenv(helperEnv) // a helper that starts programs must not re-enter this branch
	fn, ok := helpers[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "testkit: no helper named %q\n", name)
		os.Exit(2)
	}
	os.Exit(fn(os.Args[1:]))
}

// HelperCommand returns a command that re-executes the running test binary as the named
// helper (see HelperMain) with args. The caller starts it and should Wait for it. When the
// test ends the helper is killed, and on Unix so is every process it started, so no child
// outlives the test. The command is also bound to t.Context.
func HelperCommand(t testing.TB, name string, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("testkit: cannot find the test binary: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, args...)
	// The race detector sleeps a second before a process that used threads exits; skip
	// that in helpers, which exit often and have nothing left to report.
	race := strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0")
	cmd.Env = append(os.Environ(), helperEnv+"="+name, "GORACE="+race)
	cmd.WaitDelay = 5 * time.Second // bound the wait for output pipes a stray child might hold open
	prepareHelper(cmd)
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Cancel()
		}
	})
	return cmd
}
