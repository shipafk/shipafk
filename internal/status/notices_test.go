package status_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/store"
)

const ntGiB = int64(1) << 30

type ntEvent struct {
	device string // empty for an event sent to the audience
	params map[string]any
}

type ntPush struct {
	ids      []string
	category string
	content  push.Content
}

// ntRig is a fake reader, fake clock and recording senders. The fake clock runs the
// watcher inside Advance, so every check has ended when a call returns.
type ntRig struct {
	t       *testing.T
	clk     *clock.Fake
	db      *sql.DB
	metrics status.Metrics
	reads   int
	sent    []ntEvent
	hooks   []func(string)
	pushes  []ntPush
	pushErr error
}

func (r *ntRig) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	r.record("", event, params, to)
}

func (r *ntRig) NotifyDevice(_ context.Context, id, event string, params any, to rpc.Audience) {
	r.record(id, event, params, to)
}

func (r *ntRig) OnConnect(fn func(string)) { r.hooks = append(r.hooks, fn) }

func (r *ntRig) record(device, event string, params any, to rpc.Audience) {
	r.t.Helper()
	if event != "server.notice" {
		r.t.Errorf("event %q, want server.notice", event)
	}
	if to != (rpc.Audience{Kind: rpc.AudienceAdmins}) {
		r.t.Errorf("audience %+v, want the admins", to)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := schemas(r.t).Validate("server.notice.params", raw); err != nil {
		r.t.Errorf("params %s do not match the schema: %v", raw, err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		r.t.Fatal(err)
	}
	r.sent = append(r.sent, ntEvent{device, p})
}

type ntSender struct{ r *ntRig }

func (s ntSender) Notify(_ context.Context, ids []string, category string, c push.Content) error {
	if s.r.pushErr != nil {
		return s.r.pushErr
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	s.r.pushes = append(s.r.pushes, ntPush{ids, category, c})
	return nil
}

func ntNew(t *testing.T) *ntRig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := &ntRig{t: t, clk: clock.NewFake(time.Unix(1765000000, 0)), db: db}
	r.disk(100*ntGiB, 50*ntGiB)
	r.memory(8 * ntGiB)
	return r
}

func (r *ntRig) config(switches ...string) status.NoticeConfig {
	return status.NoticeConfig{
		DB: r.db, Notifier: r, Push: ntSender{r}, Clock: r.clk, Connections: r,
		Features: feature.New(switches, nil),
		Read: func(context.Context) status.Metrics {
			r.reads++
			return r.metrics
		},
	}
}

// start runs the watcher with teams on, including its first check, and returns its stop.
func (r *ntRig) start() (stop func()) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wait := status.StartNotices(ctx, r.config("teams"))
	stop = func() { cancel(); wait() }
	r.t.Cleanup(stop)
	r.clk.Advance(0)
	return stop
}

func (r *ntRig) disk(total, free int64) {
	used := total - free
	r.metrics.DiskTotal, r.metrics.DiskUsed = &total, &used
}

// memory sets the available memory of a 16 GiB server.
func (r *ntRig) memory(available int64) {
	total := 16 * ntGiB
	used := total - available
	r.metrics.MemTotal, r.metrics.MemUsed = &total, &used
}

func (r *ntRig) minutes(n int) { r.clk.Advance(time.Duration(n) * time.Minute) }

func (r *ntRig) connect(id string) {
	for _, fn := range r.hooks {
		fn(id)
	}
}

// expect takes the events sent since the last call and compares them.
func (r *ntRig) expect(what string, want ...ntEvent) {
	r.t.Helper()
	got := r.sent
	r.sent = nil
	if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		r.t.Fatalf("%s: sent %+v, want %+v", what, got, want)
	}
}

func ntDisk(device string, total, free int64, ended bool) ntEvent {
	p := map[string]any{"notice": "disk_low", "disk_used": float64(total - free), "disk_total": float64(total)}
	if ended {
		p["ended"] = true
	}
	return ntEvent{device, p}
}

func ntMemory(device string, ended bool) ntEvent {
	p := map[string]any{"notice": "memory_low"}
	if ended {
		p["ended"] = true
	}
	return ntEvent{device, p}
}

func TestF29_2_freeSpaceUnder10PercentSendsOneNoticeAndALaterDeviceGetsIt(t *testing.T) {
	r := ntNew(t)
	total := 100 * ntGiB
	r.start()
	r.connect("early")
	r.expect("enough space")

	r.disk(total, 9*ntGiB)
	r.minutes(4)
	r.expect("before the next disk check")
	r.minutes(1)
	r.expect("under 10 percent", ntDisk("", total, 9*ntGiB, false))
	r.minutes(60)
	r.expect("still low")

	r.connect("later")
	r.expect("a device that connects while it lasts", ntDisk("later", total, 9*ntGiB, false))
}

