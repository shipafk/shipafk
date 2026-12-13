package push_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/protocol"
)

// S39 (F-08 per-device settings, quiet hours, device.push.register). F-08 has no
// numbered acceptance criterion for this slice (AC3 and AC4 belong to S41, AC5 to M7);
// the tests come from the F-08 Behavior and edge cases: "Per-device category toggles and
// quiet hours are stored on the server", "quiet hours suppress everything except
// approval unless that is also turned off". Reading fixed by PLAN S39 and decision D-27:
//
//   - Suppressed(settings, category, now) is true when a push of that category must not
//     reach the device: the category toggle is off, or now is inside the quiet window and
//     the category is not approval. Quiet hours are local times of the settings' tz
//     (wall clock, so DST days follow the zone); the window is [from, to), crosses
//     midnight when from > to, and does not exist when from == to or quiet is null.
//   - an unset tz (empty string) means the server default: the zone of the injected clock
//     reading, that is now.Location().
//   - the handlers touch only the calling device (Caller.DeviceID), through the real
//     router; unknown toggles and bad quiet times are refused by the schema, an unknown
//     tz by the handler (invalid_argument); device.push.register validates the pr_ ULID
//     format only and never treats the id as proof of anything.

const (
	memberA = "01J00000000000000000000A0A"
	memberB = "01J00000000000000000000B0B"
	devA1   = "01J00000000000000000000A01"
	devA2   = "01J00000000000000000000A02"
	devB1   = "01J00000000000000000000B01"

	validRegID = "pr_01J0000000000000000000000H"
	otherRegID = "pr_01J0000000000000000000000J"
)

var allCats = []string{"approval", "needs_input", "finished", "failed", "landing", "action", "agent_auth", "member"}

// caller is an rpc.Caller: a device of a member.
type caller struct {
	role           rpc.Role
	member, device string
	pairing        bool
}

func (c *caller) Pairing() bool                { return c.pairing }
func (c *caller) Role() rpc.Role               { return c.role }
func (c *caller) Revoked() bool                { return false }
func (c *caller) MemberID() string             { return c.member }
func (c *caller) DeviceID() string             { return c.device }
func (c *caller) HasProjectAccess(string) bool { return false }

var _ rpc.Caller = (*caller)(nil)

// rig is the real router, the real store (migration 1) and the push service over them,
// with members A (owner, devices A1 and A2) and B (viewer, device B1).
type rig struct {
	db   *sql.DB
	r    *rpc.Router
	svc  *push.Service
	logs *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, m := range [][3]string{{memberA, "Asha", "owner"}, {memberB, "Bo", "viewer"}} {
		if _, err := db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, 1)`, m[0], m[1], m[2]); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
	for i, d := range [][2]string{{devA1, memberA}, {devA2, memberA}, {devB1, memberB}} {
		if _, err := db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
			VALUES (?, ?, 'phone', 'ios', ?, x'01', x'01', 1)`, d[0], d[1], bytes.Repeat([]byte{byte(i + 1)}, 32)); err != nil {
			t.Fatalf("seed device: %v", err)
		}
	}
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	g := &rig{db: db, r: rpc.NewRouter(log), svc: push.New(push.Config{DB: db, Logger: log}), logs: logs}
	g.r.Register("notify.settings.get", g.svc.NotifySettingsGet)
	g.r.Register("notify.settings.set", g.svc.NotifySettingsSet)
	g.r.Register("device.push.register", g.svc.DevicePushRegister)
	return g
}

type answer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (g *rig) call(t *testing.T, who rpc.Principal, method, params string) answer {
	t.Helper()
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	out := g.r.Serve(t.Context(), who, []byte(msg))
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("%s: the answer is not JSON (%d bytes)", method, len(out))
	}
	return a
}

// ok calls method and fails unless it succeeds; it returns the result.
func (g *rig) ok(t *testing.T, who rpc.Principal, method, params string) json.RawMessage {
	t.Helper()
	a := g.call(t, who, method, params)
	if a.Error != nil {
		t.Fatalf("%s: error %d %q, want a result", method, a.Error.Code, a.Error.Data.Code)
	}
	if a.Result == nil {
		t.Fatalf("%s: no result and no error", method)
	}
	return a.Result
}

