//go:build integration

package reconnect_test

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// The terminal the tests open runs this test binary as its "shell" (the S49b technique):
// the daemon spawner resolves $SHELL, the tests point it at os.Executable and set
// childEnv, and TestMain turns the process into the numbered-line child below. The name
// carries no brand prefix, so the spawner's environment filter passes it on.
const (
	childEnv      = "RECONNECT_TEST_CHILD"
	childInterval = 20 * time.Millisecond
	childMaxLines = 20000 // about 400 s: the child ends on its own if a test leaks it
)

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "" {
		os.Exit(m.Run())
	}
	// pid line first, then "L000001", "L000002", ... one every childInterval. The pid line
	// is how a test sees that the process behind a terminal never changed.
	fmt.Printf("pid=%d\n", os.Getpid())
	for i := 1; i <= childMaxLines; i++ {
		fmt.Printf("L%06d\n", i)
		time.Sleep(childInterval)
	}
	os.Exit(0)
}
