//go:build !darwin && !linux

package pace_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/pace"
)

// Windows pacing is owed and checked on a real Windows host (D-62); until then a real TCP
// socket gets ErrUnsupported, which Wrap logs once at debug level and ignores.
func TestD62_otherOSReturnsErrUnsupported(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := pace.Conn(c); !errors.Is(err, pace.ErrUnsupported) {
		t.Fatalf("Conn: %v, want ErrUnsupported", err)
	}
	pace.ResetLogOnce()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for range 2 {
		if pace.Wrap(c, log) != c {
			t.Error("Wrap replaced a connection it could not pace")
		}
	}
	if n := strings.Count(buf.String(), "level=DEBUG"); n != 1 || strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("Wrap logged %q, want one debug line", buf.String())
	}
}