// refused calls method and fails unless it answers an error with data.code dataCode.
func (g *rig) refused(t *testing.T, who rpc.Principal, method, params, dataCode string) {
	t.Helper()
	a := g.call(t, who, method, params)
	switch {
	case a.Error == nil:
		t.Errorf("%s %.60s: accepted, want %s", method, params, dataCode)
	case a.Error.Data.Code != dataCode:
		t.Errorf("%s %.60s: data.code = %q (error %d), want %q", method, params, a.Error.Data.Code, a.Error.Code, dataCode)
	}
}

// stored is the notify and push_reg_id columns of a device.
func (g *rig) stored(t *testing.T, device string) (notify string, reg sql.NullString) {
	t.Helper()
	if err := g.db.QueryRow(`SELECT notify, push_reg_id FROM devices WHERE id = ?`, device).Scan(&notify, &reg); err != nil {
		t.Fatalf("read device row: %v", err)
	}
	return notify, reg
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return reflect.DeepEqual(x, y)
}

func schemaSet(t *testing.T) *jsonschema.Set {
	t.Helper()
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := jsonschema.Load(sub)
	if err != nil {
		t.Fatalf("load schemas: %v", err)
	}
	return set
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "protocol", "fixtures", filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return strings.TrimSpace(string(b))
}

// mk is a Settings value with every category on except those in off; from == "" means no
// quiet window.
func mk(t *testing.T, tz, from, to string, off ...string) push.Settings {
	t.Helper()
	cats := map[string]bool{}
	for _, c := range allCats {
		cats[c] = !slices.Contains(off, c)
	}
	var quiet any
	if from != "" {
		quiet = map[string]string{"from": from, "to": to}
	}
	b, err := json.Marshal(map[string]any{"categories": cats, "quiet": quiet, "lock_screen_actions": false, "tz": tz})
	if err != nil {
		t.Fatal(err)
	}
	var s push.Settings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("settings JSON does not decode into push.Settings: %v", err)
	}
	return s
}

func utc(mo time.Month, d, h, m int) time.Time { return time.Date(2026, mo, d, h, m, 0, 0, time.UTC) }

type instant struct {
	now   time.Time
	quiet bool
}

// checkWindow checks, for every instant, that finished is suppressed exactly inside the
// window and approval never (all toggles are on in s).
func checkWindow(t *testing.T, s push.Settings, rows []instant) {
	t.Helper()
	for _, r := range rows {
		if got := push.Suppressed(s, "finished", r.now); got != r.quiet {
			t.Errorf("finished at %s: suppressed = %v, want %v", r.now.Format(time.RFC3339), got, r.quiet)
		}
		if push.Suppressed(s, "approval", r.now) {
			t.Errorf("approval at %s: suppressed inside or outside quiet hours with its toggle on", r.now.Format(time.RFC3339))
		}
	}
}

func TestF08_edge_quietHoursSuppressAllButApprovalUnlessApprovalToggledOff(t *testing.T) {
	inside := utc(time.June, 15, 17, 0) // 22:30 Asia/Kolkata
	outside := utc(time.June, 15, 9, 0) // 14:30 Asia/Kolkata
	on := mk(t, "Asia/Kolkata", "22:00", "07:00")
	for _, c := range allCats {
		if got, want := push.Suppressed(on, c, inside), c != "approval"; got != want {
			t.Errorf("%s inside quiet hours: suppressed = %v, want %v", c, got, want)
		}
		if push.Suppressed(on, c, outside) {
			t.Errorf("%s outside quiet hours with its toggle on: suppressed", c)
		}
	}

	// approval turned off by the user: suppressed inside and outside the window.
	offApproval := mk(t, "Asia/Kolkata", "22:00", "07:00", "approval")
	for _, now := range []time.Time{inside, outside} {
		if !push.Suppressed(offApproval, "approval", now) {
			t.Errorf("approval toggled off at %s: not suppressed", now.Format(time.RFC3339))
		}
	}
	if !push.Suppressed(offApproval, "needs_input", inside) || push.Suppressed(offApproval, "needs_input", outside) {
		t.Errorf("turning approval off changed the filter for needs_input")
	}

	// every other category toggled off: suppressed even outside the window.
	for _, c := range allCats {
		if !push.Suppressed(mk(t, "Asia/Kolkata", "22:00", "07:00", c), c, outside) {
			t.Errorf("%s toggled off outside quiet hours: not suppressed", c)
		}
	}

	// no quiet window: only the toggles count.
	none := mk(t, "Asia/Kolkata", "", "")
	for _, c := range allCats {
		if push.Suppressed(none, c, inside) {
			t.Errorf("%s with quiet null: suppressed", c)
		}
	}
	if !push.Suppressed(mk(t, "Asia/Kolkata", "", "", "failed"), "failed", inside) {
		t.Errorf("failed toggled off with quiet null: not suppressed")
	}
}

