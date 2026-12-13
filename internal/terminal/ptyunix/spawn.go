// Package ptyunix is the Linux and macOS terminal.Spawner of F-09: a child on a PTY in
// its own session and process group, so that signals and Close reach every process the
// shell started. On Windows the package only compiles: Start returns an error that wraps
// errors.ErrUnsupported and internal/terminal/conpty is the backend.
//
// Neither the terminal bytes nor the environment values are ever logged or put in an error.
package ptyunix

import "time"

// defaultGrace is how long Close leaves a process group between SIGHUP and SIGKILL when
// Spawner.Grace is zero.
const defaultGrace = 3 * time.Second

// Spawner starts processes on a PTY. Grace is the time Close leaves a child between the
// SIGHUP and the SIGKILL it sends to the child's process group; zero means the default.
type Spawner struct {
	Grace time.Duration
}

// New returns a Spawner with the default grace.
func New() *Spawner { return &Spawner{} }
