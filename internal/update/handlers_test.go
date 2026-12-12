package update_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/release"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/update"
)

// S38b contract the tests rely on (F-05 has no numbered criterion for the RPC, the notice and
// the CLI; SPEC 6.2 server.update.start and 6.3 server.notice define them). Black box through
// the router and the control socket, with the S38a fixtures of update_test.go:
//
//   - update.Control (internal/update/handlers.go) is built from the Updater, a Config func read on
//     every check, an rpc.Notifier and a Sessions func (live sessions an update parks; the
//     daemon passes a parker reporting 0 until F-13). Its ServerUpdateStart method is registered
//     through router.Register("server.update.start", ...) only, so the generated table (admin,
//     proof never, server scope) decides who may call it.
//   - server.update.start returns {from,to,sessions_to_park} as soon as the newest release
//     is known and the update runs in the background on a context that outlives the request:
//     from = Updater.Current, to = the release version without a leading "v" (the SPEC example
//     "1.0.1"), sessions_to_park = Sessions(). Errors use the schema codes: an update already
//     running, nothing newer (also a downgrade) and a build without release key are
//     failed_precondition; a release host that cannot be asked is unavailable. Verification
//     happens in the background job: Wait returns its error, nothing is installed.
//   - Check is the daily check: when update.Due says so (config key update_check, Updater.Clock)
//     it asks Latest; a tag newer than Current sets Available and sends ONE server.notice
//     {"notice":"update_available","version":"<version>"} to rpc.AudienceAdmins per tag, never a
//     URL. A disabled check makes no network call at all.
//   - the control command CtlCommand ("update") serves the CLI: `update --check` only looks and
//     prints, `update` starts the update and prints the versions.
//   - wire_update.go registers module "update" at daemon.OrderUpdate.

const wireTimeout = 10 * time.Second

// ---- principals, notifier, answers ----

type principal struct {
	role    rpc.Role
	pairing bool
}

func (p principal) Pairing() bool  { return p.pairing }
func (p principal) Role() rpc.Role { return p.role }
func (p principal) Revoked() bool  { return false }

type sentEvent struct {
	event  string
	params map[string]json.RawMessage
	to     rpc.Audience
}

type recorder struct {
	mu   sync.Mutex
	list []sentEvent
}

func (r *recorder) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	b, err := json.Marshal(params)
	var m map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil {
		m = map[string]json.RawMessage{"unencodable": json.RawMessage(`true`)}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, sentEvent{event: event, params: m, to: to})
}

func (r *recorder) events() []sentEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.list)
}

type answer struct {
	Result map[string]json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Code         string `json:"code"`
			RequiredRole string `json:"required_role"`
		} `json:"data"`
	} `json:"error"`
}

func (a answer) str(t *testing.T, key string) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(a.Result[key], &s); err != nil {
		t.Errorf("result member %q = %s, want a string", key, a.Result[key])
	}
	return s
}

// gateParker holds the update inside Park until release, so a test sees the state of a
// running update.
type gateParker struct {
	log     *events
	entered chan struct{}
	gate    chan struct{}
}

func newGate(log *events) *gateParker {
	return &gateParker{log: log, entered: make(chan struct{}, 4), gate: make(chan struct{})}
}

