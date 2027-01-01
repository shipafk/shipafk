package status_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
	"github.com/shipafk/shipafk/internal/version"
	"github.com/shipafk/shipafk/protocol"
)

// S34 contract the tests rely on (black box, through the committed pieces only):
//
//   - internal/daemon/wire_status.go registers exactly one module at daemon.OrderStatus. Its
//     Init registers the server.status handler on the *rpc.Router the core module provides
//     (rpc Register is the only way) and the "status" control command through
//     daemon.HandleCtl. server.status is admin-only (schema x-min-role), its result validates
//     against "server.status.result", link comes from conn.LinkOf per connection, version from
//     internal/version, uptime_s counts whole seconds of the system's uptime, and the five
//     metrics (cpu, memory, disk) are numbers, or null when they cannot be read (F-29).
//     update.available is the version a
//     status.UpdateSource (provided by the update module, looked up per request) returns, and
//     null when no source is provided or it returns "".
//   - `status` (cli command, no flags) dials Layout.Ctl, taken from platform.Paths with the
//     process environment exactly as daemon.Main does, and prints the SPEC 6.6 block:
//     "<Name> <version> (<os>/<arch>)   server <short id>   name <name>", then lines starting
//     "link", "agent" and "sessions"; devices is "devices N paired, M online" on the sessions
//     line. Paired = devices not revoked whose member is not removed; online = live connections.
//     Agent and sessions print "none" before M4. A daemon that is not running gives exit
//     code != 0, no stdout, and a stderr line naming a start command built from brand constants.
//   - `logs [--lines N | -n N] [--follow | -f]` prints the last N lines of Layout.Log as
//     they are; no path argument. With --follow it keeps printing what is appended, reopens the
//     file after a rotation, and returns when its output can no longer be written (a closed
//     pipe), the way Ctrl-C ends it interactively.

const wait = 10 * time.Second

// ---- environment, daemon and app fixtures ----

type memKey struct{ key []byte }

func (k *memKey) MasterKey() ([]byte, error) { return bytes.Clone(k.key), nil }

var userSeq atomic.Int64

// newEnv points HOME and friends at a fresh short directory (macOS holds only 103 bytes of
// socket path) so that the CLI, which derives the layout from the environment, and the
// daemon of the test agree on it. It also registers a fake master key provider.
func newEnv(t *testing.T) (platform.Layout, *testkit.Secrets) {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "st")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	t.Setenv("USERNAME", fmt.Sprintf("sttest%d-%d", os.Getpid(), userSeq.Add(1)))
	l := platform.Paths(runtime.GOOS, os.Getenv, home)
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	platform.RegisterMasterKeyProvider(&memKey{key: key})
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(nil) })
	sec := testkit.NewSecrets()
	sec.Add(t, "master key", string(key))
	return l, sec
}

func moduleAt(t *testing.T, order int, what string) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == order {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at %s, want exactly 1 (%s)", len(found), what, what)
	}
	return found[0]
}

type run struct {
	t    *testing.T
	l    platform.Layout
	db   *sql.DB
	srv  *identity.Server
	reg  *conn.Registry
	url  string
	stop func() error
}

