// Package hosted holds what only a hosted server does: its exit codes, its system packages
// and its report to the control plane.
package hosted

// Exit codes of the daemon that the server image reads. 0 means stopped from outside.
const (
	// ExitIdle is a stop because the server is idle: the container ends.
	ExitIdle = 90
	// ExitRestart is a restart the Owner asked for: packages again, then the daemon again.
	ExitRestart = 91
)
