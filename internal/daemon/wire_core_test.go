package daemon_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
	"github.com/shipafk/shipafk/internal/version"
	"github.com/shipafk/shipafk/protocol"
)

// S27b: the core module (OrderCore) wired into a daemon started in a temp dir with a fake
// platform (a registered master key provider). The contract the tests rely on, besides
// daemon.Registered() holding exactly one module at OrderCore:
//
//   - daemon.Lookup finds *sql.DB, *identity.Server, *rpc.Router, *conn.Registry,
//     rpc.Notifier and conn.ServeConfig (Responder, Router, Callers set) once Init ran;
//   - a listener module (OrderRelay or OrderDirect, S45 and S51) serves an accepted socket
//     with Registry.Serve(ctx, sock, link, cfg) using that ServeConfig and nothing else;
//   - the master key comes from platform.CurrentMasterKeyProvider; none means no start.

const (
	coreMemberID = "01J9ZX3K8Q4V7M2N5B6C1D0E8G"
	coreDeviceID = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"
	corePairTok  = "01J9ZX3K8Q4V7M2N5B6C1D0E8K.abcdefghijklmnopqrstuvwxyz"
	coreProof    = `"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}`
)

var coreAppInfo = noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion}

// coreKey is the fake platform's master key provider.
type coreKey struct {
	key []byte
	err error
}

func (k *coreKey) MasterKey() ([]byte, error) {
	if k.err != nil {
		return nil, k.err
	}
	return bytes.Clone(k.key), nil
}

// useMasterKey registers p as the platform's provider for the test.
func useMasterKey(t *testing.T, p platform.MasterKeyProvider) {
	t.Helper()
	platform.RegisterMasterKeyProvider(p)
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(nil) })
}

func newMasterKey(t *testing.T) *coreKey {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return &coreKey{key: k}
}

func coreLayout(dir string) platform.Layout {
	l := layoutIn(dir)
	l.Config = filepath.Join(dir, "config.json")
	l.Keys = filepath.Join(dir, "keys")
	return l
}

func coreModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderCore {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderCore, want exactly 1 (the core module of wire_core.go)", len(found))
	}
	return found[0]
}

func coreOpts(l platform.Layout) daemon.Options {
	return daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}
}

// runCore runs the core module plus mods and returns what Run returned; for runs that must
// fail to start.
func runCore(t *testing.T, l platform.Layout, mods ...daemon.Module) error {
	t.Helper()
	all := append([]daemon.Module{coreModule(t)}, mods...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx, coreOpts(l), all) }()
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		cancel()
		t.Fatal("Run neither started nor failed in time")
		return nil
	}
}

// coreRun is one started daemon: the core module plus a listener module that plays S45 and S51.
type coreRun struct {
	t      *testing.T
	l      platform.Layout
	d      *daemon.Deps
	db     *sql.DB
	srv    *identity.Server
	reg    *conn.Registry
	url    string
	stop   func() error
	served chan error
	// dbAtListenerStop is 1 when the database still answered while the listener module
	// stopped, 2 when it was already closed.
	dbAtListenerStop atomic.Int32
	submitCalls      atomic.Int32
}

func (r *coreRun) listener() daemon.Module {
	return daemon.Module{Name: "probe-listener", Order: daemon.OrderRelay, Init: func(d *daemon.Deps) error {
		cfg, ok := daemon.Lookup[conn.ServeConfig](d)
		if !ok {
			return errors.New("conn.ServeConfig is not provided by the core module")
		}
		reg, ok := daemon.Lookup[*conn.Registry](d)
		if !ok {
			return errors.New("*conn.Registry is not provided by the core module")
		}
		db, ok := daemon.Lookup[*sql.DB](d)
		if !ok {
			return errors.New("*sql.DB is not provided by the core module")
		}
		srv, ok := daemon.Lookup[*identity.Server](d)
		if !ok {
			return errors.New("*identity.Server is not provided by the core module")
		}
		rt, ok := daemon.Lookup[*rpc.Router](d)
		if !ok {
			return errors.New("*rpc.Router is not provided by the core module")
		}
		// A schema method that needs a fresh proof, with a handler the test can count.
		rt.Register("integration.connect.submit", func(context.Context, *rpc.Request) (any, error) {
			r.submitCalls.Add(1)
			return map[string]any{"status": "connected"}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			sock, err := conn.Accept(w, req)
			if err != nil {
				return
			}
			r.served <- reg.Serve(ctx, sock, conn.LinkDirect, cfg)
		}))
		r.d, r.db, r.srv, r.reg = d, db, srv, reg
		r.url = "ws" + strings.TrimPrefix(hs.URL, "http")
		d.OnStop(func() error {
			if db.Ping() == nil {
				r.dbAtListenerStop.Store(1)
			} else {
				r.dbAtListenerStop.Store(2)
			}
			cancel()
			hs.Close()
			return nil
		})
		return nil
	}}
}