// start runs core, ctl, status and a probe listener (the part of S45 and S51) and returns
// once every module is up. A link=relay query on the WebSocket URL serves it as a relay link.
func start(t *testing.T, l platform.Layout, extra ...daemon.Module) *run {
	t.Helper()
	r := &run{t: t, l: l}
	core := moduleAt(t, daemon.OrderCore, "the core module")
	ctlm := moduleAt(t, daemon.OrderCtl, "the ctl module")
	statusm := moduleAt(t, daemon.OrderStatus, "the status module of wire_status.go")
	listener := daemon.Module{Name: "probe-listener", Order: daemon.OrderRelay, Init: func(d *daemon.Deps) error {
		cfg, ok1 := daemon.Lookup[conn.ServeConfig](d)
		reg, ok2 := daemon.Lookup[*conn.Registry](d)
		db, ok3 := daemon.Lookup[*sql.DB](d)
		srv, ok4 := daemon.Lookup[*identity.Server](d)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return errors.New("the core module does not provide its services")
		}
		ctx, cancel := context.WithCancel(context.Background())
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			sock, err := conn.Accept(w, req)
			if err != nil {
				return
			}
			link := conn.LinkDirect
			if req.URL.Query().Get("link") == "relay" {
				link = conn.LinkRelay
			}
			_ = reg.Serve(ctx, sock, link, cfg)
		}))
		r.db, r.srv, r.reg = db, srv, reg
		r.url = "ws" + strings.TrimPrefix(hs.URL, "http")
		d.OnStop(func() error { cancel(); hs.Close(); return nil })
		return nil
	}}
	ready := make(chan struct{})
	last := daemon.Module{Name: "zz-ready", Order: 1 << 30, Init: func(*daemon.Deps) error { close(ready); return nil }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- daemon.Run(ctx, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }},
			append([]daemon.Module{core, ctlm, statusm, listener, last}, extra...))
	}()
	var once sync.Once
	var stopErr error
	r.stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case stopErr = <-done:
			case <-time.After(wait):
				stopErr = errors.New("daemon did not stop in time")
			}
		})
		return stopErr
	}
	t.Cleanup(func() { _ = r.stop() })
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("daemon.Run returned before every module started: %v", err)
	case <-time.After(wait):
		t.Fatal("daemon did not start in time")
	}
	return r
}

const (
	memberPrefix = "01J9ZX3K8Q4V7M2N5B6C1D0E8"
	devicePrefix = "01J9ZX3K8Q4V7M2N5B6C1D0E9"
	idLetters    = "GHJKMNPQRSTV"
)

var roleIndex = map[string]int{"owner": 0, "admin": 1, "member": 2, "viewer": 3}

func newKey(t *testing.T, sec *testkit.Secrets) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sec.Add(t, "device noise private key", string(k.Bytes()))
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

func (r *run) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
}

// member inserts the single member of role.
func (r *run) member(role string) string {
	r.t.Helper()
	id := memberPrefix + string(idLetters[roleIndex[role]])
	r.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Ada', ?, ?)`, id, role, time.Now().UnixMilli())
	return id
}

