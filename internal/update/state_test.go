package update_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/update"
)

// S38c-c1 contract the tests rely on (F-05 update C; D-56 adds the meta keys to SPEC 5.1):
//
//   - update.State is Get(key) (value, ok, err) and Set(key, value); update.NewMetaState(db)
//     keeps it in the meta table (upsert). Control.State nil keeps the check state in memory.
//   - Control loads update_checked_at (RFC3339 UTC), update_available (version or empty) and
//     update_notified (version last announced) once at first use; a loaded available that is
//     not newer than Updater.Current is dropped. Get errors are logged and read as empty.
//   - Check returns ("", nil) at once, with no request and no notice, when Updater.PublicKey is
//     empty. When due it persists update_checked_at before the network call, update_available
//     after Latest, and update_notified BEFORE Notify, so a tag is announced at most once even
//     across a restart. A failing Set is logged and never stops the check or the notice.

var stateKeys = []string{"update_checked_at", "update_available", "update_notified"}

// mapState is a State in memory that records every Set in log, in call order.
type mapState struct {
	mu     sync.Mutex
	vals   map[string]string
	log    *events
	getErr error
	setErr error
	nset   int
}

func newMapState(log *events) *mapState {
	if log == nil {
		log = &events{}
	}
	return &mapState{vals: map[string]string{}, log: log}
}

func (s *mapState) Get(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return "", false, s.getErr
	}
	v, ok := s.vals[key]
	return v, ok, nil
}

func (s *mapState) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nset++
	s.log.add("set " + key + "=" + value)
	if s.setErr != nil {
		return s.setErr
	}
	s.vals[key] = value
	return nil
}

func (s *mapState) put(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vals[key] = value
}

func (s *mapState) value(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vals[key]
	return v, ok
}

func (s *mapState) sets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nset
}

// orderedNotifier records "notify <event>" in log before handing the event to rec.
type orderedNotifier struct {
	rec *recorder
	log *events
}

func (n orderedNotifier) Notify(ctx context.Context, event string, params any, to rpc.Audience) {
	n.log.add("notify " + event)
	n.rec.Notify(ctx, event, params, to)
}

// orderedRT records "request" in log for every request to the release host.
type orderedRT struct {
	log  *events
	next http.RoundTripper
}

func (o orderedRT) RoundTrip(r *http.Request) (*http.Response, error) {
	o.log.add("request")
	return o.next.RoundTrip(r)
}

// logBuf is a log sink safe for the goroutines of the daemon side.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// restarted is a new Control over the same Updater and config, as after a daemon restart.
func (b *bfix) restarted(st update.State, n rpc.Notifier) *update.Control {
	return &update.Control{
		Updater:  b.u,
		Config:   func() (config.Config, error) { return *b.cfg, nil },
		Notifier: n,
		State:    st,
	}
}