func TestF08_edge_quietWindowCrossingMidnight(t *testing.T) {
	// 22:00 to 07:00 in Asia/Kolkata (UTC+5:30, no DST): [22:00, 07:00) local.
	s := mk(t, "Asia/Kolkata", "22:00", "07:00")
	checkWindow(t, s, []instant{
		{utc(time.June, 15, 16, 29), false}, // 21:59
		{utc(time.June, 15, 16, 30), true},  // 22:00, the start is inside
		{utc(time.June, 15, 17, 0), true},   // 22:30 (17:00 read as UTC would be outside)
		{utc(time.June, 15, 18, 29), true},  // 23:59
		{utc(time.June, 15, 18, 30), true},  // 00:00 of the next day
		{utc(time.June, 15, 0, 0), true},    // 05:30
		{utc(time.June, 15, 1, 29), true},   // 06:59
		{utc(time.June, 15, 1, 30), false},  // 07:00, the end is outside (01:30 read as UTC would be inside)
		{utc(time.June, 15, 9, 0), false},   // 14:30
	})
}

func TestF08_edge_quietWindowWithinOneDay(t *testing.T) {
	s := mk(t, "Asia/Kolkata", "13:00", "14:00")
	checkWindow(t, s, []instant{
		{utc(time.June, 15, 7, 29), false}, // 12:59
		{utc(time.June, 15, 7, 30), true},  // 13:00
		{utc(time.June, 15, 8, 29), true},  // 13:59
		{utc(time.June, 15, 8, 30), false}, // 14:00
		{utc(time.June, 15, 17, 0), false}, // 22:30, no wrap-around for a same-day window
		{utc(time.June, 15, 20, 0), false}, // 01:30 next day
	})
}

func TestF08_edge_fromEqualsTo(t *testing.T) {
	for _, w := range [][2]string{{"22:00", "22:00"}, {"00:00", "00:00"}, {"07:00", "07:00"}} {
		s := mk(t, "Asia/Kolkata", w[0], w[1])
	scan:
		for h := 0; h < 24; h++ {
			for _, m := range []int{0, 30} {
				now := utc(time.June, 15, h, m)
				for _, c := range allCats {
					if push.Suppressed(s, c, now) {
						t.Errorf("from == to (%s): %s suppressed at %s, want no quiet window", w[0], c, now.Format(time.RFC3339))
						break scan
					}
				}
			}
		}
		// the toggles still apply: from == to only removes the window.
		if !push.Suppressed(mk(t, "Asia/Kolkata", w[0], w[1], "finished"), "finished", utc(time.June, 15, 9, 0)) {
			t.Errorf("from == to (%s) with finished toggled off: not suppressed", w[0])
		}
	}
}