// device inserts device number n of memberID, revoked or not, and returns its id.
func (r *run) device(memberID string, n int, key noise.Keypair, revoked bool) string {
	r.t.Helper()
	id := devicePrefix + string(idLetters[n])
	spki := bytes.Repeat([]byte{7}, 91)
	now := time.Now().UnixMilli()
	r.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, 'Pixel', 'ios', ?, ?, ?, ?)`, id, memberID, key.Public, spki, spki, now)
	if revoked {
		r.exec(`UPDATE devices SET revoked_at = ? WHERE id = ?`, now, id)
	}
	return id
}

type app struct {
	t  *testing.T
	sc *conn.Secure
	id int64
}

// dial runs the initiator handshake as deviceID over a link ("direct" or "relay").
func (r *run) dial(key noise.Keypair, deviceID, link string) *app {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	sock, err := conn.Dial(ctx, r.url+"/?link="+link, nil)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	l := conn.LinkDirect
	if link == "relay" {
		l = conn.LinkRelay
	}
	sc, err := conn.Initiate(ctx, sock, l, conn.InitiatorConfig{Noise: noise.InitiatorConfig{
		Static: key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(), DeviceID: deviceID,
		App: noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion},
	}})
	if err != nil {
		r.t.Fatalf("handshake of a paired device: %v", err)
	}
	r.t.Cleanup(func() { _ = sc.Close() })
	return &app{t: r.t, sc: sc}
}

type answer struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a answer) errCode() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

func (a *app) call(method, params string) answer {
	a.t.Helper()
	a.id++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, a.id, method, params)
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
		var ans answer
		if err := json.Unmarshal(fr.Payload, &ans); err != nil {
			a.t.Fatalf("answer is not JSON: %v", err)
		}
		if ans.ID == nil || *ans.ID != a.id {
			a.t.Fatalf("%s: answer id %v, want %d", method, ans.ID, a.id)
		}
		return ans
	}
}

func schemas(t *testing.T) *jsonschema.Set {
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

// runCLI runs one command line through the default App the cmd_*.go files register on.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = cli.Main(args, &out, &errb)
	return code, out.String(), errb.String()
}

// statusResult is the server.status result as the schema defines it.
type statusResult struct {
	CPU       json.RawMessage `json:"cpu_pct"`
	MemUsed   json.RawMessage `json:"mem_used"`
	MemTotal  json.RawMessage `json:"mem_total"`
	DiskUsed  json.RawMessage `json:"disk_used"`
	DiskTotal json.RawMessage `json:"disk_total"`
	UptimeS   *int64          `json:"uptime_s"`
	Version   string          `json:"version"`
	Update    struct {
		Available json.RawMessage `json:"available"`
	} `json:"update"`
	Link string `json:"link"`
}

func (r *run) serverStatus(a *app) statusResult {
	r.t.Helper()
	ans := a.call("server.status", `{}`)
	if ans.Error != nil {
		r.t.Fatalf("server.status answered error %d %q, want a result", ans.Error.Code, ans.errCode())
	}
	if err := schemas(r.t).Validate("server.status.result", ans.Result); err != nil {
		r.t.Errorf("server.status result does not match its schema: %v", err)
	}
	var res statusResult
	if err := json.Unmarshal(ans.Result, &res); err != nil {
		r.t.Fatalf("server.status result: %v", err)
	}
	return res
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

func isNumber(raw json.RawMessage) bool {
	var n *float64
	return json.Unmarshal(raw, &n) == nil && n != nil
}

// ---- F-04 A1 and F-05 A2: server.status over the wired daemon ----

func TestF04_A1_serverStatusResultValidatesAgainstSchemaAdminOnlyLinkPerConnection(t *testing.T) {
	l, sec := newEnv(t)
	r := start(t, l)
	owner, admin := newKey(t, sec), newKey(t, sec)
	member, viewer := newKey(t, sec), newKey(t, sec)
	ownerDev := r.device(r.member("owner"), 0, owner, false)
	adminDev := r.device(r.member("admin"), 1, admin, false)
	memberDev := r.device(r.member("member"), 2, member, false)
	viewerDev := r.device(r.member("viewer"), 3, viewer, false)

	// Admin and owner get a schema-valid result; the memory size and the disk size are numbers,
	// the other metrics are numbers or null, and update.available is null because no update
	// source runs here, which the schema allows.
	for name, a := range map[string]*app{
		"admin": r.dial(admin, adminDev, "direct"), "owner": r.dial(owner, ownerDev, "relay"),
	} {
		res := r.serverStatus(a)
		for field, raw := range map[string]json.RawMessage{"mem_total": res.MemTotal, "disk_total": res.DiskTotal} {
			if !isNumber(raw) {
				t.Errorf("%s: %s = %s, want a number", name, field, raw)
			}
		}
		for field, raw := range map[string]json.RawMessage{
			"cpu_pct": res.CPU, "mem_used": res.MemUsed, "disk_used": res.DiskUsed,
		} {
			if !isNull(raw) && !isNumber(raw) {
				t.Errorf("%s: %s = %s, want a number or null", name, field, raw)
			}
		}
		if !isNull(res.Update.Available) {
			t.Errorf("%s: update.available = %s, want null", name, res.Update.Available)
		}
		if res.UptimeS == nil || *res.UptimeS < 0 {
			t.Errorf("%s: uptime_s = %v, want a non-negative integer", name, res.UptimeS)
		}
	}

	// A member or a viewer is denied by the generated permission check, and the handler never answers them.
	for name, a := range map[string]*app{
		"member": r.dial(member, memberDev, "direct"), "viewer": r.dial(viewer, viewerDev, "direct"),
	} {
		ans := a.call("server.status", `{}`)
		if ans.Error == nil || ans.errCode() != "permission_denied" || len(ans.Result) != 0 {
			t.Errorf("%s: server.status answered %+v, want permission_denied and no result", name, ans)
		}
	}

	// The same admin device on two connections: each answer carries its own connection's link.
	relay := r.dial(admin, adminDev, "relay")
	direct := r.dial(admin, adminDev, "direct")
	for i, c := range []struct {
		name string
		a    *app
		want string
	}{{"relay", relay, "relay"}, {"direct", direct, "direct"}, {"relay again", relay, "relay"}} {
		if got := r.serverStatus(c.a).Link; got != c.want {
			t.Errorf("%d: %s connection: link = %q, want %q", i, c.name, got, c.want)
		}
	}
	sec.AssertAbsent(t, "daemon log", mustRead(t, l.Log))
}

func TestF04_A1_serverStatusUptimeCountsSecondsSinceStart(t *testing.T) {
	l, sec := newEnv(t)
	r := start(t, l)
	key := newKey(t, sec)
	a := r.dial(key, r.device(r.member("admin"), 1, key, false), "direct")
	first := r.serverStatus(a)
	time.Sleep(1100 * time.Millisecond)
	second := r.serverStatus(a)
	if first.UptimeS == nil || second.UptimeS == nil || *second.UptimeS < *first.UptimeS+1 {
		t.Errorf("uptime_s went %v then %v over 1.1 s, want an increase of at least 1", first.UptimeS, second.UptimeS)
	}
}

func TestF05_A2_serverStatusVersionAndHelloVersion(t *testing.T) {
	l, sec := newEnv(t)
	r := start(t, l)
	key := newKey(t, sec)
	a := r.dial(key, r.device(r.member("admin"), 1, key, false), "direct")
	hello := a.call("hello", `{}`)
	if hello.Error != nil {
		t.Fatalf("hello answered error %q", hello.errCode())
	}
	var h struct {
		Server struct {
			Version string `json:"version"`
		} `json:"server"`
	}
	if err := json.Unmarshal(hello.Result, &h); err != nil {
		t.Fatal(err)
	}
	got := r.serverStatus(a).Version
	if got != version.Version || h.Server.Version != version.Version {
		t.Errorf("server.status version = %q, hello server.version = %q, want both %q (internal/version)", got, h.Server.Version, version.Version)
	}
}

// ---- F-05 update C: server.status update.available ----

// liveUpdate is a status.UpdateSource whose answer a test can change while the daemon runs.
type liveUpdate struct {
	mu sync.Mutex
	v  string
}

func (u *liveUpdate) Available() string { u.mu.Lock(); defer u.mu.Unlock(); return u.v }
func (u *liveUpdate) set(v string)      { u.mu.Lock(); u.v = v; u.mu.Unlock() }

// updateSourceAt is a module at the update order, after status, that provides src as the
// update module does.
func updateSourceAt(src status.UpdateSource) daemon.Module {
	return daemon.Module{Name: "probe-update", Order: daemon.OrderUpdate, Init: func(d *daemon.Deps) error {
		return daemon.Provide[status.UpdateSource](d, src)
	}}
}

func TestF05_C_serverStatusUpdateAvailable(t *testing.T) {
	newer, none := &liveUpdate{v: "1.3.0"}, &liveUpdate{}
	for _, c := range []struct {
		name  string
		extra []daemon.Module
		src   *liveUpdate
		want  string
	}{
		{"source with a newer version", []daemon.Module{updateSourceAt(newer)}, newer, `"1.3.0"`},
		{"source with nothing newer", []daemon.Module{updateSourceAt(none)}, none, "null"},
		{"no source", nil, nil, "null"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, sec := newEnv(t)
			r := start(t, l, c.extra...)
			key := newKey(t, sec)
			a := r.dial(key, r.device(r.member("admin"), 1, key, false), "direct")
			if got := string(bytes.TrimSpace(r.serverStatus(a).Update.Available)); got != c.want {
				t.Errorf("update.available = %s, want %s", got, c.want)
			}
			if c.src == nil {
				return
			}
			// The source is asked on every request: a later check shows at once.
			c.src.set("1.4.0")
			if got := string(bytes.TrimSpace(r.serverStatus(a).Update.Available)); got != `"1.4.0"` {
				t.Errorf("update.available after the source changed = %s, want \"1.4.0\"", got)
			}
		})
	}
}

// ---- F-29: running, relay and hosted of server.status ----

type fakeRunning struct {
	v  status.Running
	ok bool
}

func (f fakeRunning) Running(context.Context) (status.Running, bool) { return f.v, f.ok }

type fakeRelay struct {
	v  status.RelayUse
	ok bool
}

func (f fakeRelay) RelayUse() (status.RelayUse, bool) { return f.v, f.ok }

type fakeHosted struct {
	v  status.Hosted
	ok bool
}

func (f fakeHosted) Hosted() (status.Hosted, bool) { return f.v, f.ok }

// sourcesAt provides the three sources after the status module, as the modules that have
// them do. ok false is a source that does not know.
func sourcesAt(ok bool, containers *int, allowance *int64) daemon.Module {
	return daemon.Module{Name: "probe-sources", Order: daemon.OrderHosted, Init: func(d *daemon.Deps) error {
		return errors.Join(
			daemon.Provide[status.RunningSource](d, fakeRunning{status.Running{Sessions: 2, Terminals: 3, Services: 1, Containers: containers}, ok}),
			daemon.Provide[status.RelaySource](d, fakeRelay{status.RelayUse{UsedBytes: 1048576, AllowanceBytes: allowance}, ok}),
			daemon.Provide[status.HostedSource](d, fakeHosted{status.Hosted{Plan: "Solo", Subscription: "past_due"}, ok}),
		)
	}}
}

// statusMembers asks server.status over a relay link and returns the members of the result.
func statusMembers(t *testing.T, extra ...daemon.Module) map[string]any {
	t.Helper()
	l, sec := newEnv(t)
	r := start(t, l, extra...)
	key := newKey(t, sec)
	a := r.dial(key, r.device(r.member("admin"), 1, key, false), "relay")
	ans := a.call("server.status", `{}`)
	if ans.Error != nil {
		t.Fatalf("server.status answered %q", ans.errCode())
	}
	if err := schemas(t).Validate("server.status.result", ans.Result); err != nil {
		t.Errorf("server.status result does not match its schema: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(ans.Result, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

type fakeLimit int

func (f fakeLimit) ProjectLimit() (int, bool) { return int(f), f > 0 }

// The project module and the status module of a hosted daemon, with a plan that allows limit
// projects (0: it has no limit) and three projects of which one is archived.
func TestF10_serverStatusHasTheProjectsOfAHostedPlan(t *testing.T) {
	for _, c := range []struct {
		name, config string
		limit        fakeLimit
		want         any
	}{
		{"with a limit", `{"hosted":true}`, 3, map[string]any{"active": 2.0, "max": 3.0}},
		{"over the limit", `{"hosted":true}`, 1, map[string]any{"active": 2.0, "max": 1.0}},
		{"without a limit", `{"hosted":true}`, 0, nil},
		{"not hosted", `{}`, 3, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, sec := newEnv(t)
			if err := os.WriteFile(l.Config, []byte(c.config), 0o600); err != nil {
				t.Fatal(err)
			}
			plan := daemon.Module{Name: "probe-plan", Order: daemon.OrderHosted, Init: func(d *daemon.Deps) error {
				return errors.Join(
					daemon.Provide[status.HostedSource](d, fakeHosted{status.Hosted{Plan: "Solo", Subscription: "active"}, true}),
					daemon.Provide[project.LimitSource](d, c.limit),
				)
			}}
			r := start(t, l, moduleAt(t, daemon.OrderProject, "the project module"), plan)
			for i, archived := range []any{nil, nil, 5} {
				if _, err := r.db.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at, archived_at)
					VALUES (?, ?, 'P', ?, 'main', 1, ?)`, fmt.Sprintf("p%d", i), fmt.Sprintf("p%d", i), fmt.Sprintf("/p%d", i), archived); err != nil {
					t.Fatal(err)
				}
			}
			key := newKey(t, sec)
			a := r.dial(key, r.device(r.member("admin"), 1, key, false), "relay")
			ans := a.call("server.status", `{}`)
			if ans.Error != nil {
				t.Fatalf("server.status answered %q", ans.errCode())
			}
			if err := schemas(t).Validate("server.status.result", ans.Result); err != nil {
				t.Errorf("server.status result does not match its schema: %v", err)
			}
			var got struct {
				Hosted map[string]any `json:"hosted"`
			}
			if err := json.Unmarshal(ans.Result, &got); err != nil {
				t.Fatal(err)
			}
			if got.Hosted["plan"] != "Solo" || !reflect.DeepEqual(got.Hosted["projects"], c.want) {
				t.Errorf("hosted = %v, want projects %v", got.Hosted, c.want)
			}
		})
	}
}

