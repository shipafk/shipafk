package pace_test

import (
	"bytes"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/pace"
)

// A connection with no TCP socket under it fails, and Wrap logs that once, with the error
// type only, and returns the connection unchanged: pacing is never fatal.
func TestD62_wrapLogsTheFirstFailureOnce(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if err := pace.Conn(a); err == nil {
		t.Fatal("Conn succeeded on a pipe")
	}
	pace.ResetLogOnce()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if pace.Wrap(a, log) != a || pace.Wrap(b, log) != b {
		t.Error("Wrap replaced a connection it could not pace")
	}
	out := buf.String()
	if n := strings.Count(out, "level=WARN"); n != 1 || !strings.Contains(out, "error_type=") {
		t.Errorf("Wrap logged %q, want one warning with the error type", out)
	}
}