func (g *gateParker) Park(ctx context.Context) (int, error) {
	g.log.add("park")
	g.entered <- struct{}{}
	select {
	case <-g.gate:
		return 0, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// ---- fixture ----

type bfix struct {
	*fixture
	ctrl   *update.Control
	note   *recorder
	cfg    *config.Config
	router *rpc.Router
}

// newB is the S38a fixture with release v1.3.0 published, a Control over it and a router
// that serves server.update.start only through Register.
func newB(t *testing.T) *bfix {
	t.Helper()
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	cfg := config.Default(t.TempDir())
	b := &bfix{fixture: f, note: &recorder{}, cfg: &cfg, router: rpc.NewRouter(slog.New(slog.DiscardHandler))}
	b.ctrl = &update.Control{
		Updater:  f.u,
		Config:   func() (config.Config, error) { return *b.cfg, nil },
		Notifier: b.note,
		Sessions: func() int { return 2 },
	}
	b.router.Register("server.update.start", b.ctrl.ServerUpdateStart)
	return b
}

// start sends server.update.start as p. It may run on the goroutine of fixture.run, so it
// reports with Errorf.
func (b *bfix) start(ctx context.Context, t *testing.T, p rpc.Principal) answer {
	t.Helper()
	out := b.router.Serve(ctx, p, []byte(`{"jsonrpc":"2.0","id":1,"method":"server.update.start","params":{}}`))
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Errorf("answer %q is not JSON: %v", out, err)
	}
	return a
}

func (a answer) wantCode(t *testing.T, code string) {
	t.Helper()
	if a.Error == nil {
		t.Errorf("got a result %v, want error %q", a.Result, code)
		return
	}
	if a.Error.Code != -32000 || a.Error.Data.Code != code || a.Error.Message == "" {
		t.Errorf("error = %+v, want -32000 with data.code %q and a message", *a.Error, code)
	}
}

func (b *bfix) assertNothingHappened(t *testing.T) {
	t.Helper()
	b.assertUntouched(t)
	if reqs := b.host.requests(); len(reqs) != 0 {
		t.Errorf("release host asked: %v, want no request", reqs)
	}
}

func versionOf(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("version member %s: %v", raw, err)
	}
	return s
}

// ---- server.update.start ----

func TestF05_B_serverUpdateStartAdminOnlyReturnsFromToAndSessionsToPark(t *testing.T) {
	for _, role := range []rpc.Role{rpc.RoleAdmin, rpc.RoleOwner} {
		t.Run(role.String(), func(t *testing.T) {
			b := newB(t)
			gp := newGate(b.log)
			b.u.Parker = gp
			var waitErr error
			b.run(t, func() {
				ctx, cancel := context.WithCancel(context.Background())
				a := b.start(ctx, t, principal{role: role})
				cancel() // the request is over; the update must go on
				if a.Error != nil || len(a.Result) != 3 {
					t.Errorf("answer = %+v, want a result of exactly from, to and sessions_to_park", a)
					return
				}
				if got := a.str(t, "from"); got != oldVersion {
					t.Errorf("from = %q, want %q", got, oldVersion)
				}
				if got := a.str(t, "to"); got != newVersion {
					t.Errorf("to = %q, want %q (the release version, no leading v)", got, newVersion)
				}
				var n int
				if err := json.Unmarshal(a.Result["sessions_to_park"], &n); err != nil || n != 2 {
					t.Errorf("sessions_to_park = %s (%v), want 2 from Sessions()", a.Result["sessions_to_park"], err)
				}
				select {
				case <-gp.entered:
				case <-time.After(wireTimeout):
					t.Error("the update did not start in the background")
					close(gp.gate)
					return
				}
				// The answer came while sessions are being parked: nothing is swapped yet.
				b.assertBinaries(t, oldVersion)
				close(gp.gate)
				waitErr = b.ctrl.Wait()
			})
			if waitErr != nil {
				t.Fatalf("background update: %v", waitErr)
			}
			b.assertBinaries(t, newVersion)
			b.assertOnlyBinaries(t)
			log := b.log.all()
			if park, restart := slices.Index(log, "park"), slices.Index(log, "restart"); park < 0 || restart < park {
				t.Errorf("calls = %v, want a park, then a service restart", log)
			}
		})
	}
}

func TestF05_B_serverUpdateStartViewerAndMemberPermissionDenied(t *testing.T) {
	for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember} {
		t.Run(role.String(), func(t *testing.T) {
			b := newB(t)
			a := b.start(context.Background(), t, principal{role: role})
			a.wantCode(t, "permission_denied")
			if a.Error != nil && a.Error.Data.RequiredRole != "admin" {
				t.Errorf("required_role = %q, want admin", a.Error.Data.RequiredRole)
			}
			b.assertNothingHappened(t)
		})
	}
	t.Run("pairing connection", func(t *testing.T) {
		b := newB(t)
		b.start(context.Background(), t, principal{pairing: true}).wantCode(t, "unauthenticated")
		b.assertNothingHappened(t)
	})
	t.Run("no role", func(t *testing.T) {
		b := newB(t)
		b.start(context.Background(), t, principal{}).wantCode(t, "permission_denied")
		b.assertNothingHappened(t)
	})
}