func TestF29_serverStatusWithoutSourcesHasNoNewMember(t *testing.T) {
	want := []string{"cpu_pct", "disk_total", "disk_used", "link", "mem_total", "mem_used", "update", "uptime_s", "version"}
	for name, extra := range map[string][]daemon.Module{
		"no source":                 nil,
		"sources that know nothing": {sourcesAt(false, nil, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			if got := slices.Sorted(maps.Keys(statusMembers(t, extra...))); !slices.Equal(got, want) {
				t.Errorf("members = %v, want %v", got, want)
			}
		})
	}
}

func TestF29_serverStatusWithAllSourcesMatchesTheFixture(t *testing.T) {
	var want map[string]any
	if err := json.Unmarshal(mustRead(t, filepath.Join("..", "..", "protocol", "fixtures", "server.status.result.hosted.json")), &want); err != nil {
		t.Fatal(err)
	}
	allowance := int64(53687091200)
	got := statusMembers(t, sourcesAt(true, nil, &allowance))
	// The figures of the machine that runs the test cannot be fixed.
	for _, k := range []string{"cpu_pct", "mem_used", "mem_total", "disk_used", "disk_total", "uptime_s", "version"} {
		if _, ok := got[k]; !ok {
			t.Errorf("member %s is missing", k)
		}
		got[k] = want[k]
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("result = %v, want %v", got, want)
	}
}

