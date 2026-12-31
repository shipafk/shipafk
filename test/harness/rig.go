// Package harness is the integration test rig: the real internal/daemon started in
// process on a temp data dir with a throwaway master key, the core, member and proof
// modules and either a loopback listener or, after Relay, a loopback relay. No binary is
// built, and nothing leaves loopback, the temp dir or the process (never the real home
// dir or a real keychain). It is an ordinary package, so vet and staticcheck cover it;
// the tagged tests in test/relay, test/direct, test/integration, test/reconnect and
// test/echo import it.
//
// Deviation from PLAN S60 ("injected clock"): the daemon modules read time from
// clock.Real, so the rig runs on the real clock and there is no seam to inject a fake
// one. Tests that need a fake clock wait for a clock seam in internal/daemon.
//
// Start and Relay register a throwaway key with the process-wide master key registry of
// internal/platform while the daemon starts, so do not call them from parallel tests.
package harness

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all" // the providers cmd/daemon registers
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/pace"
	"github.com/shipafk/shipafk/internal/transport/relay"
)

// Wait bounds every wait of the harness and is a sensible timeout for a test call.
const Wait = 10 * time.Second

// Options configures Start.
type Options struct {
	// Modules start after the defaults (core, member, proof and the listener or relay
	// module), for the features a test needs, for example the terminal module.
	Modules []daemon.Module
}

// Rig is one running daemon and everything around it. Fields marked "replaced" change
// when Relay restarts the daemon.
type Rig struct {
	Layout  platform.Layout
	Secrets *testkit.Secrets // fixture secrets; the rig registers tokens and keys, tests add more
	Logs    *testkit.Capture // logger of the rig's clients and relay, scanned at Stop

	Deps     *daemon.Deps     // replaced
	DB       *sql.DB          // replaced
	Server   *identity.Server // replaced
	URL      string           // loopback listener (ws://); empty in relay mode
	RelayURL string           // loopback relay (ws://); empty until Relay

	key   *masterKey
	extra []daemon.Module

	mu      sync.Mutex
	clients []*client.Client
	run     *daemonRun
	relay   *httptest.Server
	owner   *Device
	stopped sync.Once
}

type daemonRun struct {
	cancel context.CancelFunc
	done   chan error
}

// masterKey is the fake platform key provider: a random key kept in memory.
type masterKey struct{ key []byte }

func (k *masterKey) MasterKey() ([]byte, error) { return bytes.Clone(k.key), nil }

// Start boots a daemon in a fresh temp dir and registers its teardown with t.Cleanup.
func Start(t testing.TB, opts Options) *Rig {
	t.Helper()
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, t.TempDir())
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatalf("harness: data dir: %v", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("harness: master key: %v", err)
	}
	secrets := testkit.NewSecrets()
	r := &Rig{Layout: l, Secrets: secrets, Logs: secrets.NewCapture(), key: &masterKey{key}, extra: opts.Modules}
	secrets.Add(t, "master key", string(key))
	t.Cleanup(func() { r.Stop(t) })
	r.boot(t, false)
	return r
}

// Relay starts a loopback relay, writes its URL as relay_url to config.json and restarts
// the daemon without the loopback listener, so every device reaches it through the relay
// and the daemon listens on no port. Connections made before the call end with the old
// daemon. Calling it again returns the same URL.
func (r *Rig) Relay(t testing.TB) string {
	t.Helper()
	if r.relay != nil {
		return r.RelayURL
	}
	hs := httptest.NewServer(relay.New(relay.Config{Logger: r.Logs.Logger()}))
	r.relay = hs
	r.RelayURL = "ws" + strings.TrimPrefix(hs.URL, "http")
	cfg, err := json.Marshal(map[string]string{"relay_url": r.RelayURL})
	if err != nil {
		t.Fatalf("harness: config: %v", err)
	}
	if err := os.WriteFile(r.Layout.Config, cfg, 0o600); err != nil {
		t.Fatalf("harness: write config: %v", err)
	}
	r.stopDaemon(t)
	r.boot(t, true)
	return r.RelayURL
}

// Stop closes the rig's clients, stops the daemon, closes the relay and scans the logs
// for registered secrets. It runs once; the cleanup registered by Start calls it too.
func (r *Rig) Stop(t testing.TB) {
	t.Helper()
	r.stopped.Do(func() {
		r.mu.Lock()
		cs := r.clients
		r.clients = nil
		r.mu.Unlock()
		for _, c := range cs {
			_ = c.Close()
		}
		r.stopDaemon(t)
		if r.relay != nil {
			r.relay.Close()
		}
		r.ScanSecrets(t)
	})
}

// ScanSecrets reports through t every registered secret found in the daemon log files
// (the active file and the rotated ones) or in the captured logs. Reports name the
// secret's label, never its value.
func (r *Rig) ScanSecrets(t testkit.Reporter) {
	t.Helper()
	entries, err := os.ReadDir(r.Layout.Logs)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("harness: read log dir: %v", err)
	}
	base := filepath.Base(r.Layout.Log)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), base) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.Layout.Logs, e.Name()))
		if err != nil {
			t.Errorf("harness: read %s: %v", e.Name(), err)
			continue
		}
		r.Secrets.AssertAbsent(t, "daemon log "+e.Name(), b)
	}
	r.Logs.AssertNoSecrets(t)
}