func indexOf(list []string, prefix string) int {
	return slices.IndexFunc(list, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func TestF05_C_checkWithoutReleaseKeyMakesNoRequestNoNotice(t *testing.T) {
	b := newB(t)
	b.u.PublicKey = ""
	b.cfg.UpdateCheck = true
	st := newMapState(nil)
	b.ctrl.State = st
	for i := range 3 {
		if v, err := b.ctrl.Check(context.Background()); err != nil || v != "" {
			t.Fatalf("check %d of a build without a release key = %q, %v; want \"\", nil", i, v, err)
		}
		b.clk.Advance(25 * time.Hour)
	}
	if reqs := b.host.requests(); len(reqs) != 0 {
		t.Errorf("a build without a release key asked the release host %d times, want never", len(reqs))
	}
	if n := b.note.events(); len(n) != 0 {
		t.Errorf("a build without a release key sent %d events, want none", len(n))
	}
	if got := b.ctrl.Available(); got != "" {
		t.Errorf("Available = %q, want \"\" for a build that does not poll", got)
	}
	if n := st.sets(); n != 0 {
		t.Errorf("a build without a release key wrote the check state %d times, want no check at all", n)
	}
}

func TestF05_C_checkPersistsCheckedAvailableNotified(t *testing.T) {
	b := newB(t)
	ctx := context.Background()
	order := &events{}
	st := newMapState(order)
	b.ctrl.State = st
	b.ctrl.Notifier = orderedNotifier{rec: b.note, log: order}
	b.u.HTTP = &http.Client{Transport: orderedRT{log: order, next: b.host}}

	now := b.clk.Now()
	if v, err := b.ctrl.Check(ctx); err != nil || v != newVersion {
		t.Fatalf("Check = %q, %v; want %q", v, err, newVersion)
	}
	want := map[string]string{
		"update_checked_at": now.UTC().Format(time.RFC3339),
		"update_available":  newVersion,
		"update_notified":   newVersion,
	}
	for _, k := range stateKeys {
		if got, ok := st.value(k); !ok || got != want[k] {
			t.Errorf("state %s = %q (set %v), want %q", k, got, ok, want[k])
		}
	}
	if got, _ := st.value("update_checked_at"); got != "" {
		ts, err := time.Parse(time.RFC3339, got)
		if err != nil || !ts.Equal(now) || !strings.HasSuffix(got, "Z") {
			t.Errorf("update_checked_at = %q, want the check time %v in RFC3339 UTC", got, now)
		}
	}

	ev := order.all()
	checked, req := indexOf(ev, "set update_checked_at="), indexOf(ev, "request")
	avail, notified, notify := indexOf(ev, "set update_available="), indexOf(ev, "set update_notified="), indexOf(ev, "notify ")
	if checked < 0 || req < 0 || avail < 0 || notified < 0 || notify < 0 {
		t.Fatalf("call order %v: want a Set of each key, a request and a notice", ev)
	}
	if checked > req {
		t.Errorf("call order %v: update_checked_at must be stored before the release host is asked", ev)
	}
	if avail < req {
		t.Errorf("call order %v: update_available must be stored after the release host answered", ev)
	}
	if notified > notify {
		t.Errorf("call order %v: update_notified must be stored BEFORE the notice is sent", ev)
	}
	if n := b.notices(t); len(n) != 1 {
		t.Fatalf("notices = %d, want 1", len(n))
	} else {
		b.wantUpdateAvailable(t, n[0], newVersion)
	}

	// The next due check finds nothing newer: update_available is stored empty, the check time
	// moves, the last announced version stays.
	b.host.setLatest(t, "v"+oldVersion)
	b.clk.Advance(25 * time.Hour)
	later := b.clk.Now()
	if v, err := b.ctrl.Check(ctx); err != nil || v != "" {
		t.Fatalf("Check with nothing newer = %q, %v; want \"\", nil", v, err)
	}
	if got, ok := st.value("update_available"); !ok || got != "" {
		t.Errorf("update_available = %q (set %v), want stored empty when nothing is newer", got, ok)
	}
	if got, _ := st.value("update_checked_at"); got != later.UTC().Format(time.RFC3339) {
		t.Errorf("update_checked_at = %q, want %q after the second check", got, later.UTC().Format(time.RFC3339))
	}
	if got, _ := st.value("update_notified"); got != newVersion {
		t.Errorf("update_notified = %q, want %q kept", got, newVersion)
	}
	if n := b.notices(t); len(n) != 1 {
		t.Errorf("notices = %d, want still 1", len(n))
	}
}

func TestF05_C_restartedControlDoesNotReannounceOrRecheck(t *testing.T) {
	b := newB(t)
	ctx := context.Background()
	st := newMapState(nil)
	b.ctrl.State = st
	if v, err := b.ctrl.Check(ctx); err != nil || v != newVersion {
		t.Fatalf("first check = %q, %v; want %q", v, err, newVersion)
	}
	if n := b.notices(t); len(n) != 1 {
		t.Fatalf("notices after the first check = %d, want 1", len(n))
	}

	// The daemon restarts an hour later: a new Control over the same State.
	asked := len(b.host.requests())
	b.clk.Advance(time.Hour)
	rec := &recorder{}
	c := b.restarted(st, rec)
	if got := c.Available(); got != newVersion {
		t.Errorf("Available of the restarted Control before any check = %q, want the stored %q", got, newVersion)
	}
	if _, err := c.Check(ctx); err != nil {
		t.Fatalf("check inside 24 h after the restart: %v", err)
	}
	if got := len(b.host.requests()); got != asked {
		t.Errorf("the restarted Control asked the release host %d times inside 24 h of the last check, want 0", got-asked)
	}
	if n := rec.events(); len(n) != 0 {
		t.Errorf("the restarted Control sent %d events inside 24 h, want none", len(n))
	}
	if got := c.Available(); got != newVersion {
		t.Errorf("Available after a check that was not due = %q, want %q", got, newVersion)
	}

	// Due again 24 h after the stored check: asked again, the same tag is not announced again.
	b.clk.Advance(24 * time.Hour)
	if v, err := c.Check(ctx); err != nil || v != newVersion {
		t.Fatalf("due check after the restart = %q, %v; want %q", v, err, newVersion)
	}
	if got := len(b.host.requests()); got == asked {
		t.Error("the restarted Control did not ask the release host once the check was due")
	}
	if n := rec.events(); len(n) != 0 {
		t.Errorf("the restarted Control announced %d times a tag already announced before the restart, want 0", len(n))
	}

	// A later tag is announced exactly once.
	b.host.setLatest(t, "v1.4.0")
	for range 2 {
		b.clk.Advance(25 * time.Hour)
		if _, err := c.Check(ctx); err != nil {
			t.Fatalf("check for v1.4.0: %v", err)
		}
	}
	n := rec.events()
	if len(n) != 1 {
		t.Fatalf("notices for v1.4.0 = %d, want exactly 1", len(n))
	}
	b.wantUpdateAvailable(t, n[0], "1.4.0")
	if got, _ := st.value("update_notified"); got != "1.4.0" {
		t.Errorf("update_notified = %q, want 1.4.0", got)
	}

	// A stored check time in the future (the clock went back) counts as due.
	st.put("update_checked_at", b.clk.Now().Add(48*time.Hour).UTC().Format(time.RFC3339))
	asked = len(b.host.requests())
	rec3 := &recorder{}
	c3 := b.restarted(st, rec3)
	if v, err := c3.Check(ctx); err != nil || v != "1.4.0" {
		t.Errorf("check with a stored check time in the future = %q, %v; want 1.4.0", v, err)
	}
	if got := len(b.host.requests()); got == asked {
		t.Error("a stored check time in the future did not count as due")
	}
	if n := rec3.events(); len(n) != 0 {
		t.Errorf("v1.4.0 announced again after a restart: %d notices, want 0", len(n))
	}
}

func TestF05_C_storedAvailableNotNewerThanCurrentIsDropped(t *testing.T) {
	for _, c := range []struct {
		name, stored, want string
	}{
		{"equal to current after an update", oldVersion, ""},
		{"older than current", "1.1.0", ""},
		{"newer than current after a rollback", newVersion, newVersion},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newB(t)
			st := newMapState(nil)
			st.put("update_checked_at", b.clk.Now().UTC().Format(time.RFC3339))
			st.put("update_available", c.stored)
			st.put("update_notified", c.stored)
			ctrl := b.restarted(st, b.note)
			if got := ctrl.Available(); got != c.want {
				t.Errorf("stored update_available %q with Current %q: Available = %q, want %q", c.stored, b.u.Current, got, c.want)
			}
			if n := b.note.events(); len(n) != 0 {
				t.Errorf("loading the state sent %d events, want none", len(n))
			}
		})
	}
}

