package project

import "os/exec"

// killTree leaves the default cancel, which kills gh itself.
// ponytail: gh api starts no child process; add a job object (as internal/integration) if a gh call ever does.
func killTree(*exec.Cmd) {}
