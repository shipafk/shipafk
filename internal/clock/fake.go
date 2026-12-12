package clock

import (
	"sync"
	"time"
)

// Fake is a Clock whose time moves only when Advance is called.
//
// A timer whose deadline is already due (d <= 0) fires on the next Advance, even
// Advance(0). Timers fire in deadline order, equal deadlines in arming order. While a
// timer fires, Now reports that timer's deadline, so a callback may arm another timer
// that fires within the same Advance. AfterFunc callbacks run inside Advance on the
// caller's goroutine with no lock held. Do not call Advance from two goroutines at once.
type Fake struct {
	mu     sync.Mutex
	now    time.Time
	seq    uint64
	timers []*fakeTimer // armed timers and tickers
}

var _ Clock = (*Fake)(nil)

// NewFake returns a Fake whose clock starts at start.
func NewFake(start time.Time) *Fake { return &Fake{now: start} }

func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Pending reports how many timers and tickers are armed. Tests use it to wait until
// the code under test has registered its timer before calling Advance.
func (f *Fake) Pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.timers)
}

// Advance moves the clock forward by d and fires every timer that comes due.
// It panics if d is negative.
func (f *Fake) Advance(d time.Duration) {
	if d < 0 {
		panic("clock: Fake.Advance with a negative duration")
	}
	f.mu.Lock() // no defer: the lock is released around callbacks, and a panicking callback must not unlock twice
	target := f.now.Add(d)
	for {
		t := f.earliest(target)
		if t == nil {
			break
		}
		f.now = t.when
		if t.period > 0 {
			t.when = t.when.Add(t.period)
			t.seq = f.nextSeq()
		} else {
			f.remove(t)
		}
		if t.fn != nil {
			f.mu.Unlock()
			t.fn()
			f.mu.Lock()
			continue
		}
		select {
		case t.c <- f.now:
		default: // a slow receiver misses the tick, as with a real ticker
		}
	}
	f.now = target
	f.mu.Unlock()
}

func (f *Fake) After(d time.Duration) <-chan time.Time { return f.NewTimer(d).C() }

func (f *Fake) NewTimer(d time.Duration) Timer {
	t := &fakeTimer{f: f, c: make(chan time.Time, 1)}
	t.arm(d)
	return t
}

func (f *Fake) AfterFunc(d time.Duration, fn func()) Timer {
	t := &fakeTimer{f: f, fn: fn}
	t.arm(d)
	return t
}

func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	t := &fakeTimer{f: f, c: make(chan time.Time, 1), period: d}
	t.arm(d)
	return fakeTicker{t}
}

func (f *Fake) nextSeq() uint64 {
	f.seq++
	return f.seq
}

// earliest returns the armed timer due first at or before target, or nil.
// ponytail: linear scan, fine for the handful of timers a test arms; use a heap if that changes.
func (f *Fake) earliest(target time.Time) *fakeTimer {
	var best *fakeTimer
	for _, t := range f.timers {
		if t.when.After(target) {
			continue
		}
		if best == nil || t.when.Before(best.when) || (t.when.Equal(best.when) && t.seq < best.seq) {
			best = t
		}
	}
	return best
}

func (f *Fake) remove(t *fakeTimer) bool {
	for i, x := range f.timers {
		if x == t {
			f.timers = append(f.timers[:i], f.timers[i+1:]...)
			return true
		}
	}
	return false
}

// fakeTicker adapts fakeTimer to Ticker, whose Stop has no result.
type fakeTicker struct{ *fakeTimer }

func (t fakeTicker) Stop() { t.fakeTimer.Stop() }

// fakeTimer is the Timer; a ticker is a fakeTimer with a period.
type fakeTimer struct {
	f      *Fake
	c      chan time.Time // nil for AfterFunc
	fn     func()
	period time.Duration // positive for a ticker
	when   time.Time
	seq    uint64
}

func (t *fakeTimer) C() <-chan time.Time {
	if t.c == nil {
		return nil
	}
	return t.c
}

// arm schedules t to fire after d. The caller must not hold f.mu.
func (t *fakeTimer) arm(d time.Duration) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.armLocked(d)
}

func (t *fakeTimer) armLocked(d time.Duration) {
	d = max(d, 0) // a deadline in the past is due now; Now never moves backwards
	t.when = t.f.now.Add(d)
	t.seq = t.f.nextSeq()
	t.f.timers = append(t.f.timers, t)
}

// drain discards a stale tick, so after Stop or Reset a receive blocks until the next
// fire (the Go 1.23 timer semantics).
func (t *fakeTimer) drain() {
	if t.c == nil {
		return
	}
	select {
	case <-t.c:
	default:
	}
}

func (t *fakeTimer) Stop() bool {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.drain()
	return t.f.remove(t)
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.drain()
	was := t.f.remove(t)
	t.armLocked(d)
	return was
}