var errStateDisk = errors.New("state: disk I/O error")

func TestF05_C_stateFailuresAreLoggedAndDoNotStopTheCheck(t *testing.T) {
	for _, c := range []struct {
		name           string
		getErr, setErr bool
	}{
		{"get fails", true, false},
		{"set fails", false, true},
		{"get and set fail", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newB(t)
			ctx := context.Background()
			st := newMapState(nil)
			if c.getErr {
				st.getErr = errStateDisk
			}
			if c.setErr {
				st.setErr = errStateDisk
			}
			var logs logBuf
			b.ctrl.State = st
			b.ctrl.Log = slog.New(slog.NewTextHandler(&logs, nil))

			if v, err := b.ctrl.Check(ctx); err != nil || v != newVersion {
				t.Fatalf("Check with a failing state = %q, %v; want %q", v, err, newVersion)
			}
			if len(b.host.requests()) == 0 {
				t.Error("the check did not ask the release host")
			}
			n := b.notices(t)
			if len(n) != 1 {
				t.Fatalf("notices = %d, want 1 despite the failing state", len(n))
			}
			b.wantUpdateAvailable(t, n[0], newVersion)
			if got := b.ctrl.Available(); got != newVersion {
				t.Errorf("Available = %q, want %q", got, newVersion)
			}

			// The next due check in the same run does not announce the same tag again.
			b.clk.Advance(25 * time.Hour)
			if _, err := b.ctrl.Check(ctx); err != nil {
				t.Fatalf("second due check: %v", err)
			}
			if n := b.notices(t); len(n) != 1 {
				t.Errorf("notices after a second due check = %d, want still 1 in this run", len(n))
			}

			out := logs.String()
			if strings.TrimSpace(out) == "" {
				t.Error("the state failure was not logged")
			}
			for _, u := range []string{brand.ReleaseAPIURL, brand.ReleaseDownloadURL} {
				if strings.Contains(out, u) {
					t.Errorf("the log names a release URL:\n%s", out)
				}
			}
		})
	}
}

func openStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func metaKeys(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT key FROM meta ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestF05_C_metaStateOverARealStore(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "state.db"))
	before := metaKeys(t, db)
	st := update.NewMetaState(db)

	if v, ok, err := st.Get("update_available"); v != "" || ok || err != nil {
		t.Errorf("Get of a missing key = %q, %v, %v; want \"\", false, nil", v, ok, err)
	}
	for _, v := range []string{newVersion, "1.4.0", ""} {
		if err := st.Set("update_available", v); err != nil {
			t.Fatalf("Set update_available %q: %v", v, err)
		}
		if got, ok, err := st.Get("update_available"); got != v || !ok || err != nil {
			t.Errorf("Get after Set %q = %q, %v, %v; want %q, true, nil", v, got, ok, err, v)
		}
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM meta WHERE key = 'update_available'`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("meta rows for update_available = %d (%v), want 1 (Set updates in place)", rows, err)
	}
	if err := st.Set("update_checked_at", "2026-12-13T09:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := st.Set("update_notified", newVersion); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(before), stateKeys...)
	slices.Sort(want)
	if got := metaKeys(t, db); !slices.Equal(got, want) {
		t.Errorf("meta keys = %v, want the original %v plus the three update keys", got, before)
	}

	// A Control over the store keeps its state across a reopen of the database.
	path := filepath.Join(t.TempDir(), "restart.db")
	first := openStore(t, path)
	b := newB(t)
	b.ctrl.State = update.NewMetaState(first)
	if v, err := b.ctrl.Check(context.Background()); err != nil || v != newVersion {
		t.Fatalf("Check over the store = %q, %v; want %q", v, err, newVersion)
	}
	first.Close()
	rec := &recorder{}
	c := b.restarted(update.NewMetaState(openStore(t, path)), rec)
	if got := c.Available(); got != newVersion {
		t.Errorf("Available after reopening the store = %q, want %q", got, newVersion)
	}
	asked := len(b.host.requests())
	b.clk.Advance(time.Hour)
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(b.host.requests()); got != asked || len(rec.events()) != 0 {
		t.Errorf("after reopening the store: %d requests and %d notices inside 24 h, want none", got-asked, len(rec.events()))
	}
}