func TestF08_edge_dstTransition(t *testing.T) {
	// America/New_York, 2026. Spring forward: 2026-03-08 02:00 EST becomes 03:00 EDT at
	// 07:00Z. Fall back: 2026-11-01 02:00 EDT becomes 01:00 EST at 06:00Z. The window is
	// read on the wall clock of the zone, so the instants around a shift move with it.
	ny := func(from, to string) push.Settings { return mk(t, "America/New_York", from, to) }

	checkWindow(t, ny("01:00", "03:30"), []instant{
		{utc(time.March, 8, 5, 59), false}, // 00:59 EST
		{utc(time.March, 8, 6, 0), true},   // 01:00 EST
		{utc(time.March, 8, 6, 59), true},  // 01:59 EST
		{utc(time.March, 8, 7, 0), true},   // 03:00 EDT (the 02:xx hour does not exist)
		{utc(time.March, 8, 7, 29), true},  // 03:29 EDT
		{utc(time.March, 8, 7, 30), false}, // 03:30 EDT (a fixed EST offset would read 02:30)
		{utc(time.March, 8, 8, 30), false}, // 04:30 EDT
	})
	checkWindow(t, ny("22:00", "07:00"), []instant{
		{utc(time.March, 8, 2, 59), false},  // 21:59 EST on March 7
		{utc(time.March, 8, 3, 0), true},    // 22:00 EST on March 7
		{utc(time.March, 8, 10, 30), true},  // 06:30 EDT
		{utc(time.March, 8, 11, 0), false},  // 07:00 EDT (a fixed EST offset would read 06:00)
		{utc(time.March, 8, 11, 30), false}, // 07:30 EDT
	})

	checkWindow(t, ny("00:30", "01:30"), []instant{
		{utc(time.November, 1, 4, 29), false}, // 00:29 EDT
		{utc(time.November, 1, 4, 30), true},  // 00:30 EDT
		{utc(time.November, 1, 5, 15), true},  // 01:15 EDT, first pass
		{utc(time.November, 1, 5, 30), false}, // 01:30 EDT
		{utc(time.November, 1, 5, 59), false}, // 01:59 EDT
		{utc(time.November, 1, 6, 0), true},   // 01:00 EST, the repeated hour
		{utc(time.November, 1, 6, 15), true},  // 01:15 EST, second pass
		{utc(time.November, 1, 6, 29), true},  // 01:29 EST
		{utc(time.November, 1, 6, 30), false}, // 01:30 EST
		{utc(time.November, 1, 7, 0), false},  // 02:00 EST
	})
	checkWindow(t, ny("22:00", "07:00"), []instant{
		{utc(time.November, 1, 1, 59), false}, // 21:59 EDT on October 31
		{utc(time.November, 1, 2, 0), true},   // 22:00 EDT on October 31
		{utc(time.November, 1, 4, 0), true},   // 00:00 EDT
		{utc(time.November, 1, 11, 30), true}, // 06:30 EST (a fixed EDT offset would read 07:30)
		{utc(time.November, 1, 12, 0), false}, // 07:00 EST
		{utc(time.November, 1, 20, 0), false}, // 15:00 EST
	})
}

func TestF08_edge_unsetTzUsesServerDefault(t *testing.T) {
	// tz "" is the server default: the zone of the clock reading. Here the server runs at
	// UTC+2; read as UTC, 23:00 local would be 21:00 and outside the window.
	zone := time.FixedZone("server", 2*3600)
	at := func(h, m int) time.Time { return time.Date(2026, time.June, 15, h, m, 0, 0, zone) }
	s := mk(t, "", "22:00", "07:00")
	checkWindow(t, s, []instant{
		{at(21, 59), false},
		{at(22, 0), true},
		{at(23, 0), true},
		{at(6, 59), true},
		{at(7, 0), false},
		{at(12, 0), false},
	})
}

func TestF08_edge_tzdataIsEmbeddedForWindows(t *testing.T) {
	// Windows has no zoneinfo database: the package must link time/tzdata so that
	// time.LoadLocation works for the IANA names the apps send.
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "time/tzdata" {
				found = true
			}
		}
	}
	if !found {
		t.Error(`no non-test file of the package imports "time/tzdata"`)
	}
}