func TestF05_B_serverUpdateStartRefusedWhileAnotherUpdateRuns(t *testing.T) {
	b := newB(t)
	gp := newGate(b.log)
	b.u.Parker = gp
	var waitErr error
	b.run(t, func() {
		admin := principal{role: rpc.RoleAdmin}
		if a := b.start(context.Background(), t, admin); a.Error != nil {
			t.Errorf("first update refused: %+v", *a.Error)
			return
		}
		select {
		case <-gp.entered:
		case <-time.After(wireTimeout):
			t.Error("the update did not start in the background")
			close(gp.gate)
			return
		}
		b.start(context.Background(), t, admin).wantCode(t, "failed_precondition")
		close(gp.gate)
		waitErr = b.ctrl.Wait()
	})
	if waitErr != nil {
		t.Fatalf("background update: %v", waitErr)
	}
	b.assertBinaries(t, newVersion)
	if n := strings.Count(strings.Join(b.log.all(), " "), "park"); n != 1 {
		t.Errorf("sessions parked %d times, want one update", n)
	}
}

func TestF05_B_serverUpdateStartNothingNewerFailedPrecondition(t *testing.T) {
	for _, tag := range []string{"v" + oldVersion, "v1.1.0"} {
		t.Run(tag, func(t *testing.T) {
			b := newB(t)
			b.host.setLatest(t, tag)
			b.start(context.Background(), t, principal{role: rpc.RoleAdmin}).wantCode(t, "failed_precondition")
			if err := b.ctrl.Wait(); err != nil {
				t.Errorf("Wait after a refused start = %v, want nil", err)
			}
			b.assertUntouched(t)
			b.assertNoArchiveDownload(t)
		})
	}
}

func TestF05_B_serverUpdateStartBuildWithoutKeyFailedPrecondition(t *testing.T) {
	b := newB(t)
	b.u.PublicKey = ""
	b.start(context.Background(), t, principal{role: rpc.RoleAdmin}).wantCode(t, "failed_precondition")
	b.assertUntouched(t)
	b.assertNoArchiveDownload(t)
}

func TestF05_B_serverUpdateStartReleaseHostDownUnavailable(t *testing.T) {
	b := newB(t)
	b.host.mu.Lock()
	clear(b.host.body) // the host answers 404 to everything
	b.host.mu.Unlock()
	b.start(context.Background(), t, principal{role: rpc.RoleAdmin}).wantCode(t, "unavailable")
	b.assertUntouched(t)
}

func TestF05_B_serverUpdateStartTamperedReleaseNothingInstalled(t *testing.T) {
	b := newB(t)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b.host.publish(t, signed(t, other, newTag, cliBody(newVersion), daemonBody(newVersion)))
	var waitErr error
	b.run(t, func() {
		if a := b.start(context.Background(), t, principal{role: rpc.RoleAdmin}); a.Error != nil {
			t.Errorf("start refused: %+v", *a.Error)
			return
		}
		waitErr = b.ctrl.Wait()
	})
	wantSignatureCheckFailed(t, waitErr)
	b.assertUntouched(t)
}

// ---- the daily check and the notice ----

func (b *bfix) notices(t *testing.T) []sentEvent {
	t.Helper()
	var out []sentEvent
	for _, e := range b.note.events() {
		if e.event != "server.notice" {
			t.Errorf("event %q sent, want only server.notice", e.event)
			continue
		}
		out = append(out, e)
	}
	return out
}

func (b *bfix) wantUpdateAvailable(t *testing.T, e sentEvent, version string) {
	t.Helper()
	if len(e.params) != 2 || versionOf(t, e.params["notice"]) != "update_available" {
		t.Fatalf("notice params = %v, want exactly notice and version", e.params)
	}
	v := versionOf(t, e.params["version"])
	if c, err := release.Compare(v, version); err != nil || c != 0 {
		t.Errorf("notice version = %q, want %q", v, version)
	}
	if strings.Contains(string(e.params["version"]), "http") || strings.Contains(v, brand.ReleaseDownloadURL) {
		t.Errorf("the notice leaks a release URL: %v", e.params)
	}
	if e.to.Kind != rpc.AudienceAdmins {
		t.Errorf("notice audience = %+v, want admins", e.to)
	}
}

