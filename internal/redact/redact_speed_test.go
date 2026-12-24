//go:build !race

package redact

import (
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

// The limit is for the program as shipped, which is never built with the race detector,
// and the detector slows the standard library's JSON code too. The gate and CI therefore
// run this test in a step of its own, without -race.
func TestF14_MaskLargeOutputIsFast(t *testing.T) {
	secrets := testkit.NewSecrets()
	values := make([]string, 200)
	for i := range values {
		values[i] = secrets.New(t, "value")
	}
	var output strings.Builder
	for i := 0; output.Len() < 1<<20; i++ {
		output.WriteString(strings.Repeat("an ordinary line of output\n", 20))
		output.WriteString(values[i%len(values)] + "\n")
	}
	m := maskerOf(values...)
	raw := encode(t, map[string]any{"output": output.String()})

	start := time.Now()
	out := masked(m, raw)
	took := time.Since(start)

	secrets.AssertAbsent(t, "masked event", out)
	if !strings.Contains(string(out), "an ordinary line of output") || !strings.Contains(string(out), mask) {
		t.Fatal("the output was dropped, not masked")
	}
	if took >= 50*time.Millisecond {
		t.Errorf("1 MiB of output with 200 values took %v", took)
	}
}