func TestF08_edge_invalidTzRejected(t *testing.T) {
	g := newRig(t)
	a1 := &caller{role: rpc.RoleOwner, member: memberA, device: devA1}
	withTZ := func(tz string) string {
		return `{"categories":{"approval":true,"needs_input":true,"finished":true,"failed":true,"landing":true,"action":false,"agent_auth":true,"member":true},` +
			`"quiet":{"from":"22:00","to":"07:00"},"lock_screen_actions":false,"tz":` + strconv.Quote(tz) + `}`
	}
	for _, tz := range []string{"America/New_York", "Pacific/Auckland", "Asia/Kolkata", "UTC"} {
		g.ok(t, a1, "notify.settings.set", withTZ(tz))
	}
	good := g.ok(t, a1, "notify.settings.get", `{}`)
	before, _ := g.stored(t, devA1)

	for _, tz := range []string{"Mars/Olympus", "Not a zone", "Asia/Nowhere", "../etc/passwd", "/etc/localtime", "Asia/Kolkata "} {
		g.refused(t, a1, "notify.settings.set", withTZ(tz), "invalid_argument")
	}
	if after, _ := g.stored(t, devA1); after != before {
		t.Errorf("a rejected tz changed the stored settings")
	}
	if now := g.ok(t, a1, "notify.settings.get", `{}`); !sameJSON(t, now, good) {
		t.Errorf("settings changed after rejected tz values")
	}
}

func TestF08_B_notifySettingsSetRejectsUnknownToggleAndBadQuiet(t *testing.T) {
	g := newRig(t)
	a1 := &caller{role: rpc.RoleOwner, member: memberA, device: devA1}
	good := fixture(t, "notify.settings.set.params.json")
	g.ok(t, a1, "notify.settings.set", good)
	before, _ := g.stored(t, devA1)

	cats := `"approval":true,"needs_input":true,"finished":true,"failed":true,"landing":true,"action":false,"agent_auth":true,"member":true`
	tail := `,"quiet":null,"lock_screen_actions":false,"tz":"Asia/Kolkata"}`
	for name, params := range map[string]string{
		"unknown toggle":      `{"categories":{` + cats + `,"chat":true}` + tail,
		"missing toggle":      `{"categories":{"approval":true}` + tail,
		"toggle not boolean":  `{"categories":{"approval":"yes","needs_input":true,"finished":true,"failed":true,"landing":true,"action":false,"agent_auth":true,"member":true}` + tail,
		"hour 24":             `{"categories":{` + cats + `},"quiet":{"from":"24:00","to":"07:00"},"lock_screen_actions":false,"tz":"Asia/Kolkata"}`,
		"minute 60":           `{"categories":{` + cats + `},"quiet":{"from":"22:00","to":"07:60"},"lock_screen_actions":false,"tz":"Asia/Kolkata"}`,
		"no leading zero":     `{"categories":{` + cats + `},"quiet":{"from":"2:00","to":"07:00"},"lock_screen_actions":false,"tz":"Asia/Kolkata"}`,
		"quiet half set":      `{"categories":{` + cats + `},"quiet":{"from":"22:00"},"lock_screen_actions":false,"tz":"Asia/Kolkata"}`,
		"missing tz":          `{"categories":{` + cats + `},"quiet":null,"lock_screen_actions":false}`,
		"lock screen as text": `{"categories":{` + cats + `},"quiet":null,"lock_screen_actions":"false","tz":"Asia/Kolkata"}`,
	} {
		t.Run(name, func(t *testing.T) { g.refused(t, a1, "notify.settings.set", params, "invalid_argument") })
	}
	if after, _ := g.stored(t, devA1); after != before {
		t.Errorf("a refused set changed the stored settings")
	}
}

