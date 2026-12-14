//go:build integration

package echo_test

import (
	"bufio"
	"fmt"
	"os"
	"testing"
)

// On Unix the terminal the test opens runs this test binary as its "shell" (the S49b and
// S62 technique): the daemon spawner resolves $SHELL, the test points it at os.Executable
// and sets childEnv, and TestMain turns the process into the echo child below. Windows
// uses cmd instead (shell_windows_test.go). The name carries no brand prefix, so the
// spawner's environment filter passes it on.
const childEnv = "ECHO_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "" {
		os.Exit(m.Run())
	}
	// Answer every input line at once with "ok:" and the line. The PTY's own echo of the
	// typed line carries no "ok:" prefix, so only this answer completes a sample. The
	// child ends when the PTY closes its input.
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Printf("ok:%s\n", sc.Text())
	}
	os.Exit(0)
}