func TestF29_serverStatusNullContainersAndAllowance(t *testing.T) {
	containers := 4
	for _, c := range []struct {
		name       string
		containers *int
		allowance  *int64
		running    any
	}{
		{"counted, no limit", &containers, nil, float64(4)},
		{"not counted, no limit", nil, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := statusMembers(t, sourcesAt(true, c.containers, c.allowance))
			running, _ := got["running"].(map[string]any)
			if v, ok := running["containers"]; !ok || v != c.running {
				t.Errorf("running.containers = %v (present %v), want %v", v, ok, c.running)
			}
			relay, _ := got["relay"].(map[string]any)
			if v, ok := relay["allowance_bytes"]; !ok || v != nil {
				t.Errorf("relay.allowance_bytes = %v (present %v), want null", v, ok)
			}
		})
	}
}

// ---- F-32: the hosted methods on a server that is not hosted ----

func TestF32_hostedMethodsAreUnavailableOnAServerThatIsNotHosted(t *testing.T) {
	l, sec := newEnv(t)
	r := start(t, l, moduleAt(t, daemon.OrderHostedAdmin, "the module of wire_hosted_admin.go"))
	key := newKey(t, sec)
	a := r.dial(key, r.device(r.member("owner"), 0, key, false), "direct")
	for method, params := range map[string]string{
		"server.packages.get": `{}`,
		"server.packages.set": `{"packages":["ripgrep"]}`,
		"server.restart":      `{}`,
	} {
		ans := a.call(method, params)
		if ans.errCode() != "unavailable" || len(ans.Result) != 0 {
			t.Errorf("%s answered %q with result %s, want unavailable and no result", method, ans.errCode(), ans.Result)
		}
	}
}