// startCore starts the core module and the listener module and waits until both are up.
func startCore(t *testing.T, l platform.Layout) *coreRun {
	t.Helper()
	r := &coreRun{t: t, l: l, served: make(chan error, 16)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), r.listener()})
	var once sync.Once
	var err error
	r.stop = func() error {
		once.Do(func() { err = stop() })
		return err
	}
	t.Cleanup(func() { _ = r.stop() }) // Run has returned before the temp dir is removed
	return r
}

func coreDeviceKey(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

// addDevice inserts the member (once per role) and the device row of key.
func (r *coreRun) addDevice(key noise.Keypair, role string) {
	r.t.Helper()
	now := time.Now().UnixMilli()
	if _, err := r.db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Ada', ?, ?)`, coreMemberID, role, now); err != nil {
		r.t.Fatalf("insert member: %v", err)
	}
	spki := bytes.Repeat([]byte{7}, 91)
	if _, err := r.db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, 'Pixel', 'ios', ?, ?, ?, ?)`, coreDeviceID, coreMemberID, key.Public, spki, spki, now); err != nil {
		r.t.Fatalf("insert device: %v", err)
	}
}

func (r *coreRun) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
}

// coreApp is the app side of one connection, built on the committed Noise initiator.
type coreApp struct {
	t  *testing.T
	sc *conn.Secure
	id int64
}

// dial opens a loopback WebSocket to the listener and runs the initiator handshake.
func (r *coreRun) dial(key noise.Keypair, pairToken string) (*coreApp, error) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	sock, err := conn.Dial(ctx, r.url, nil)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	cfg := noise.InitiatorConfig{
		Static: key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(),
		PairToken: pairToken, App: coreAppInfo,
	}
	if pairToken == "" { // the initiator takes exactly one of DeviceID and PairToken
		cfg.DeviceID = coreDeviceID
	}
	sc, err := conn.Initiate(ctx, sock, conn.LinkDirect, conn.InitiatorConfig{Noise: cfg})
	if err != nil {
		return nil, err
	}
	r.t.Cleanup(func() { _ = sc.Close() })
	return &coreApp{t: r.t, sc: sc}, nil
}

func (r *coreRun) mustDial(key noise.Keypair) *coreApp {
	r.t.Helper()
	a, err := r.dial(key, "")
	if err != nil {
		r.t.Fatalf("handshake of a paired device: %v", err)
	}
	return a
}

type coreAnswer struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a coreAnswer) errCode() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// raw sends one channel-0 message as it is and returns the answer, skipping other frames.
func (a *coreApp) raw(msg string) coreAnswer {
	a.t.Helper()
	pt, err := frame.Encode(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: []byte(msg)})
	if err != nil {
		a.t.Fatalf("frame.Encode: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := a.sc.WriteFrame(ctx, pt); err != nil {
		a.t.Fatalf("WriteFrame: %v", err)
	}
	for {
		pt, err := a.sc.ReadFrame(ctx)
		if err != nil {
			a.t.Fatalf("ReadFrame: %v", err)
		}
		fr, err := frame.Decode(pt)
		if err != nil {
			a.t.Fatalf("frame.Decode: %v", err)
		}
		if fr.Type != frame.TypeData || fr.Channel != 0 {
			continue
		}
		var ans coreAnswer
		if err := json.Unmarshal(fr.Payload, &ans); err != nil {
			a.t.Fatalf("answer is not JSON: %v", err)
		}
		return ans
	}
}

func (a *coreApp) call(method, params string) coreAnswer {
	a.t.Helper()
	a.id++
	ans := a.raw(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, a.id, method, params))
	if ans.ID == nil || *ans.ID != a.id {
		a.t.Fatalf("%s: answer id %v, want %d", method, ans.ID, a.id)
	}
	return ans
}

// expectClosed reads until the server closes the connection.
func (a *coreApp) expectClosed(what string) {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		if _, err := a.sc.ReadFrame(ctx); err != nil {
			if ctx.Err() != nil {
				a.t.Fatalf("%s: the connection is still open after %s", what, wait)
			}
			return
		}
	}
}

func coreSchemas(t *testing.T) *jsonschema.Set {
	t.Helper()
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := jsonschema.Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func coreFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

func coreBackups(t *testing.T, l platform.Layout) []string {
	t.Helper()
	var out []string
	entries, err := os.ReadDir(filepath.Dir(l.DB))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(l.DB)+".bak-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func coreSchemaVersion(t *testing.T, db *sql.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v); err != nil {
		t.Fatalf("meta.schema_version: %v", err)
	}
	return v
}

func TestF05_B_coreModuleRegisteredAtOrderCore(t *testing.T) {
	m := coreModule(t)
	if m.Name == "" || m.Init == nil {
		t.Errorf("core module %+v has no name or no Init", m)
	}
}

func TestF05_B_coreProvidesServicesThroughRegistry(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	probe := daemon.Module{Name: "probe-services", Order: daemon.OrderCore + 1, Init: func(d *daemon.Deps) error {
		var missing []string
		if _, ok := daemon.Lookup[*sql.DB](d); !ok {
			missing = append(missing, "*sql.DB")
		}
		if s, ok := daemon.Lookup[*identity.Server](d); !ok || s == nil {
			missing = append(missing, "*identity.Server")
		}
		if _, ok := daemon.Lookup[*rpc.Router](d); !ok {
			missing = append(missing, "*rpc.Router")
		}
		if _, ok := daemon.Lookup[*conn.Registry](d); !ok {
			missing = append(missing, "*conn.Registry")
		}
		if _, ok := daemon.Lookup[rpc.Notifier](d); !ok {
			missing = append(missing, "rpc.Notifier")
		}
		cfg, ok := daemon.Lookup[conn.ServeConfig](d)
		if !ok {
			missing = append(missing, "conn.ServeConfig")
		} else if cfg.Responder == nil || cfg.Router == nil || cfg.Callers == nil {
			missing = append(missing, "conn.ServeConfig.Responder/Router/Callers (nil member)")
		}
		if len(missing) > 0 {
			return fmt.Errorf("the core module did not provide: %s", strings.Join(missing, ", "))
		}
		return nil
	}}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), probe})
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestF02_B_keysCreatedOnFirstStartAndKeptOnSecond(t *testing.T) {
	key := newMasterKey(t)
	sec := testkit.NewSecrets()
	sec.Add(t, "master key", string(key.key))
	useMasterKey(t, key)
	l := coreLayout(t.TempDir())

	if len(coreFiles(t, l.Keys)) != 0 {
		t.Fatal("keys directory is not empty before the first start")
	}
	first := startCore(t, l)
	id1 := first.srv.ID()
	keys1 := coreFiles(t, l.Keys)
	if len(keys1) != 2 {
		t.Fatalf("keys/ holds %d files after the first start, want the 2 wrapped key files", len(keys1))
	}
	for name, b := range keys1 {
		if len(b) == 0 {
			t.Errorf("key file %s is empty", name)
		}
	}
	if _, err := os.Stat(l.DB); err != nil {
		t.Fatalf("database not created by the first start: %v", err)
	}
	if err := first.stop(); err != nil {
		t.Fatalf("Run (first): %v", err)
	}

	second := startCore(t, l)
	if got := second.srv.ID(); got != id1 {
		t.Errorf("server id after restart = %q, want the same %q", got, id1)
	}
	keys2 := coreFiles(t, l.Keys)
	if len(keys2) != len(keys1) {
		t.Errorf("keys/ holds %d files after the restart, want %d", len(keys2), len(keys1))
	}
	for name, b := range keys1 {
		if !bytes.Equal(keys2[name], b) {
			t.Errorf("key file %s changed on the second start: keys are created once and never rewritten", name)
		}
	}
	if err := second.stop(); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	logs, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatal(err)
	}
	sec.AssertAbsent(t, "daemon log", logs)
}

// Every start leaves the id of the server's keys in meta.server_id, where the git identity of
// a member without an email and the server scope of the integrations read it.
func TestF02_B_serverIDIsStoredOnEveryStart(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	check := func(run *coreRun, when string) {
		t.Helper()
		var got string
		if err := run.db.QueryRow(`SELECT value FROM meta WHERE key = 'server_id'`).Scan(&got); err != nil {
			t.Fatalf("%s: meta.server_id: %v", when, err)
		}
		if got != run.srv.ID() {
			t.Errorf("%s: meta.server_id = %q, want the identity's %q", when, got, run.srv.ID())
		}
	}

	first := startCore(t, l)
	check(first, "new database")
	// A database of an earlier version has no such row.
	first.exec(`DELETE FROM meta WHERE key = 'server_id'`)
	if err := first.stop(); err != nil {
		t.Fatalf("Run (first): %v", err)
	}

	second := startCore(t, l)
	check(second, "database without the row")
	second.exec(`UPDATE meta SET value = 'srv_other' WHERE key = 'server_id'`)
	if err := second.stop(); err != nil {
		t.Fatalf("Run (second): %v", err)
	}

	third := startCore(t, l)
	check(third, "database with another id")
	if err := third.stop(); err != nil {
		t.Fatalf("Run (third): %v", err)
	}
}

func TestF02_B_keysFailClosed(t *testing.T) {
	t.Run("no master key provider", func(t *testing.T) {
		platform.RegisterMasterKeyProvider(nil)
		l := coreLayout(t.TempDir())
		err := runCore(t, l)
		if !errors.Is(err, platform.ErrUnsupported) {
			t.Fatalf("Run = %v, want an error wrapping platform.ErrUnsupported (no plaintext fallback)", err)
		}
		if n := len(coreFiles(t, l.Keys)); n != 0 {
			t.Errorf("%d key files written without a master key provider", n)
		}
	})
	t.Run("provider fails", func(t *testing.T) {
		boom := errors.New("keychain locked")
		useMasterKey(t, &coreKey{err: boom})
		l := coreLayout(t.TempDir())
		if err := runCore(t, l); !errors.Is(err, boom) {
			t.Fatalf("Run = %v, want the provider error", err)
		}
		if n := len(coreFiles(t, l.Keys)); n != 0 {
			t.Errorf("%d key files written although the master key was unavailable", n)
		}
	})
	t.Run("another master key never regenerates the keys", func(t *testing.T) {
		useMasterKey(t, newMasterKey(t))
		l := coreLayout(t.TempDir())
		first := startCore(t, l)
		if err := first.stop(); err != nil {
			t.Fatalf("Run (first): %v", err)
		}
		before := coreFiles(t, l.Keys)
		useMasterKey(t, newMasterKey(t))
		if err := runCore(t, l); err == nil {
			t.Fatal("Run succeeded with a master key that does not open the stored keys")
		}
		after := coreFiles(t, l.Keys)
		for name, b := range before {
			if !bytes.Equal(after[name], b) {
				t.Errorf("key file %s was rewritten after a failed unwrap", name)
			}
		}
	})
}

// The store applies its migrations (and keeps a backup before migrating an existing
// database) through store.Open: the wiring must open the database that way, and a
// database newer than this program stops the daemon. Only one migration exists at S27b,
// so a copy made by a real migration is covered by the store tests.
func TestF02_B_migrationBackupOnStart(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())

	first := startCore(t, l)
	if got := coreSchemaVersion(t, first.db); got != "2" {
		t.Errorf("schema_version after the first start = %q, want 2 (migrations applied at start)", got)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	if b := coreBackups(t, l); len(b) != 0 {
		t.Errorf("backups after creating a new database: %v, want none", b)
	}
	second := startCore(t, l)
	if got := coreSchemaVersion(t, second.db); got != "2" {
		t.Errorf("schema_version after the restart = %q, want 2", got)
	}
	if err := second.stop(); err != nil {
		t.Fatal(err)
	}
	if b := coreBackups(t, l); len(b) != 0 {
		t.Errorf("backups after a restart with nothing to migrate: %v, want none", b)
	}

	// A database from a newer program: no start, file untouched.
	db, err := store.Open(l.DB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE meta SET value = '999' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	var started atomic.Bool
	err = runCore(t, l, daemon.Module{Name: "probe-after-core", Order: daemon.OrderCore + 1, Init: func(*daemon.Deps) error {
		started.Store(true)
		return nil
	}})
	if err == nil {
		t.Fatal("Run succeeded on a database whose schema is newer than this program")
	}
	if started.Load() {
		t.Error("a module after the core module started although the database could not be opened")
	}
	raw, err := sql.Open("sqlite", l.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if got := coreSchemaVersion(t, raw); got != "999" {
		t.Errorf("schema_version after the refused start = %q, want 999 (file untouched)", got)
	}
}

func TestF02_B_wiredDaemonHelloReturnsServerTimeAndVersion(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%v", hosted), func(t *testing.T) {
			key := newMasterKey(t)
			sec := testkit.NewSecrets()
			sec.Add(t, "master key", string(key.key))
			useMasterKey(t, key)
			l := coreLayout(t.TempDir())
			if hosted {
				c := config.Default(t.TempDir())
				c.Hosted = true
				if err := config.Save(l.Config, c); err != nil {
					t.Fatal(err)
				}
			}
			run := startCore(t, l)
			dev := coreDeviceKey(t)
			sec.Add(t, "device noise private key", string(dev.Private))
			run.addDevice(dev, "owner")

			app := run.mustDial(dev)
			before := time.Now().UnixMilli()
			ans := app.call("hello", `{}`)
			after := time.Now().UnixMilli()
			if ans.Error != nil {
				t.Fatalf("hello answered error %d %q, want a result", ans.Error.Code, ans.errCode())
			}
			if err := coreSchemas(t).Validate("hello.result", ans.Result); err != nil {
				t.Errorf("hello result does not match the hello.result schema: %v", err)
			}
			var res struct {
				Server struct {
					ID      string `json:"id"`
					Name    string `json:"name"`
					Version string `json:"version"`
					OS      string `json:"os"`
					Hosted  bool   `json:"hosted"`
				} `json:"server"`
				Member struct {
					ID          string `json:"id"`
					Role        string `json:"role"`
					DisplayName string `json:"display_name"`
				} `json:"member"`
				ServerTime int64 `json:"server_time"`
			}
			if err := json.Unmarshal(ans.Result, &res); err != nil {
				t.Fatal(err)
			}
			if res.Server.ID != run.srv.ID() {
				t.Errorf("server.id = %q, want the identity's %q", res.Server.ID, run.srv.ID())
			}
			if res.Server.Version != version.Version {
				t.Errorf("server.version = %q, want internal/version %q", res.Server.Version, version.Version)
			}
			if res.Server.OS != runtime.GOOS {
				t.Errorf("server.os = %q, want %q", res.Server.OS, runtime.GOOS)
			}
			if res.Server.Name == "" {
				t.Error("server.name is empty")
			}
			if res.Server.Hosted != hosted {
				t.Errorf("server.hosted = %v, want %v (config.json hosted)", res.Server.Hosted, hosted)
			}
			if res.Member.ID != coreMemberID || res.Member.Role != "owner" || res.Member.DisplayName != "Ada" {
				t.Errorf("member = %+v, want the stored owner row", res.Member)
			}
			if res.ServerTime < before || res.ServerTime > after {
				t.Errorf("server_time = %d, want Unix ms within [%d, %d]", res.ServerTime, before, after)
			}

			// server.status has no handler before S34: it answers a defined result or the
			// documented unavailable error, never a denial for an owner.
			st := app.call("server.status", `{}`)
			switch {
			case st.Error == nil:
				if err := coreSchemas(t).Validate("server.status.result", st.Result); err != nil {
					t.Errorf("server.status result does not match its schema: %v", err)
				}
			case st.Error.Code != -32000 || st.errCode() != "unavailable":
				t.Errorf("server.status error %d %q, want -32000 unavailable", st.Error.Code, st.errCode())
			}

			if err := run.stop(); err != nil {
				t.Fatalf("Run: %v", err)
			}
			logs, err := os.ReadFile(l.Log)
			if err != nil {
				t.Fatal(err)
			}
			sec.AssertAbsent(t, "daemon log", logs)
		})
	}
}

// hello.capabilities is the switches config.json turns on: sorted, without duplicates or
// unknown names, and [] (never null) when none is on. Without a list all of them are on, on
// a hosted server and on one of the member's own.
func TestF05_B_wiredHelloListsTheSwitchesThatAreOn(t *testing.T) {
	var known []string
	for _, k := range feature.Known() {
		known = append(known, string(k))
	}
	every, err := json.Marshal(feature.New(known, nil).Names())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, config, want string
	}{
		{"no config file", "", string(every)},
		{"no features key", `{}`, string(every)},
		{"an empty list", `{"features":[]}`, `[]`},
		{"only an unknown name", `{"features":["no-such-switch"]}`, `[]`},
		{"some on", `{"features":["sessions","git","no-such-switch","git"]}`, `["git","sessions"]`},
		{"hosted without a list", `{"hosted":true}`, string(every)},
		{"hosted with an empty list", `{"hosted":true,"features":[]}`, `[]`},
		{"hosted with a list", `{"hosted":true,"features":["git"]}`, `["git"]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			useMasterKey(t, newMasterKey(t))
			l := coreLayout(t.TempDir())
			if c.config != "" {
				if err := os.WriteFile(l.Config, []byte(c.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			run := startCore(t, l)
			set, ok := daemon.Lookup[*feature.Set](run.d)
			if !ok {
				t.Fatal("*feature.Set is not provided by the core module")
			}
			dev := coreDeviceKey(t)
			run.addDevice(dev, "owner")
			ans := run.mustDial(dev).call("hello", `{}`)
			if ans.Error != nil {
				t.Fatalf("hello answered error %d %q", ans.Error.Code, ans.errCode())
			}
			if err := coreSchemas(t).Validate("hello.result", ans.Result); err != nil {
				t.Errorf("hello result does not match the hello.result schema: %v", err)
			}
			var res struct {
				Capabilities json.RawMessage `json:"capabilities"`
			}
			if err := json.Unmarshal(ans.Result, &res); err != nil {
				t.Fatal(err)
			}
			if string(res.Capabilities) != c.want {
				t.Errorf("capabilities = %s, want %s", res.Capabilities, c.want)
			}
			for _, k := range feature.Known() {
				if on, listed := set.On(k), strings.Contains(c.want, `"`+string(k)+`"`); on != listed {
					t.Errorf("provided set: %s on = %v, want %v", k, on, listed)
				}
			}
		})
	}
}