func TestF08_B_notifySettingsGetSetCallingDeviceOnly(t *testing.T) {
	g := newRig(t)
	set := schemaSet(t)
	a1 := &caller{role: rpc.RoleOwner, member: memberA, device: devA1}
	a2 := &caller{role: rpc.RoleOwner, member: memberA, device: devA2} // another device of the same member
	b1 := &caller{role: rpc.RoleViewer, member: memberB, device: devB1}

	// A device that never set anything reads valid defaults: lock-screen actions off
	// (F-08 Behavior), no quiet window.
	for _, who := range []*caller{a1, a2, b1} {
		res := g.ok(t, who, "notify.settings.get", `{}`)
		if err := set.Validate("notify.settings.get.result", res); err != nil {
			t.Fatalf("default settings of %s do not match the schema: %v", who.device, err)
		}
		var s push.Settings
		if err := json.Unmarshal(res, &s); err != nil {
			t.Fatal(err)
		}
		if s.LockScreenActions || s.Quiet != nil {
			t.Errorf("default settings of %s: lock_screen_actions = %v, quiet = %v, want false and null", who.device, s.LockScreenActions, s.Quiet)
		}
	}
	defaults := g.ok(t, a2, "notify.settings.get", `{}`)
	rowA2, _ := g.stored(t, devA2)
	rowB1, _ := g.stored(t, devB1)

	const s1 = `{"categories":{"approval":false,"needs_input":true,"finished":false,"failed":true,"landing":true,"action":true,"agent_auth":false,"member":true},` +
		`"quiet":{"from":"23:15","to":"06:45"},"lock_screen_actions":true,"tz":"Pacific/Auckland"}`
	const s2 = `{"categories":{"approval":true,"needs_input":false,"finished":true,"failed":false,"landing":false,"action":false,"agent_auth":true,"member":false},` +
		`"quiet":null,"lock_screen_actions":false,"tz":"Europe/Berlin"}`

	if res := g.ok(t, a1, "notify.settings.set", s1); !sameJSON(t, res, []byte(`{}`)) {
		t.Errorf("notify.settings.set result = %s, want {}", res)
	}
	if got := g.ok(t, a1, "notify.settings.get", `{}`); !sameJSON(t, got, []byte(s1)) {
		t.Errorf("A1 reads back %s, want what it set", got)
	}
	if row, _ := g.stored(t, devA1); !sameJSON(t, []byte(row), []byte(s1)) {
		t.Errorf("devices.notify of A1 = %s, want the settings JSON", row)
	}
	// The other device of the same member and the device of another member are untouched.
	if got := g.ok(t, a2, "notify.settings.get", `{}`); !sameJSON(t, got, defaults) {
		t.Errorf("A1's set changed what A2 reads: %s", got)
	}
	if row, _ := g.stored(t, devA2); row != rowA2 {
		t.Errorf("A1's set changed the stored row of A2")
	}
	if row, _ := g.stored(t, devB1); row != rowB1 {
		t.Errorf("A1's set changed the stored row of B1")
	}

	// A viewer may set its own settings (x-min-role viewer) and touches nobody else.
	g.ok(t, b1, "notify.settings.set", s2)
	if got := g.ok(t, b1, "notify.settings.get", `{}`); !sameJSON(t, got, []byte(s2)) {
		t.Errorf("B1 reads back %s, want what it set", got)
	}
	if got := g.ok(t, a1, "notify.settings.get", `{}`); !sameJSON(t, got, []byte(s1)) {
		t.Errorf("B1's set changed what A1 reads: %s", got)
	}
	if row, _ := g.stored(t, devA2); row != rowA2 {
		t.Errorf("B1's set changed the stored row of A2")
	}

	// Neither method can name another device: the params carry no device id.
	g.refused(t, a2, "notify.settings.get", `{"device_id":"`+devA1+`"}`, "invalid_argument")
	g.refused(t, a2, "notify.settings.set", `{"device_id":"`+devA1+`",`+s2[1:], "invalid_argument")
	if got := g.ok(t, a1, "notify.settings.get", `{}`); !sameJSON(t, got, []byte(s1)) {
		t.Errorf("A1's settings changed after A2 tried to address it: %s", got)
	}

	// Settings and the push registration are separate columns: neither call clobbers the other.
	g.ok(t, a1, "device.push.register", `{"push_reg_id":"`+validRegID+`"}`)
	if got := g.ok(t, a1, "notify.settings.get", `{}`); !sameJSON(t, got, []byte(s1)) {
		t.Errorf("device.push.register changed the settings: %s", got)
	}
	g.ok(t, a1, "notify.settings.set", s2)
	if _, reg := g.stored(t, devA1); !reg.Valid || reg.String != validRegID {
		t.Errorf("notify.settings.set changed the push registration of A1")
	}
}