// ---- F-05 A1: the status command over the control socket ----

func TestF05_A1_statusOverCtlPrintsVersionOsArchShortIdNameLinkDevices(t *testing.T) {
	l, sec := newEnv(t)
	// Seed what the daemon reads: the server name in the meta table, the relay in config.json.
	db, err := store.Open(l.DB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('server_name', 'studio-test')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	cfg := config.Default(t.TempDir())
	cfg.SetRelays("wss://relay.test.invalid")
	if err := config.Save(l.Config, cfg); err != nil {
		t.Fatal(err)
	}
	r := start(t, l)
	ownerKey, otherKey, goneKey := newKey(t, sec), newKey(t, sec), newKey(t, sec)
	owner := r.member("owner")
	ownerDev := r.device(owner, 0, ownerKey, false)
	r.device(owner, 1, otherKey, false)
	r.device(owner, 2, goneKey, true) // revoked: not paired any more
	// Only an answer shows that the daemon counts the device as online.
	r.dial(ownerKey, ownerDev, "relay").call("hello", `{}`)

	code, out, errOut := runCLI("status")
	if code != 0 {
		t.Fatalf("status exited %d, stderr %q", code, errOut)
	}
	sec.AssertAbsent(t, "status output", []byte(out+errOut))
	short := identity.Fingerprint(r.srv.ID())
	if strings.Contains(out, r.srv.ID()) {
		t.Errorf("status prints the whole server id, want the short form %q", short)
	}
	head := fmt.Sprintf("%s %s (%s/%s)", brand.Name, version.Version, runtime.GOOS, runtime.GOARCH)
	if !strings.Contains(out, head) {
		t.Errorf("status lacks %q:\n%s", head, out)
	}
	for what, re := range map[string]string{
		"short server id and name": `server\s+` + regexp.QuoteMeta(short) + `\S*\s+name\s+studio-test`,
		"link line":                `(?m)^link\s+relay\s+wss://relay\.test\.invalid`,
		"agent none":               `(?m)^agent\s+none`,
		"sessions none":            `(?m)^sessions\s+none`,
		"devices":                  `devices\s+2 paired,\s+1 online`,
	} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Errorf("status lacks the %s (/%s/):\n%s", what, re, out)
		}
	}
	sec.AssertAbsent(t, "daemon log", mustRead(t, l.Log))
}

