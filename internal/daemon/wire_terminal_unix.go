//go:build !windows

package daemon

import (
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
)

// newSpawner is the PTY spawner of Linux and macOS. It lives here, not in
// internal/terminal, because ptyunix imports that package.
func newSpawner() terminal.Spawner { return ptyunix.New() }