func TestF08_B_handlersDenyAConnectionThatIsNotAPairedDevice(t *testing.T) {
	g := newRig(t)
	for _, who := range []rpc.Principal{nil, &caller{pairing: true, role: rpc.RoleOwner, member: memberA, device: devA1}} {
		for params, h := range map[string]rpc.Handler{
			`{}`:                                   g.svc.NotifySettingsGet,
			`{"push_reg_id":"` + validRegID + `"}`: g.svc.DevicePushRegister,
			`{"categories":{"approval":true,"needs_input":true,"finished":true,"failed":true,"landing":true,"action":false,"agent_auth":true,"member":true},"quiet":null,"lock_screen_actions":false,"tz":"UTC"}`: g.svc.NotifySettingsSet,
		} {
			_, err := h(context.Background(), &rpc.Request{Method: "x", Params: json.RawMessage(params), Principal: who})
			var e *rpc.Error
			if !errors.As(err, &e) || e.DataCode != "permission_denied" {
				t.Errorf("handler for %.30s with principal %T: error = %v, want permission_denied", params, who, err)
			}
		}
	}
	if row, reg := g.stored(t, devA1); row != "{}" || reg.Valid {
		t.Errorf("a denied call wrote to the device row")
	}
}

func TestF08_B_pushRegisterValidatesPrFormatOnly(t *testing.T) {
	g := newRig(t)
	a1 := &caller{role: rpc.RoleOwner, member: memberA, device: devA1}
	a2 := &caller{role: rpc.RoleOwner, member: memberA, device: devA2}
	b1 := &caller{role: rpc.RoleViewer, member: memberB, device: devB1}
	reg := func(id string) string { return `{"push_reg_id":"` + id + `"}` }

	// A well-formed id is stored on the calling device only. Nothing is looked up or
	// verified: an id nobody ever issued is accepted.
	if res := g.ok(t, a1, "device.push.register", reg(validRegID)); !sameJSON(t, res, []byte(`{}`)) {
		t.Errorf("device.push.register result = %s, want {}", res)
	}
	if _, got := g.stored(t, devA1); !got.Valid || got.String != validRegID {
		t.Errorf("push_reg_id of A1 = %v, want the registered id", got)
	}
	for _, d := range []string{devA2, devB1} {
		if _, got := g.stored(t, d); got.Valid {
			t.Errorf("push_reg_id of %s set by another device's call", d)
		}
	}

	// A viewer registers its own device; a second call (token refresh) replaces the id.
	g.ok(t, b1, "device.push.register", reg(otherRegID))
	if _, got := g.stored(t, devB1); !got.Valid || got.String != otherRegID {
		t.Errorf("push_reg_id of B1 = %v, want its own id", got)
	}
	if _, got := g.stored(t, devA1); got.String != validRegID {
		t.Errorf("B1's registration changed the id of A1")
	}
	g.ok(t, a1, "device.push.register", reg(otherRegID))
	if _, got := g.stored(t, devA1); got.String != otherRegID {
		t.Errorf("a second registration did not replace the id of A1: %v", got)
	}

	// Presenting an id another device holds proves nothing and changes nothing there.
	g.ok(t, a2, "device.push.register", reg(otherRegID))
	if _, got := g.stored(t, devB1); got.String != otherRegID {
		t.Errorf("A2 registering the id of B1 changed B1's row: %v", got)
	}
	if row, _ := g.stored(t, devA1); row != "{}" {
		t.Errorf("registration touched the settings column: %s", row)
	}

	// Everything but a well-formed pr_ ULID is invalid_argument and stores nothing. The
	// schema pattern accepts a first character above 7, a ULID does not: the handler
	// checks the format itself.
	ulid := strings.TrimPrefix(validRegID, "pr_")
	bad := []string{
		"", ulid, "PR_" + ulid, "pr_" + strings.ToLower(ulid), "pr_" + ulid[:25], "pr_" + ulid + "0",
		"pr_" + ulid[:25] + "U", "pr_" + ulid[:25] + "I", "pr_" + ulid[:25] + "O", "pr_8" + ulid[1:], "pr_ " + ulid[1:],
	}
	_, keep := g.stored(t, devA1)
	for _, id := range bad {
		g.refused(t, a1, "device.push.register", reg(id), "invalid_argument")
	}
	g.refused(t, a1, "device.push.register", `{}`, "invalid_argument")
	g.refused(t, a1, "device.push.register", `{"push_reg_id":"`+validRegID+`","device_id":"`+devA2+`"}`, "invalid_argument")
	if _, got := g.stored(t, devA1); got != keep {
		t.Errorf("a rejected registration changed the stored id: %v", got)
	}

	// The full id never reaches the log, accepted or not.
	for _, id := range []string{validRegID, otherRegID, "pr_8" + ulid[1:]} {
		if strings.Contains(g.logs.String(), id) {
			t.Errorf("a log line holds a full push registration id")
		}
	}
}