func TestF05_A1_statusWithoutDaemonNamesStartCommandNoStackTrace(t *testing.T) {
	newEnv(t) // a fresh home: nothing listens on its control endpoint
	code, out, errOut := runCLI("status")
	if code == 0 || out != "" {
		t.Errorf("status with no daemon: exit %d, stdout %q, want a failure and no stdout", code, out)
	}
	low := strings.ToLower(errOut)
	named := false
	for _, c := range []string{brand.DaemonBinary, brand.SystemdUnit, brand.LaunchAgentLabel, brand.ScheduledTaskName} {
		named = named || strings.Contains(errOut, c)
	}
	if !strings.Contains(low, "not running") || !strings.Contains(low, "start") || !named {
		t.Errorf("stderr %q: want it to say the daemon is not running and name the start command from the brand constants", errOut)
	}
	for _, bad := range []string{"goroutine", "panic", ".go:", "ctl:"} {
		if strings.Contains(errOut, bad) {
			t.Errorf("stderr shows %q, want a plain message, never a stack trace or internal error text:\n%s", bad, errOut)
		}
	}
}

// ---- F-05 A1: the logs command ----

func writeLog(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendLog(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

func jsonLines(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf(`{"time":"2026-12-12T10:00:%02dZ","level":"INFO","msg":"entry %d"}`, i, i+1)
	}
	return out
}

func TestF05_A1_logsTailsFileWithFollowAndN(t *testing.T) {
	l, _ := newEnv(t)
	lines := jsonLines(10)
	writeLog(t, l.Log, lines...)

	for _, args := range [][]string{{"logs", "--lines", "3"}, {"logs", "-n", "3"}} {
		code, out, errOut := runCLI(args...)
		want := strings.Join(lines[7:], "\n") + "\n"
		if code != 0 || out != want {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 0 and exactly the last 3 lines %q", args, code, out, errOut, want)
		}
	}
	short := jsonLines(5)
	writeLog(t, l.Log, short...)
	if code, out, _ := runCLI("logs"); code != 0 || out != strings.Join(short, "\n")+"\n" {
		t.Errorf("logs of a 5-line file without flags: exit %d, stdout %q, want all 5 lines", code, out)
	}
}

// tap is the stdout of a following logs command; after fail it refuses writes, like a closed pipe.
type tap struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	failed bool
}

