package status

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
)

// PushSender queues one notification for devices; *push.Notifier is one.
type PushSender interface {
	Notify(ctx context.Context, deviceIDs []string, category string, c push.Content) error
}

// ConnectNotifier tells when a paired device connects and sends an event to that one
// device; *conn.Registry is one.
type ConnectNotifier interface {
	OnConnect(fn func(deviceID string))
	NotifyDevice(ctx context.Context, deviceID, event string, params any, to rpc.Audience)
}

// NoticeConfig is what StartNotices needs. A nil Push sends no notification, a nil
// Connections tells a device that connects nothing, and nil Features watches nothing.
type NoticeConfig struct {
	DB          *sql.DB
	Notifier    rpc.Notifier
	Push        PushSender
	Clock       clock.Clock
	Logger      *slog.Logger
	Read        func(context.Context) Metrics
	Features    *feature.Set
	Connections ConnectNotifier
}

const (
	memoryEvery = time.Minute     // how often the server is looked at
	diskEvery   = 5 * time.Minute // how often the disk is judged
	memoryFor   = 5 * time.Minute // how long memory must stay on the other side of the limit

	gib       = int64(1) << 30
	diskStart = 2 * gib // and under 10 percent
	diskEnd   = 3 * gib // and over 12 percent
	memoryLow = 1 * gib

	pushEvery = 24 * time.Hour
	pushedKey = "disk_low_pushed_at" // meta: Unix milliseconds of the last disk_low push

	noticeEvent  = "server.notice"
	noticeDisk   = "disk_low"
	noticeMemory = "memory_low"
)

var admins = rpc.Audience{Kind: rpc.AudienceAdmins}

// watcher holds the state of the notices. Only one look runs at a time, because the next
// one is armed when the last has ended.
type watcher struct {
	ctx     context.Context
	cfg     NoticeConfig
	running sync.WaitGroup

	// Used by look alone.
	diskAt      time.Time // last time the disk was judged
	memorySince time.Time // since when memory asks for a change of state, zero when it does not
	pushedAt    time.Time // last push of this process, in case it could not be stored

	// mu is held while a state changes and is sent, and while a connecting device is
	// answered, so that no device gets a notice after its end.
	mu        sync.Mutex
	timer     clock.Timer
	stopped   bool
	diskLow   bool
	memoryLow bool
	diskUsed  int64
	diskTotal int64
}

