package relay

// The relay program (cmd/relay calls Main): stdlib flag parsing, plain HTTP and WS on the
// --listen address (RELAY-CONFIG). Runs as a test-owned helper process on loopback.

import (
	"bytes"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestF03_B_mainListensOnTheListenFlagAndServesHealthz(t *testing.T) {
	addr := freeAddr(t)
	cmd := testkit.HelperCommand(t, "relay", "-listen", addr)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-exited:
			t.Fatalf("relay exited (%v): %s", err, stderr.String())
		default:
		}
		if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no 200 from /healthz on the --listen address within 5 s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestF03_B_mainRejectsAnUnknownFlag(t *testing.T) {
	cmd := testkit.HelperCommand(t, "relay", "-no-such-flag")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatal("exit 0 with an unknown flag")
	}
	if !strings.Contains(stderr.String(), "no-such-flag") {
		t.Fatal("stderr does not name the unknown flag")
	}
}
