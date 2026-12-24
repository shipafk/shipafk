// The write unlock: a short time in which one member may write over one connection.
//
// An unlock is kept in memory only, so a restart of the daemon ends it. No transaction that
// may write stays open past its end: writes are cancelled writeLead before it, which is the
// longest a commit that was already sent, or the cancel of a running statement, may take.

package db

import (
	"context"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxUnlockMinutes = 15
	// writeLead is how long before the end of an unlock its writes stop. A COMMIT takes at
	// most controlTimeout and a cancelled statement's connection is cut after cancelGrace.
	writeLead = controlTimeout + cancelGrace
	// revokeEvery is how often it is looked whether the device that unlocked was revoked.
	revokeEvery = time.Second
)

var errUnlockEnded = &rpc.Error{Code: -32000, DataCode: "failed_precondition",
	Message: "The write unlock of this connection has ended, so the statement was cancelled."}

// unlockKey is what an unlock is for. target is where the connection led when it was
// unlocked, so that an unlock never follows a connection to another server or account.
type unlockKey struct{ connectionID, memberID, target string }

// unlock is one running unlock. unlockTable.mu guards deviceID, until and the timers.
type unlock struct {
	deviceID string
	until    time.Time
	cut      clock.Timer // ends the writes
	poll     clock.Timer // looks for a revoked device and for the end

	ctx context.Context // ends when no more may be written
	end context.CancelCauseFunc
}

// writable says whether a write may start at now.
func (u *unlock) writable(now time.Time) bool {
	return u.ctx.Err() == nil && now.Before(u.until.Add(-writeLead))
}

// unlockTable holds the unlocks that are running, in memory only.
type unlockTable struct {
	mu     sync.Mutex
	m      map[unlockKey]*unlock
	closed bool

	// Set by the first grant.
	clk     clock.Clock
	revoked func(deviceID string) bool
}

// grant unlocks key for d, for the device that asked, and returns when it ends. A grant for
// a key that is unlocked moves its end, and leaves the writes that run alone. It is false
// once the table is closed.
func (t *unlockTable) grant(clk clock.Clock, revoked func(string) bool, key unlockKey, deviceID string, d time.Duration) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return time.Time{}, false
	}
	if t.m == nil {
		// Set once: current reads revoked without the lock.
		t.clk, t.revoked, t.m = clk, revoked, map[unlockKey]*unlock{}
	}
	now := clk.Now()
	until := now.Add(d)
	if u := t.m[key]; u != nil {
		if u.writable(now) {
			u.deviceID, u.until = deviceID, until
			u.cut.Reset(d - writeLead)
			return until, true
		}
		t.removeLocked(key, u)
	}
	u := &unlock{deviceID: deviceID, until: until}
	u.ctx, u.end = context.WithCancelCause(context.Background())
	t.m[key] = u
	u.cut = clk.AfterFunc(d-writeLead, func() { u.end(errUnlockEnded) })
	u.poll = clk.AfterFunc(revokeEvery, func() { t.tick(key, u) })
	return until, true
}

// tick drops an unlock at its end or when its device was revoked.
func (t *unlockTable) tick(key unlockKey, u *unlock) {
	if t.current(key) != u {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.m[key] != u {
		return
	}
	u.poll = t.clk.AfterFunc(min(revokeEvery, u.until.Sub(t.clk.Now())), func() { t.tick(key, u) })
}

func (t *unlockTable) removeLocked(key unlockKey, u *unlock) {
	u.cut.Stop()
	u.poll.Stop()
	u.end(errUnlockEnded)
	delete(t.m, key)
}

// current is the unlock of key, or nil. One that reached its end, or whose device was
// revoked, is removed here.
func (t *unlockTable) current(key unlockKey) *unlock {
	t.mu.Lock()
	u := t.m[key]
	if u == nil || t.closed {
		t.mu.Unlock()
		return nil
	}
	if !t.clk.Now().Before(u.until) {
		t.removeLocked(key, u)
		t.mu.Unlock()
		return nil
	}
	deviceID := u.deviceID
	t.mu.Unlock()

	if !t.revoked(deviceID) { // reads the database, so without the lock
		return u
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m[key] == u {
		t.removeLocked(key, u)
	}
	return nil
}

// use returns a context for one write under the unlock of key, which ends when the unlock no
// longer allows writes. It is false when there is none. The caller calls done.
func (t *unlockTable) use(ctx context.Context, key unlockKey) (context.Context, func(), bool) {
	u := t.current(key)
	if u == nil {
		return ctx, nil, false
	}
	t.mu.Lock()
	ok := u.writable(t.clk.Now())
	t.mu.Unlock()
	if !ok {
		return ctx, nil, false
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(u.ctx, func() { cancel(context.Cause(u.ctx)) })
	return ctx, func() {
		stop()
		cancel(nil)
	}, true
}

// until is when the unlock of key ends, in Unix milliseconds, or nil.
func (t *unlockTable) until(key unlockKey) *int64 {
	u := t.current(key)
	if u == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ms := u.until.UnixMilli()
	return &ms
}

// close ends every unlock and refuses new ones.
func (t *unlockTable) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, u := range t.m {
		t.removeLocked(key, u)
	}
	t.closed = true
}