// StartNotices watches the server and sends notices until ctx is cancelled. The returned
// function waits until that work has stopped. With the teams switch off nothing is watched.
func StartNotices(ctx context.Context, cfg NoticeConfig) (wait func()) {
	if cfg.Features == nil || !cfg.Features.On(feature.Teams) || cfg.Read == nil || cfg.Notifier == nil {
		return func() {}
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	w := &watcher{ctx: ctx, cfg: cfg}
	if cfg.Connections != nil {
		cfg.Connections.OnConnect(w.connected)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = cfg.Clock.AfterFunc(0, w.tick)
	return w.wait
}

func (w *watcher) wait() {
	<-w.ctx.Done()
	w.mu.Lock()
	w.stopped = true
	w.timer.Stop()
	w.mu.Unlock()
	w.running.Wait()
}

// done reports whether the work is over. The caller holds mu.
func (w *watcher) done() bool { return w.stopped || w.ctx.Err() != nil }

func (w *watcher) tick() {
	w.mu.Lock()
	if w.done() {
		w.mu.Unlock()
		return
	}
	w.running.Add(1)
	w.mu.Unlock()
	defer w.running.Done()

	w.look()

	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done() {
		w.timer = w.cfg.Clock.AfterFunc(memoryEvery, w.tick)
	}
}

func (w *watcher) look() {
	m := w.cfg.Read(w.ctx)
	now := w.cfg.Clock.Now()
	w.memory(m, now)
	if w.diskAt.IsZero() || now.Sub(w.diskAt) >= diskEvery {
		w.diskAt = now
		w.disk(m, now)
	}
}

// disk starts and ends disk_low and pushes it while it lasts. A value that could not be
// read changes nothing.
func (w *watcher) disk(m Metrics, now time.Time) {
	if m.DiskUsed == nil || m.DiskTotal == nil || *m.DiskTotal <= 0 {
		return
	}
	used, total := *m.DiskUsed, *m.DiskTotal
	free := total - used

	w.mu.Lock()
	w.diskUsed, w.diskTotal = used, total
	switch {
	case !w.diskLow && (free*10 < total || free < diskStart):
		w.diskLow = true
		w.cfg.Notifier.Notify(w.ctx, noticeEvent, w.diskParams(), admins)
	case w.diskLow && free*100 > total*12 && free > diskEnd:
		w.diskLow = false
		params := w.diskParams()
		params["ended"] = true
		w.cfg.Notifier.Notify(w.ctx, noticeEvent, params, admins)
	}
	low := w.diskLow
	w.mu.Unlock()

	if low {
		w.push(now)
	}
}

// diskParams are the params of a lasting disk_low. The caller holds mu.
func (w *watcher) diskParams() map[string]any {
	return map[string]any{"notice": noticeDisk, "disk_used": w.diskUsed, "disk_total": w.diskTotal}
}

// memory starts and ends memory_low once the other side of the limit has held for
// memoryFor. A value that could not be read restarts that count.
func (w *watcher) memory(m Metrics, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if m.MemUsed == nil || m.MemTotal == nil || (*m.MemTotal-*m.MemUsed < memoryLow) == w.memoryLow {
		w.memorySince = time.Time{}
		return
	}
	if w.memorySince.IsZero() {
		w.memorySince = now
	}
	if now.Sub(w.memorySince) < memoryFor {
		return
	}
	w.memorySince = time.Time{}
	w.memoryLow = !w.memoryLow
	params := map[string]any{"notice": noticeMemory}
	if !w.memoryLow {
		params["ended"] = true
	}
	w.cfg.Notifier.Notify(w.ctx, noticeEvent, params, admins)
}

// connected tells a device that has just connected what still lasts. The audience keeps
// it from a device of a member below admin.
func (w *watcher) connected(deviceID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done() {
		return
	}
	if w.diskLow {
		w.cfg.Connections.NotifyDevice(w.ctx, deviceID, noticeEvent, w.diskParams(), admins)
	}
	if w.memoryLow {
		w.cfg.Connections.NotifyDevice(w.ctx, deviceID, noticeEvent, map[string]any{"notice": noticeMemory}, admins)
	}
}

// push sends the disk_low notification to the owner and admins, at most once per
// pushEvery, across restarts too.
func (w *watcher) push(now time.Time) {
	if w.cfg.Push == nil || w.cfg.DB == nil || recent(w.pushedAt, now) {
		return
	}
	last, err := w.lastPush()
	if err != nil {
		w.warn("disk notification: last one not read", err)
		return
	}
	if recent(last, now) {
		return
	}
	ids, err := w.adminDevices()
	if err != nil {
		w.warn("disk notification: devices not read", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	err = w.cfg.Push.Notify(w.ctx, ids, "failed", push.Content{
		Title:    "Low disk space",
		Body:     "The server is low on disk space.",
		Collapse: noticeDisk,
		TTL:      pushEvery,
	})
	if err != nil {
		w.warn("disk notification not sent", err)
		return
	}
	w.pushedAt = now
	_, err = w.cfg.DB.ExecContext(w.ctx, `INSERT INTO meta(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, pushedKey, strconv.FormatInt(now.UnixMilli(), 10))
	if err != nil {
		w.warn("disk notification: time not stored", err)
	}
}

// recent reports whether a push at last still blocks one at now. A time in the future (the
// clock moved back) does not.
func recent(last, now time.Time) bool {
	return !last.IsZero() && !last.After(now) && now.Sub(last) < pushEvery
}

// lastPush is the stored time of the last push, zero when there is none or it is unreadable.
func (w *watcher) lastPush() (time.Time, error) {
	var v string
	err := w.cfg.DB.QueryRowContext(w.ctx, `SELECT value FROM meta WHERE key = ?`, pushedKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, nil // written over by the next push
	}
	return time.UnixMilli(ms), nil
}

func (w *watcher) adminDevices() ([]string, error) {
	rows, err := w.cfg.DB.QueryContext(w.ctx, `SELECT d.id FROM devices d JOIN members m ON m.id = d.member_id
		WHERE d.revoked_at IS NULL AND m.removed_at IS NULL AND m.role IN ('owner', 'admin')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (w *watcher) warn(msg string, err error) {
	w.cfg.Logger.Warn(msg, "error_type", fmt.Sprintf("%T", err))
}
