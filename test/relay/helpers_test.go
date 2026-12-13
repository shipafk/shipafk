//go:build integration

package relay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/test/harness"
)

// buildRelay builds cmd/relay into t.TempDir with CGO_ENABLED=0.
func buildRelay(t *testing.T) string {
	t.Helper()
	name := brand.RelayBinary
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/relay")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, out)
	}
	return bin
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// childRelay is a relay process started by the test on a loopback port the test chose.
type childRelay struct {
	cmd  *exec.Cmd
	url  string // ws://127.0.0.1:port
	pid  int
	done chan struct{}
	logs *lockedBuf
}

// startRelay starts bin on loopback and waits for /healthz; t.Cleanup kills and reaps it.
func startRelay(t *testing.T, bin string, extra ...string) *childRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	r := &childRelay{url: "ws://" + addr, done: make(chan struct{}), logs: &lockedBuf{}}
	r.cmd = exec.Command(bin, append([]string{"-listen", addr}, extra...)...)
	r.cmd.Stdout, r.cmd.Stderr = r.logs, r.logs
	if err := r.cmd.Start(); err != nil {
		t.Fatalf("start relay: %v", err)
	}
	r.pid = r.cmd.Process.Pid
	go func() { _ = r.cmd.Wait(); close(r.done) }()
	t.Cleanup(func() { r.kill(t) })
	deadline := time.Now().Add(harness.Wait)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return r
			}
		}
		select {
		case <-r.done:
			t.Fatalf("relay exited while starting:\n%s", r.logs.b.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay /healthz not ok within %v", harness.Wait)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kill sends SIGKILL (TerminateProcess on Windows) and reaps the process.
func (r *childRelay) kill(t testing.TB) {
	t.Helper()
	_ = r.cmd.Process.Kill()
	select {
	case <-r.done:
	case <-time.After(harness.Wait):
		t.Errorf("relay process %d not reaped within %v", r.pid, harness.Wait)
	}
}

// startWithRelays boots the harness daemon with relay_url set to the list urls (written by
// a module that runs before the relay module reads config.json). With relayModule the
// daemon's real relay module runs and dials every URL.
func startWithRelays(t *testing.T, urls []string, relayModule bool) *harness.Rig {
	t.Helper()
	write := daemon.Module{Name: "test-relay-config", Order: daemon.OrderRelay - 2, Init: func(d *daemon.Deps) error {
		b, err := json.Marshal(map[string]any{"relay_url": urls})
		if err != nil {
			return err
		}
		return os.WriteFile(d.Layout.Config, b, 0o600)
	}}
	mods := []daemon.Module{write}
	if relayModule {
		var found []daemon.Module
		for _, m := range daemon.Registered() {
			if m.Order == daemon.OrderRelay {
				found = append(found, m)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%d modules registered at OrderRelay, want 1", len(found))
		}
		mods = append(mods, found[0])
	}
	return harness.Start(t, harness.Options{Modules: mods})
}

// recDialer is the real relay dial that remembers the base URL of the last success.
type recDialer struct {
	mu   sync.Mutex
	last string
}

func (d *recDialer) Dial(ctx context.Context, u string) (*conn.Socket, conn.Link, error) {
	s, l, err := client.RelayDialer{}.Dial(ctx, u)
	if err == nil {
		d.mu.Lock()
		d.last = u[:strings.Index(u, "/v1/client/")]
		d.mu.Unlock()
	}
	return s, l, err
}

func (d *recDialer) lastBase() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last
}

// dialDevice connects device dev through dialer, retrying "server offline" at the relay's
// pace (20 attempts a minute per server and address) until harness.Wait passes.
func dialDevice(t *testing.T, rig *harness.Rig, dev *harness.Device, dialer client.Dialer, url string) *client.Client {
	t.Helper()
	cfg := client.Config{URL: url, Static: dev.Key, ServerStatic: rig.Server.NoisePublic(), ServerID: rig.Server.ID(),
		DeviceID: dev.DeviceID, AppVersion: "1.0.0", Dialer: dialer, Logger: rig.Logs.Logger()}
	deadline := time.Now().Add(harness.Wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
		c, err := client.Dial(ctx, cfg)
		cancel()
		switch {
		case err == nil:
			t.Cleanup(func() { _ = c.Close() })
			return c
		case errors.Is(err, client.ErrServerOffline) && time.Now().Before(deadline):
			time.Sleep(500 * time.Millisecond)
		default:
			t.Fatalf("dial through %s: %v", url, err)
		}
	}
}

// reachable proves the daemon holds a control socket on relay base: a device connects
// through that relay alone and answers hello.
func reachable(t *testing.T, rig *harness.Rig, dev *harness.Device, base string) {
	t.Helper()
	c := dialDevice(t, rig, dev, client.RelayDialer{}, base+"/v1/client/"+rig.Server.ID())
	hello(t, c, harness.Wait)
	_ = c.Close()
}

// count returns how many lines of the relay's log contain msg.
func (r *childRelay) count(msg string) int {
	r.logs.mu.Lock()
	defer r.logs.mu.Unlock()
	return strings.Count(r.logs.b.String(), msg)
}

func hello(t *testing.T, c *client.Client, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if _, err := c.Call(ctx, "hello", map[string]any{}, nil); err != nil {
		t.Fatalf("hello: %v", err)
	}
}