func (w *tap) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func (w *tap) String() string { w.mu.Lock(); defer w.mu.Unlock(); return w.buf.String() }
func (w *tap) fail()          { w.mu.Lock(); w.failed = true; w.mu.Unlock() }

func (w *tap) waitFor(t *testing.T, what string) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !strings.Contains(w.String(), what) {
		if time.Now().After(deadline) {
			t.Fatalf("logs --follow did not print %q within %v; it printed:\n%s", what, wait, w.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestF05_A1_logsFollowPrintsAppendedLinesAndSurvivesRotation(t *testing.T) {
	l, _ := newEnv(t)
	writeLog(t, l.Log, jsonLines(5)...)
	out := &tap{}
	done := make(chan int, 1)
	go func() {
		var errb bytes.Buffer
		done <- cli.Main([]string{"logs", "--follow", "--lines", "2"}, out, &errb)
	}()
	out.waitFor(t, "entry 5")
	if got := out.String(); !strings.Contains(got, "entry 4") || strings.Contains(got, "entry 3") {
		t.Errorf("--follow --lines 2 started with %q, want only the last 2 lines", got)
	}
	appendLog(t, l.Log, `{"level":"INFO","msg":"appended"}`)
	out.waitFor(t, "appended")

	// Rotation (daemon.OpenLog): the active file becomes .1 and a new one starts.
	if err := os.Rename(l.Log, l.Log+".1"); err != nil {
		t.Fatal(err)
	}
	appendLog(t, l.Log, `{"level":"INFO","msg":"after rotation"}`)
	out.waitFor(t, "after rotation")

	out.fail()
	appendLog(t, l.Log, `{"level":"INFO","msg":"nobody reads this"}`)
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("logs --follow kept running after its output could no longer be written")
	}
}

func TestF05_A1_logsTakesNoPathAndReadsOnlyTheLayoutLog(t *testing.T) {
	l, _ := newEnv(t)
	writeLog(t, l.Log, jsonLines(3)...)
	other := filepath.Join(filepath.Dir(l.Data), "other.log")
	writeLog(t, other, `{"msg":"not the daemon log"}`)
	if code, out, errOut := runCLI("logs"); code != 0 || strings.Count(out, "\n") != 3 {
		t.Fatalf("logs without arguments: exit %d, stdout %q, stderr %q; want the 3 lines of the layout log", code, out, errOut)
	}
	for _, args := range [][]string{
		{"logs", other}, {"logs", "--file", other}, {"logs", "--path", other}, {"logs", "--lines", "abc"}, {"logs", "--lines", "-2"},
	} {
		code, out, errOut := runCLI(args...)
		if code == 0 || out != "" || strings.Contains(out+errOut, "not the daemon log") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want a refusal and no output of another file", args, code, out, errOut)
		}
		for _, bad := range []string{"goroutine", "panic"} {
			if strings.Contains(errOut, bad) {
				t.Errorf("%v: stderr shows %q, want a plain usage error", args, bad)
			}
		}
	}
}

func TestF05_A1_logsWithoutLogFileFailsPlainly(t *testing.T) {
	newEnv(t)
	code, out, errOut := runCLI("logs")
	if code == 0 || out != "" || strings.TrimSpace(errOut) == "" || strings.Contains(errOut, "unknown command") {
		t.Errorf("logs without a log file: exit %d, stdout %q, stderr %q; want a failure with a message", code, out, errOut)
	}
	for _, bad := range []string{"goroutine", "panic", ".go:"} {
		if strings.Contains(errOut, bad) {
			t.Errorf("stderr shows %q, want a plain message", bad)
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
