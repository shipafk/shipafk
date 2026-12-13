//go:build !windows

package conpty

import (
	"context"

	"github.com/shipafk/shipafk/internal/terminal"
)

// Start always fails off Windows: the unix backend is internal/terminal/ptyunix.
func (s *Spawner) Start(_ context.Context, _ terminal.SpawnSpec) (terminal.Process, error) {
	return nil, errNotImplemented
}