func TestF05_B_updateAvailableNoticeEmittedOnce(t *testing.T) {
	b := newB(t)
	ctx := context.Background()

	v, err := b.ctrl.Check(ctx)
	if err != nil || v != newVersion {
		t.Fatalf("first check = %q, %v; want %q", v, err, newVersion)
	}
	if got := b.ctrl.Available(); got != newVersion {
		t.Errorf("Available = %q, want %q", got, newVersion)
	}
	if n := b.notices(t); len(n) != 1 {
		t.Fatalf("notices after the first check = %d, want 1", len(n))
	} else {
		b.wantUpdateAvailable(t, n[0], newVersion)
	}

	// Not due again within a day: no new request, no new notice.
	asked := len(b.host.requests())
	b.clk.Advance(time.Hour)
	b.ctrl.Check(ctx)
	if got := len(b.host.requests()); got != asked || len(b.notices(t)) != 1 {
		t.Errorf("a check within 24 h made %d requests and %d notices in total, want none new", got-asked, len(b.notices(t)))
	}

	// Due again, same tag: asked again, still one notice.
	b.clk.Advance(25 * time.Hour)
	b.ctrl.Check(ctx)
	if len(b.host.requests()) == asked || len(b.notices(t)) != 1 {
		t.Errorf("the next daily check asked %d times and %d notices exist, want it asked and still 1 notice",
			len(b.host.requests())-asked, len(b.notices(t)))
	}

	// A newer tag is announced once more.
	b.host.setLatest(t, "v1.4.0")
	b.clk.Advance(25 * time.Hour)
	b.ctrl.Check(ctx)
	b.clk.Advance(25 * time.Hour)
	b.ctrl.Check(ctx)
	n := b.notices(t)
	if len(n) != 2 {
		t.Fatalf("notices after v1.4.0 = %d, want 2 (one per tag)", len(n))
	}
	b.wantUpdateAvailable(t, n[1], "1.4.0")
	if got := b.ctrl.Available(); got != "1.4.0" {
		t.Errorf("Available = %q, want 1.4.0", got)
	}
}

func TestF05_B_noNoticeWhenCurrentOrOlderOrHostDown(t *testing.T) {
	for _, tag := range []string{"v" + oldVersion, "v1.1.0", "v1.2.0-rc.1"} {
		t.Run(tag, func(t *testing.T) {
			b := newB(t)
			b.host.setLatest(t, tag)
			if v, err := b.ctrl.Check(context.Background()); err != nil || v != "" {
				t.Errorf("Check = %q, %v; want no update and no error", v, err)
			}
			if n := b.note.events(); len(n) != 0 || b.ctrl.Available() != "" {
				t.Errorf("events %v, available %q; want none", n, b.ctrl.Available())
			}
		})
	}
	t.Run("host down", func(t *testing.T) {
		b := newB(t)
		b.host.mu.Lock()
		clear(b.host.body)
		b.host.mu.Unlock()
		if _, err := b.ctrl.Check(context.Background()); err == nil {
			t.Error("Check with an unreachable release host returned no error")
		}
		if n := b.note.events(); len(n) != 0 {
			t.Errorf("events %v, want none", n)
		}
	})
}

func TestF05_B_updateCheckDisabledByConfig(t *testing.T) {
	b := newB(t)
	b.cfg.UpdateCheck = false
	for i := range 4 {
		if v, err := b.ctrl.Check(context.Background()); err != nil || v != "" {
			t.Fatalf("check %d with update_check false = %q, %v; want nothing", i, v, err)
		}
		b.clk.Advance(48 * time.Hour)
	}
	b.assertNothingHappened(t)
	if n := b.note.events(); len(n) != 0 || b.ctrl.Available() != "" {
		t.Errorf("events %v, available %q; want none while the check is disabled", n, b.ctrl.Available())
	}
	// The key is read on every check: turning it back on takes effect at once.
	b.cfg.UpdateCheck = true
	if v, err := b.ctrl.Check(context.Background()); err != nil || v != newVersion {
		t.Errorf("check after re-enabling = %q, %v; want %q", v, err, newVersion)
	}
}

func TestF05_B_updateModuleRegisteredAtOrderUpdate(t *testing.T) {
	for _, m := range daemon.Registered() {
		if m.Name == "update" {
			if m.Order != daemon.OrderUpdate {
				t.Errorf("update module order = %d, want daemon.OrderUpdate (%d)", m.Order, daemon.OrderUpdate)
			}
			return
		}
	}
	t.Error(`no daemon module named "update"`)
}