func TestF29_2_valuesAroundTheLimitSendNoMoreAndTheEndIsSentOnce(t *testing.T) {
	r := ntNew(t)
	total := 1000 * ntGiB
	r.disk(total, 90*ntGiB)
	r.start()
	r.expect("low at the start", ntDisk("", total, 90*ntGiB, false))
	for _, free := range []int64{110, 99, 101, 120, 95, 115} {
		r.disk(total, free*ntGiB)
		r.minutes(5)
	}
	r.expect("moving between 9 and 12 percent")

	r.disk(total, 130*ntGiB)
	r.minutes(5)
	r.expect("above 12 percent", ntDisk("", total, 130*ntGiB, true))
	for _, free := range []int64{110, 130, 101} {
		r.disk(total, free*ntGiB)
		r.minutes(5)
	}
	r.expect("after the end")
	r.connect("later")
	r.expect("a device that connects after the end")
}

func TestF29_B_diskUnder2GiBIsLowAndEndsOnlyAboveBothLimits(t *testing.T) {
	r := ntNew(t)
	total := 16 * ntGiB
	low := 19 * ntGiB / 10 // over 11 percent, under 2 GiB
	r.disk(total, low)
	r.start()
	r.expect("under 2 GiB", ntDisk("", total, low, false))
	r.disk(total, 5*ntGiB/2) // over 15 percent, under 3 GiB
	r.minutes(5)
	r.expect("above 12 percent but not 3 GiB")
	r.disk(total, 7*ntGiB/2)
	r.minutes(5)
	r.expect("above both", ntDisk("", total, 7*ntGiB/2, true))
}

func TestF29_B_memoryNeedsFiveMinutesToStartAndToEnd(t *testing.T) {
	r := ntNew(t)
	r.start()
	r.memory(ntGiB / 2)
	r.minutes(5) // five samples, four minutes apart
	r.expect("under 1 GiB for four minutes")
	r.memory(2 * ntGiB)
	r.minutes(1)
	r.memory(ntGiB / 2)
	r.minutes(5)
	r.expect("the count starts again after a good sample")

	r.metrics.MemUsed = nil
	r.minutes(1)
	r.memory(ntGiB / 2)
	r.minutes(5)
	r.expect("the count starts again after a missing value")
	r.minutes(1)
	r.expect("five minutes in a row", ntMemory("", false))
	r.connect("later")
	r.expect("a device that connects while it lasts", ntMemory("later", false))

	r.metrics.MemTotal = nil
	r.minutes(30)
	r.expect("a missing value never ends the notice")

	r.memory(ntGiB) // exactly 1 GiB is not low
	r.minutes(5)
	r.expect("good for four minutes")
	r.memory(ntGiB - 1)
	r.minutes(1)
	r.memory(2 * ntGiB)
	r.minutes(5)
	r.expect("the count to the end starts again")
	r.minutes(1)
	r.expect("good for five minutes", ntMemory("", true))
	r.minutes(30)
	r.connect("after")
	r.expect("after the end")
}

func TestF29_3_missingDiskValuesNeverStartOrEndANotice(t *testing.T) {
	r := ntNew(t)
	total := 100 * ntGiB
	r.metrics = status.Metrics{}
	r.start()
	r.minutes(30)
	r.expect("nothing can be read")

	r.disk(total, ntGiB)
	r.minutes(5)
	r.expect("low", ntDisk("", total, ntGiB, false))
	r.metrics.DiskUsed = nil
	r.minutes(30)
	r.expect("a missing value never ends the notice")
	r.connect("later")
	r.expect("the last known values", ntDisk("later", total, ntGiB, false))
}