func TestF02_B_noProofCheckerMeansXProofMethodsDenied(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	run := startCore(t, coreLayout(t.TempDir()))
	dev := coreDeviceKey(t)
	run.addDevice(dev, "owner")
	app := run.mustDial(dev)
	params := strings.TrimSpace(string(testkit.Fixture(t, "integration.connect.submit.params.json")))

	app.mustHello(t)
	for _, msg := range []string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"integration.connect.submit","params":%s}`, params),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"integration.connect.submit","params":%s,%s}`, params, coreProof),
	} {
		ans := app.raw(msg)
		if ans.Error == nil || ans.Error.Code != -32000 || ans.errCode() != "proof_required" {
			t.Errorf("x-proof always method with no ProofChecker wired answered %+v, want -32000 proof_required", ans)
		}
	}
	if n := run.submitCalls.Load(); n != 0 {
		t.Errorf("the handler of an x-proof method ran %d times with no ProofChecker, want 0 (fail closed)", n)
	}
}

func (a *coreApp) mustHello(t *testing.T) {
	t.Helper()
	if ans := a.call("hello", `{}`); ans.Error != nil {
		t.Fatalf("hello answered error %d %q", ans.Error.Code, ans.errCode())
	}
}

// F-02 AC4 end to end through the wired daemon: unpaired and revoked devices are rejected
// by the store-backed lookup, and a pairing attempt fails while no pairing module exists.
func TestF02_A4_wiredDaemonRejectsUnpairedRevokedAndTokenDevicesNoRPC(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	run := startCore(t, coreLayout(t.TempDir()))
	paired := coreDeviceKey(t)
	run.addDevice(paired, "owner")

	wantReject := func(what string, key noise.Keypair, token string, code noise.RejectCode) {
		t.Helper()
		app, err := run.dial(key, token)
		var rej *noise.Reject
		if app != nil || !errors.As(err, &rej) || rej.Code != code {
			t.Errorf("%s: handshake = (%v, %v), want handshake.reject %s", what, app != nil, err, code)
		}
	}
	wantReject("device not in the devices table", coreDeviceKey(t), "", noise.CodeDeviceUnknown)
	wantReject("pairing token with no pairing module", coreDeviceKey(t), corePairTok, noise.CodePairTokenInvalid)

	run.exec(`UPDATE devices SET revoked_at = ? WHERE id = ?`, time.Now().UnixMilli(), coreDeviceID)
	wantReject("revoked device", paired, "", noise.CodeDeviceRevoked)
	if n := run.reg.Len(); n != 0 {
		t.Errorf("%d connections registered after rejected handshakes, want 0", n)
	}
}

