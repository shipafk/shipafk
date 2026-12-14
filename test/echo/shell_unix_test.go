//go:build integration && !windows

package echo_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// shellParam is terminal.open "shell": null selects $SHELL, which setupShell points at
// this test binary (the echo child of TestMain).
var shellParam any

func setupShell(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", exe)
	t.Setenv(childEnv, "echo")
}

// sampleLine is the input of sample n; the child answers "ok:e<n>".
func sampleLine(n int) []byte { return fmt.Appendf(nil, "e%06d\n", n) }
