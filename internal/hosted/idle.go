package hosted

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
)

// IdleLook is how often the idle stop looks.
const IdleLook = 30 * time.Second

// Check says whether something needs the server, and what. The reason is a fixed text: it is
// logged. A check that cannot find out answers busy.
type Check func() (reason string, busy bool)

const (
	reasonCannotAsk = "an idle check cannot ask"
	reasonRefused   = "a device tried to connect"
)

// Idle stops a server that nothing has needed for After: it blocks new connections, looks
// once more, parks the sessions and asks for the exit with ExitIdle. With Awake it stops
// nothing: the machine freezes the server, with everything that runs, once Awake is silent.
type Idle struct {
	Clock clock.Clock   // nil: the real clock
	After time.Duration // 0: never
	Log   *slog.Logger  // nil: logs nowhere

	// Checks returns what is asked, anew at each look. Without it the server counts as busy.
	Checks func() []Check

	Block, Unblock func()     // of new connections
	Refused        func() int // connections turned away since Block

	Park   func(context.Context) error // parks the sessions; after an error they run again
	Resume func()                      // resumes what Park parked
	Exit   func(code int)

	// Awake tells a machine that freezes an idle server that this one is needed. It is called
	// at every look until nothing has needed the server for After. nil: the server stops.
	Awake func() error
}

// Start looks every IdleLook until stop is called or the exit was asked for. stop waits for
// the look that is under way.
func (i Idle) Start() (stop func()) {
	if i.After <= 0 {
		return func() {}
	}
	if i.Clock == nil {
		i.Clock = clock.Real{}
	}
	if i.Log == nil {
		i.Log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	// Armed here, so that the time counts from the call.
	timer := i.Clock.NewTimer(IdleLook)
	go func() {
		defer close(done)
		defer timer.Stop()
		i.run(ctx, timer)
	}()
	return func() {
		cancel()
		<-done
	}
}

// run measures with the difference of two readings of the clock, which for the real clock
// is its monotonic one: a change of the wall clock does not move it.
func (i Idle) run(ctx context.Context, timer clock.Timer) {
	var since time.Time // of the first look of the idle time under way; zero: none
	last := "-"         // the reason logged last
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C():
		}
		reason, busy := i.look()
		if reason != last {
			last = reason
			if busy {
				i.Log.Info("idle stop: the server is needed", "reason", reason)
			} else {
				i.Log.Info("idle stop: nothing needs the server")
			}
		}
		now := i.Clock.Now()
		switch {
		case busy:
			since = time.Time{}
		case since.IsZero():
			since = now
		case i.Awake != nil:
		case now.Sub(since) >= i.After:
			// A stop from outside does not cut the parking short.
			if i.stop(context.WithoutCancel(ctx)) {
				return
			}
			since, last = time.Time{}, "-"
		}
		if i.Awake != nil && (busy || now.Sub(since) < i.After) {
			if err := i.Awake(); err != nil {
				i.Log.Warn("idle stop: the machine was not told that the server is needed", "error_type", fmt.Sprintf("%T", err))
			}
		}
		timer.Reset(IdleLook)
	}
}

func (i Idle) look() (reason string, busy bool) {
	if i.Checks == nil {
		return reasonCannotAsk, true
	}
	for _, check := range i.Checks() {
		if check == nil {
			return reasonCannotAsk, true
		}
		if reason, busy := check(); busy {
			return reason, true
		}
	}
	return "", false
}

// stop reports whether the exit was asked for. Otherwise connections are accepted again.
func (i Idle) stop(ctx context.Context) bool {
	i.Block()
	reason, busy := i.look()
	if !busy && i.Refused() > 0 {
		reason, busy = reasonRefused, true
	}
	if busy {
		i.Unblock()
		i.Log.Info("idle stop: not stopping", "reason", reason)
		return false
	}
	if err := i.Park(ctx); err != nil {
		i.Unblock()
		i.Log.Warn("idle stop: the sessions were not parked", "error_type", fmt.Sprintf("%T", err))
		return false
	}
	if i.Refused() > 0 {
		i.Unblock()
		i.Resume()
		i.Log.Info("idle stop: not stopping", "reason", reasonRefused)
		return false
	}
	i.Log.Info("idle stop: stopping")
	i.Exit(ExitIdle)
	return true
}