func TestF08_B_fixturesValidAndInvalid(t *testing.T) {
	set := schemaSet(t)
	g := newRig(t)
	a1 := &caller{role: rpc.RoleOwner, member: memberA, device: devA1}

	// Valid fixtures validate against their schemas, the invalid result fixture does not ...
	for _, c := range []struct {
		def, file string
		invalid   bool
	}{
		{"notify.settings.get.params", "notify.settings.get.params.json", false},
		{"notify.settings.get.result", "notify.settings.get.result.json", false},
		{"notify.settings.get.result", "notify.settings.get.result.no-quiet.json", false},
		{"notify.settings.set.params", "notify.settings.set.params.json", false},
		{"notify.settings.set.params", "notify.settings.set.params.no-quiet.json", false},
		{"notify.settings.set.result", "notify.settings.set.result.json", false},
		{"device.push.register.params", "device.push.register.params.json", false},
		{"device.push.register.result", "device.push.register.result.json", false},
		{"notify.settings.get.result", "invalid/notify.settings.get.result.category-unknown.json", true},
		{"notify.settings.set.params", "invalid/notify.settings.set.params.lock-screen-string.json", true},
		{"device.push.register.params", "invalid/device.push.register.params.plain-ulid.json", true},
	} {
		if err := set.Validate(c.def, []byte(fixture(t, c.file))); (err != nil) != c.invalid {
			t.Errorf("%s against %s: error = %v, invalid = %v", c.file, c.def, err, c.invalid)
		}
	}

	// ... and the real handlers serve them: set then get round-trips each valid pair.
	for _, c := range []struct{ params, result string }{
		{"notify.settings.set.params.json", "notify.settings.get.result.json"},
		{"notify.settings.set.params.no-quiet.json", "notify.settings.get.result.no-quiet.json"},
	} {
		g.ok(t, a1, "notify.settings.set", fixture(t, c.params))
		got := g.ok(t, a1, "notify.settings.get", fixture(t, "notify.settings.get.params.json"))
		if !sameJSON(t, got, []byte(fixture(t, c.result))) {
			t.Errorf("after set %s, get = %s, want %s", c.params, got, c.result)
		}
		if err := set.Validate("notify.settings.get.result", got); err != nil {
			t.Errorf("get result does not match the schema: %v", err)
		}
	}
	if res := g.ok(t, a1, "device.push.register", fixture(t, "device.push.register.params.json")); !sameJSON(t, res, []byte(fixture(t, "device.push.register.result.json"))) {
		t.Errorf("device.push.register result = %s, want the fixture", res)
	}
	if _, got := g.stored(t, devA1); got.String != validRegID {
		t.Errorf("fixture registration not stored: %v", got)
	}

	// The invalid params fixtures are refused and change nothing.
	before, beforeReg := g.stored(t, devA1)
	g.refused(t, a1, "notify.settings.set", fixture(t, "invalid/notify.settings.set.params.lock-screen-string.json"), "invalid_argument")
	g.refused(t, a1, "device.push.register", fixture(t, "invalid/device.push.register.params.plain-ulid.json"), "invalid_argument")
	if after, afterReg := g.stored(t, devA1); after != before || afterReg != beforeReg {
		t.Errorf("a refused fixture changed the stored row")
	}
}