// modules lists what one boot starts. The "harness" module sits just before the relay
// module: it captures the core services and, in direct mode, serves the loopback listener.
func (r *Rig) modules(t testing.TB, viaRelay bool, ready chan<- struct{}) []daemon.Module {
	mods := []daemon.Module{
		moduleAt(t, daemon.OrderCore), moduleAt(t, daemon.OrderAudit), moduleAt(t, daemon.OrderMember), moduleAt(t, daemon.OrderProof),
		{Name: "harness", Order: daemon.OrderRelay - 1, Init: func(d *daemon.Deps) error { return r.attach(d, !viaRelay) }},
	}
	if viaRelay {
		mods = append(mods, moduleAt(t, daemon.OrderRelay))
	}
	mods = append(mods, r.extra...)
	return append(mods, daemon.Module{Name: "zz-harness-ready", Order: 1 << 30, Init: func(*daemon.Deps) error {
		close(ready)
		return nil
	}})
}

// moduleAt is the one module registered at order.
func moduleAt(t testing.TB, order int) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == order {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("harness: %d modules registered at order %d, want exactly 1", len(found), order)
	}
	return found[0]
}

// boot runs the daemon and returns once every module started.
func (r *Rig) boot(t testing.TB, viaRelay bool) {
	t.Helper()
	platform.RegisterMasterKeyProvider(r.key)
	defer func() { // the key is read while the core module starts, never afterwards
		if p, err := platform.CurrentMasterKeyProvider(); err == nil && p == platform.MasterKeyProvider(r.key) {
			platform.RegisterMasterKeyProvider(nil)
		}
	}()
	ready := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	opts := daemon.Options{Layout: r.Layout, Geteuid: func() int { return 1000 }}
	mods := r.modules(t, viaRelay, ready)
	go func() { done <- daemon.Run(ctx, opts, mods) }()
	select {
	case <-ready:
		r.run = &daemonRun{cancel: cancel, done: done}
	case err := <-done:
		cancel()
		t.Fatalf("harness: daemon stopped while starting: %v", err)
	case <-time.After(Wait):
		cancel()
		t.Fatalf("harness: daemon did not start every module within %v", Wait)
	}
}

func (r *Rig) stopDaemon(t testing.TB) {
	t.Helper()
	run := r.run
	if run == nil {
		return
	}
	r.run = nil
	run.cancel()
	select {
	case err := <-run.done:
		if err != nil {
			t.Errorf("harness: daemon stop: %v", err)
		}
	case <-time.After(Wait):
		t.Errorf("harness: daemon did not stop within %v", Wait)
	}
}

// attach runs inside the daemon: it keeps the core services for the rig and, with listen
// set, serves accepted loopback WebSockets with the core module's ServeConfig exactly as
// the direct listener will. Its stop function ends every served socket and waits for
// their goroutines, before the core module drains the connection registry.
func (r *Rig) attach(d *daemon.Deps, listen bool) error {
	db, ok1 := daemon.Lookup[*sql.DB](d)
	srv, ok2 := daemon.Lookup[*identity.Server](d)
	reg, ok3 := daemon.Lookup[*conn.Registry](d)
	cfg, ok4 := daemon.Lookup[conn.ServeConfig](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("harness: the core module does not provide its services")
	}
	r.Deps, r.DB, r.Server, r.URL = d, db, srv, ""
	if !listen {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	var served sync.WaitGroup
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		served.Add(1)
		defer served.Done()
		sock, err := conn.Accept(w, req)
		if err != nil {
			return
		}
		_ = reg.Serve(ctx, sock, conn.LinkDirect, cfg)
	}))
	hs.Listener = paceListener(hs.Listener, d.Log) // the production pacing of the direct listener (D-62)
	hs.Start()
	r.URL = "ws" + strings.TrimPrefix(hs.URL, "http")
	d.OnStop(func() error {
		cancel()
		hs.Close()
		served.Wait()
		return nil
	})
	return nil
}

// paceListener is pace.Listener; a variable so the harness self-test can watch the sockets
// the rig listener accepts.
var paceListener = pace.Listener

// track hands c to Stop.
func (r *Rig) track(c *client.Client) {
	r.mu.Lock()
	r.clients = append(r.clients, c)
	r.mu.Unlock()
}

// dial connects to the rig with cfg completed: the loopback listener, or the relay pipe
// of the server once Relay ran. The relay answers "offline" until the daemon's control
// socket is up, so that case retries at the relay's pace (20 attempts a minute).
func (r *Rig) dial(t testing.TB, cfg client.Config) *client.Client {
	t.Helper()
	cfg.URL, cfg.ServerStatic, cfg.ServerID = r.URL, r.Server.NoisePublic(), r.Server.ID()
	cfg.AppVersion, cfg.Logger = "1.0.0", r.Logs.Logger()
	if r.RelayURL != "" {
		cfg.URL, cfg.Dialer = r.RelayURL+"/v1/client/"+cfg.ServerID, client.RelayDialer{}
	}
	deadline := time.Now().Add(Wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), Wait)
		c, err := client.Dial(ctx, cfg)
		cancel()
		switch {
		case err == nil:
			r.track(c)
			return c
		case errors.Is(err, client.ErrServerOffline) && time.Now().Before(deadline):
			time.Sleep(500 * time.Millisecond)
		default:
			t.Fatalf("harness: dial: %v", err)
		}
	}
}

// mustCall calls method on c and returns the raw result; any error fails t.
func mustCall(t testing.TB, c *client.Client, method string, params any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	if err != nil {
		var ce *client.CallError
		if errors.As(err, &ce) {
			t.Fatalf("harness: %s: %v (code %q)", method, err, ce.DataCode)
		}
		t.Fatalf("harness: %s: %v", method, err)
	}
	return raw
}

func decode(t testing.TB, what string, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("harness: %s result: %v", what, err)
	}
}