func (r *ntRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// devices adds one device per member: an owner, an admin, a member, a viewer, a removed
// admin and an admin whose device is revoked.
func (r *ntRig) devices() {
	r.t.Helper()
	for i, m := range []struct {
		name, role       string
		removed, revoked any
	}{
		{"owner", "owner", nil, nil}, {"admin", "admin", nil, nil}, {"member", "member", nil, nil},
		{"viewer", "viewer", nil, nil}, {"removed", "admin", 1, nil}, {"revoked", "admin", nil, 1},
	} {
		key := make([]byte, 32)
		key[0] = byte(i + 1)
		r.exec(`INSERT INTO members(id, display_name, role, created_at, removed_at) VALUES (?, ?, ?, 1, ?)`,
			m.name, m.name, m.role, m.removed)
		r.exec(`INSERT INTO devices(id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at, revoked_at)
			VALUES (?, ?, 'Phone', 'ios', ?, x'00', x'00', 1, ?)`, "d-"+m.name, m.name, key, m.revoked)
	}
}

func (r *ntRig) expectPushes(what string, n int) {
	r.t.Helper()
	if len(r.pushes) != n {
		r.t.Fatalf("%s: %d pushes, want %d", what, len(r.pushes), n)
	}
}

func TestF29_B_diskPushOncePerDayToOwnerAndAdminsAcrossRestarts(t *testing.T) {
	r := ntNew(t)
	r.devices()
	r.disk(100*ntGiB, ntGiB)
	stop := r.start()
	r.expectPushes("low", 1)
	got := r.pushes[0]
	if want := []string{"d-admin", "d-owner"}; !slices.Equal(got.ids, want) {
		t.Errorf("push devices %v, want %v", got.ids, want)
	}
	want := push.Content{Title: "Low disk space", Body: "The server is low on disk space.", Collapse: "disk_low", TTL: 24 * time.Hour}
	if got.category != "failed" || !reflect.DeepEqual(got.content, want) {
		t.Errorf("push %q %+v, want failed %+v", got.category, got.content, want)
	}

	r.minutes(60)
	r.disk(100*ntGiB, 50*ntGiB)
	r.minutes(5)
	r.disk(100*ntGiB, ntGiB)
	r.minutes(5)
	r.expectPushes("after a short recovery", 1)
	stop()
	r.start()
	r.expectPushes("after a restart", 1)
	r.minutes(24*60 - 75) // 70 minutes have passed: now 5 short of a day
	r.expectPushes("within 24 hours", 1)
	r.minutes(5)
	r.expectPushes("after 24 hours", 2)
}

func TestF29_B_failedPushIsNotStoredAndIsTriedAgain(t *testing.T) {
	r := ntNew(t)
	r.devices()
	r.disk(100*ntGiB, ntGiB)
	r.pushErr = errors.New("refused")
	r.start()
	r.expectPushes("refused", 0)
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM meta WHERE key = 'disk_low_pushed_at'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stored push times = %d (%v), want none", n, err)
	}
	r.pushErr = nil
	r.minutes(5)
	r.expectPushes("the next disk check", 1)
}

func TestF29_B_noPushForMemoryOrForTheEnd(t *testing.T) {
	r := ntNew(t)
	r.devices()
	r.memory(0)
	r.start()
	r.minutes(5)
	r.expect("memory low", ntMemory("", false))
	r.expectPushes("memory", 0)

	r.disk(100*ntGiB, ntGiB)
	r.minutes(5)
	r.expectPushes("disk low", 1)
	r.minutes(25 * 60)
	r.expectPushes("a day later", 2)
	r.disk(100*ntGiB, 50*ntGiB)
	r.minutes(25 * 60)
	r.expectPushes("after the end", 2)
}

func TestF29_B_withoutTheTeamsSwitchNothingRuns(t *testing.T) {
	for name, set := range map[string]func(*status.NoticeConfig){
		"no switches":  func(c *status.NoticeConfig) { c.Features = feature.New(nil, nil) },
		"audit only":   func(c *status.NoticeConfig) { c.Features = feature.New([]string{"audit"}, nil) },
		"nil features": func(c *status.NoticeConfig) { c.Features = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := ntNew(t)
			r.devices()
			r.disk(100*ntGiB, ntGiB)
			r.memory(0)
			cfg := r.config()
			set(&cfg)
			ctx, cancel := context.WithCancel(context.Background())
			wait := status.StartNotices(ctx, cfg)
			r.minutes(30)
			cancel()
			wait()
			if r.reads != 0 || len(r.hooks) != 0 || r.clk.Pending() != 0 {
				t.Errorf("reads %d, connect functions %d, timers %d; want none", r.reads, len(r.hooks), r.clk.Pending())
			}
			r.expect("off")
			r.expectPushes("off", 0)
		})
	}
}

func TestF29_B_cancelStopsTheWatch(t *testing.T) {
	r := ntNew(t)
	r.disk(100*ntGiB, ntGiB)
	stop := r.start()
	r.sent = nil
	stop()
	reads := r.reads
	r.minutes(30)
	r.connect("late")
	if r.reads != reads || r.clk.Pending() != 0 {
		t.Errorf("after stop: %d more reads, %d timers; want none", r.reads-reads, r.clk.Pending())
	}
	r.expect("after stop")
}
