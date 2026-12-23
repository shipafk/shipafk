package cli

import (
	"fmt"
	"io"
)

func init() {
	Register(Command{Name: "hook", Summary: "internal: called by agent hooks (hook <agent> <session_id>)", Run: runHook, Hidden: true})
}

// runHook answers a hook call with the empty reply, which leaves the agent to go on as if
// no hook had run. It does not reach the daemon yet. It never fails, so that it never
// blocks the agent.
func runHook(_ []string, stdout, _ io.Writer) int {
	fmt.Fprintln(stdout, "{}")
	return 0
}
