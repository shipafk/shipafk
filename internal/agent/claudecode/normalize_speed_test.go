//go:build !race

package claudecode

import (
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
)

// The limit is for the program as shipped, which is never built with the race detector,
// and the detector slows the standard library's JSON code too. The gate and CI therefore
// run this test in a step of its own, without -race.
func TestF14_NormalizeLargeOutputIsFast(t *testing.T) {
	raw := marshal(t, map[string]any{
		"tool_use_id": "t", "tool_name": "Bash", "tool_input": map[string]any{"command": "c"},
		"tool_response": map[string]any{"stdout": strings.Repeat("0123456789abcde\n", 5<<20/16)},
	})
	a := New(Options{})
	start := time.Now()
	events, _, err := a.Normalize(agent.HookEvent{Name: "PostToolUse", Raw: raw})
	took := time.Since(start)
	if err != nil || len(events) != 1 {
		t.Fatalf("events %d, error %v", len(events), err)
	}
	if took > 100*time.Millisecond {
		t.Errorf("5 MiB of output took %v", took)
	}
}