// ---- the CLI over the control socket ----

var userSeq atomic.Int64

// ctlEnv points HOME and friends at a short directory (macOS holds only 103 bytes of socket
// path) so the CLI, which derives the layout from the environment, finds the control socket
// of the test.
func ctlEnv(t *testing.T) platform.Layout {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "up")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	t.Setenv("USERNAME", fmt.Sprintf("uptest%d-%d", os.Getpid(), userSeq.Add(1)))
	return platform.Paths(runtime.GOOS, os.Getenv, home)
}

// serveCtl serves the update control command of c as the daemon does.
func serveCtl(t *testing.T, l platform.Layout, c *update.Control) {
	t.Helper()
	if err := os.MkdirAll(l.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := ctl.Listen(l)
	if err != nil {
		t.Fatal(err)
	}
	s := ctl.NewServer(slog.New(slog.DiscardHandler))
	if err := s.Handle(update.CtlCommand, c.Ctl); err != nil {
		t.Fatal(err)
	}
	s.Start(ln)
	t.Cleanup(func() { s.Close() })
}

func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = cli.Main(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestF05_B_cliUpdateCheckPrintsAvailableVersionWithoutChangingAnything(t *testing.T) {
	b := newB(t)
	serveCtl(t, ctlEnv(t), b.ctrl)
	code, out, errOut := runCLI("update", "--check")
	if code != 0 {
		t.Fatalf("update --check exited %d; stdout %q stderr %q", code, out, errOut)
	}
	if !strings.Contains(out, newVersion) || !strings.Contains(out, oldVersion) {
		t.Errorf("stdout %q, want the current version %s and the available version %s", out, oldVersion, newVersion)
	}
	if strings.Contains(out, "http") || strings.Contains(out, brand.ReleaseDownloadURL) {
		t.Errorf("stdout %q shows a release URL", out)
	}
	b.assertUntouched(t)
	b.assertNoArchiveDownload(t)
	for _, r := range b.host.requests() {
		if r != brand.ReleaseAPIURL {
			t.Errorf("--check asked %s, want only the latest-release lookup", r)
		}
	}
	if n := b.note.events(); len(n) != 0 {
		t.Errorf("--check sent events %v, want none", n)
	}
}

func TestF05_B_cliUpdateCheckWhenUpToDateSaysSoWithoutChangingAnything(t *testing.T) {
	b := newB(t)
	b.host.setLatest(t, "v"+oldVersion)
	serveCtl(t, ctlEnv(t), b.ctrl)
	code, out, errOut := runCLI("update", "--check")
	if code != 0 || !strings.Contains(out, oldVersion) || strings.Contains(out, newVersion) {
		t.Errorf("update --check = %d, stdout %q, stderr %q; want 0 and only the current version", code, out, errOut)
	}
	b.assertUntouched(t)
}

func TestF05_B_cliUpdateStartsTheUpdateAndPrintsFromAndTo(t *testing.T) {
	b := newB(t)
	serveCtl(t, ctlEnv(t), b.ctrl)
	var code int
	var out, errOut string
	var waitErr error
	b.run(t, func() {
		code, out, errOut = runCLI("update")
		waitErr = b.ctrl.Wait()
	})
	if code != 0 || waitErr != nil {
		t.Fatalf("update exited %d (%v); stdout %q stderr %q", code, waitErr, out, errOut)
	}
	if !strings.Contains(out, oldVersion) || !strings.Contains(out, newVersion) {
		t.Errorf("stdout %q, want the versions %s and %s", out, oldVersion, newVersion)
	}
	b.assertBinaries(t, newVersion)
	b.assertOnlyBinaries(t)
}

func TestF05_B_cliUpdateDaemonNotRunning(t *testing.T) {
	ctlEnv(t)
	code, out, errOut := runCLI("update", "--check")
	if code == 0 || out != "" || errOut == "" {
		t.Errorf("update --check without a daemon = %d, stdout %q, stderr %q; want non-zero, no stdout, an explanation", code, out, errOut)
	}
	if !strings.Contains(errOut, "not running") {
		t.Errorf("stderr %q, want it to say the daemon is not running, as status does", errOut)
	}
}
