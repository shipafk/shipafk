package testkit

import "os/exec"

// prepareHelper has nothing to add on Windows: the default cancellation, Process.Kill,
// ends the helper, and there are no process groups to signal. A child the helper starts
// itself is the helper's to stop.
func prepareHelper(cmd *exec.Cmd) {}
