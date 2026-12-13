//go:build windows

package daemon

import (
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
)

// newSpawner is the ConPTY spawner of Windows. It lives here, not in internal/terminal,
// because conpty imports that package.
func newSpawner() terminal.Spawner { return conpty.New() }
