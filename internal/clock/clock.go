// Package clock is the one source of time for the daemon, relay and CLI.
//
// Production code takes a Clock and never calls time.Now, time.After or
// time.NewTimer directly, so tests can replace Real with a Fake and move time by
// hand. Fake is a test double that lives here because other packages' tests
// import it; no production code imports it.
package clock

import "time"

// Clock is the time source. Its methods mirror the standard library.
type Clock interface {
	Now() time.Time
	// After waits for d to elapse and then sends the time on the returned channel.
	After(d time.Duration) <-chan time.Time
	NewTimer(d time.Duration) Timer
	// AfterFunc runs f in its own goroutine (Real) or inside Advance (Fake) once d elapses.
	AfterFunc(d time.Duration, f func()) Timer
	// NewTicker panics if d is not positive, like time.NewTicker.
	NewTicker(d time.Duration) Ticker
}

// Timer is a single event. C is nil for a timer made by AfterFunc.
type Timer interface {
	C() <-chan time.Time
	// Stop prevents the timer from firing and reports whether it was still pending.
	Stop() bool
	// Reset re-arms the timer to fire after d and reports whether it was still pending.
	Reset(d time.Duration) bool
}

// Ticker delivers ticks at an interval. Slow receivers miss ticks instead of queueing them.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// Real is the Clock backed by the standard library.
type Real struct{}

var _ Clock = Real{}

func (Real) Now() time.Time                         { return time.Now() }
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }

func (Real) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }

func (Real) AfterFunc(d time.Duration, f func()) Timer { return realTimer{time.AfterFunc(d, f)} }

func (Real) NewTicker(d time.Duration) Ticker { return realTicker{time.NewTicker(d)} }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time        { return r.t.C }
func (r realTimer) Stop() bool                 { return r.t.Stop() }
func (r realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }
