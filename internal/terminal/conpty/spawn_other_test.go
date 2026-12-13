//go:build !windows

package conpty_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
)

// Off Windows the package only compiles: Start fails with errors.ErrUnsupported and the
// unix backend is internal/terminal/ptyunix.
func TestF09_A3_nonWindowsStartReturnsUnsupported(t *testing.T) {
	var sp terminal.Spawner = conpty.New()
	p, err := sp.Start(context.Background(), terminal.SpawnSpec{
		Kind: terminal.KindShell, Shell: terminal.Resolved{ID: "cmd", Path: "cmd.exe"}, Cols: 80, Rows: 24,
	})
	if err == nil {
		_ = p.Close()
		t.Fatal("Start succeeded off Windows")
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("error = %v, want it to wrap errors.ErrUnsupported", err)
	}
}
