//go:build integration && windows

package echo_test

import (
	"fmt"
	"testing"
)

// shellParam is terminal.open "shell": Windows runs cmd (PLAN S65), which echoes through
// its echo built-in.
var shellParam any = "cmd"

func setupShell(t *testing.T) { t.Helper() }

// sampleLine is the input of sample n: cmd prints "ok:e<n>"; the console's echo of the
// typed command shows "ok^:e<n>", which does not match, so only the command's output
// completes a sample.
func sampleLine(n int) []byte { return fmt.Appendf(nil, "echo ok^:e%06d\r", n) }
