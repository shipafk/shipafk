//go:build windows

package ptyunix

import (
	"context"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/terminal"
)

// Start always fails on Windows: the ConPTY backend is internal/terminal/conpty.
func (s *Spawner) Start(_ context.Context, _ terminal.SpawnSpec) (terminal.Process, error) {
	return nil, fmt.Errorf("ptyunix: no unix PTY on windows: %w", errors.ErrUnsupported)
}
