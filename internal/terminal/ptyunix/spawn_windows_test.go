//go:build windows

package ptyunix_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
)

// On Windows this package only has to compile: S48 builds the ConPTY backend.
func TestF09_A1_windowsBuildStartReturnsUnsupported(t *testing.T) {
	var sp terminal.Spawner = ptyunix.New()
	p, err := sp.Start(context.Background(), terminal.SpawnSpec{
		Kind: terminal.KindShell, Shell: terminal.Resolved{ID: "cmd", Path: "cmd.exe"}, Cols: 80, Rows: 24,
	})
	if err == nil {
		_ = p.Close()
		t.Fatal("Start succeeded on Windows")
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("error = %v, want it to wrap errors.ErrUnsupported", err)
	}
}
