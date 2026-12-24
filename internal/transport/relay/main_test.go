package relay

// The relay program (cmd/relay calls Main): stdlib flag parsing, plain HTTP and WS on the
// --listen address (RELAY-CONFIG). Runs as a test-owned helper process on loopback.

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os/exec"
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

// F-29: -control-url and the token come together, and the URL is https. Anything else
// stops the start with a text that holds no token.
func TestF29_mainStopsOnHalfOrBadReportingSettings(t *testing.T) {
	const token = "test-relay-token-0123456789abcdef0123"
	for name, c := range map[string]struct {
		token string
		args  []string
		want  string
	}{
		"url without token": {"", []string{"-control-url", "https://control.example.invalid"}, envRelayToken},
		"token without url": {token, nil, "-control-url"},
		"url without https": {token, []string{"-control-url", "http://control.example.invalid"}, "https"},
		"url with a user":   {token, []string{"-control-url", "https://u:" + token + "@control.example.invalid"}, "https"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := testkit.HelperCommand(t, "relay", append([]string{"-listen", freeAddr(t)}, c.args...)...)
			cmd.Env = append(cmd.Env, envRelayToken+"="+c.token)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			var exit *exec.ExitError
			if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Fatalf("run: %v, want exit 2", err)
			}
			if !strings.Contains(stderr.String(), c.want) {
				t.Errorf("stderr does not say %q", c.want)
			}
			if strings.Contains(stderr.String(), token) {
				t.Error("stderr holds the token")
			}
		})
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