// The Callers of the wiring read the store on every request: a revocation or a role change
// applies to a connection that is already open (rpc.Router reads the Principal each time).
func TestF02_B_wiredCallersReadStoreOnEveryRequest(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	run := startCore(t, coreLayout(t.TempDir()))
	dev := coreDeviceKey(t)
	run.addDevice(dev, "owner")
	app := run.mustDial(dev)
	app.mustHello(t)

	run.exec(`UPDATE members SET role = 'viewer' WHERE id = ?`, coreMemberID)
	ans := app.call("server.status", `{}`)
	if ans.Error == nil || ans.errCode() != "permission_denied" {
		t.Errorf("server.status after demotion to viewer = %+v, want permission_denied", ans)
	}
	app.mustHello(t) // viewers may call hello

	run.exec(`UPDATE devices SET revoked_at = ? WHERE id = ?`, time.Now().UnixMilli(), coreDeviceID)
	ans = app.call("hello", `{}`)
	if ans.Error == nil || ans.errCode() != "permission_denied" {
		t.Errorf("hello after the device was revoked = %+v, want permission_denied", ans)
	}
}

func TestF05_B_coreShutdownStopsConnectionsBeforeClosingDatabase(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	run := startCore(t, coreLayout(t.TempDir()))
	dev := coreDeviceKey(t)
	run.addDevice(dev, "owner")
	app := run.mustDial(dev)
	app.mustHello(t)
	if n := run.reg.Len(); n != 1 {
		t.Fatalf("registry holds %d connections, want 1", n)
	}

	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := run.dbAtListenerStop.Load(); got != 1 {
		t.Errorf("database state when the listener module stopped = %d, want 1 (still open: modules above core stop first)", got)
	}
	if err := run.db.Ping(); err == nil {
		t.Error("database is still open after Run returned")
	}
	if n := run.reg.Len(); n != 0 {
		t.Errorf("registry holds %d connections after shutdown, want 0", n)
	}
	app.expectClosed("after shutdown")
	select {
	case <-run.served:
	case <-time.After(wait):
		t.Error("Registry.Serve did not return after shutdown")
	}
}

func TestF05_B_laterModuleFailureStopsCoreCleanly(t *testing.T) {
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	boom := errors.New("boom")
	var db *sql.DB
	err := runCore(t, l, daemon.Module{Name: "probe-fails", Order: daemon.OrderCore + 50, Init: func(d *daemon.Deps) error {
		var ok bool
		if db, ok = daemon.Lookup[*sql.DB](d); !ok {
			return errors.New("*sql.DB is not provided by the core module")
		}
		return boom
	}})
	if !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the module's error", err)
	}
	if db == nil || db.Ping() == nil {
		t.Error("database was not closed when a later module failed to start")
	}
}
