package clock

import (
	"sync"
	"testing"
	"time"
)

// wait bounds every blocking receive so a broken clock fails the test instead of hanging it.
const wait = 5 * time.Second

func recv(t *testing.T, c <-chan time.Time) time.Time {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(wait):
		t.Fatal("timed out waiting for a tick")
		return time.Time{}
	}
}

func idle(t *testing.T, c <-chan time.Time) {
	t.Helper()
	select {
	case v := <-c:
		t.Fatalf("unexpected tick at %v", v)
	default:
	}
}

func TestClock_RealNowIsWallClock(t *testing.T) {
	before := time.Now()
	got := Real{}.Now()
	if got.Before(before) || got.After(time.Now()) {
		t.Fatalf("Real.Now %v outside [%v, now]", got, before)
	}
}

func TestClock_RealTimersAndTicker(t *testing.T) {
	var c Clock = Real{}

	recv(t, c.After(time.Millisecond))
	recv(t, c.NewTimer(time.Millisecond).C())

	done := make(chan struct{})
	c.AfterFunc(time.Millisecond, func() { close(done) })
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("AfterFunc did not run")
	}

	tm := c.NewTimer(time.Hour)
	if !tm.Stop() {
		t.Fatal("Stop on a pending timer reported false")
	}
	if tm.Reset(time.Millisecond) {
		t.Fatal("Reset on a stopped timer reported true")
	}
	recv(t, tm.C())

	tk := c.NewTicker(time.Millisecond)
	recv(t, tk.C())
	recv(t, tk.C())
	tk.Stop()
}

var epoch = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func TestClock_FakeNowMovesOnlyOnAdvance(t *testing.T) {
	f := NewFake(epoch)
	if !f.Now().Equal(epoch) {
		t.Fatalf("Now = %v, want %v", f.Now(), epoch)
	}
	f.Advance(90 * time.Second)
	if want := epoch.Add(90 * time.Second); !f.Now().Equal(want) {
		t.Fatalf("Now = %v, want %v", f.Now(), want)
	}
}

func TestClock_FakeNegativeAdvancePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("negative Advance did not panic")
		}
	}()
	NewFake(epoch).Advance(-time.Second)
}

func TestClock_FakeTimerFiresAtDeadlineNotBefore(t *testing.T) {
	f := NewFake(epoch)
	tm := f.NewTimer(10 * time.Second)
	f.Advance(9*time.Second + 999*time.Millisecond)
	idle(t, tm.C())
	f.Advance(time.Millisecond)
	if got, want := recv(t, tm.C()), epoch.Add(10*time.Second); !got.Equal(want) {
		t.Fatalf("fired at %v, want %v", got, want)
	}
	if f.Pending() != 0 {
		t.Fatalf("Pending = %d after the timer fired", f.Pending())
	}
	f.Advance(time.Hour)
	idle(t, tm.C())
}

func TestClock_FakeDueTimerFiresOnAdvanceZero(t *testing.T) {
	f := NewFake(epoch)
	tm := f.NewTimer(0)
	idle(t, tm.C())
	f.Advance(0)
	recv(t, tm.C())
}

func TestClock_FakeNegativeDurationIsDueNowAndTimeNeverGoesBack(t *testing.T) {
	f := NewFake(epoch)
	f.Advance(time.Minute)
	var seen time.Time
	f.AfterFunc(-time.Hour, func() { seen = f.Now() })
	f.Advance(0)
	if !seen.Equal(epoch.Add(time.Minute)) {
		t.Fatalf("callback saw %v, want the current time %v", seen, epoch.Add(time.Minute))
	}
}

func TestClock_FakeFiresInDeadlineThenArmingOrder(t *testing.T) {
	f := NewFake(epoch)
	var order []string
	add := func(name string) func() { return func() { order = append(order, name) } }
	f.AfterFunc(2*time.Second, add("c"))
	f.AfterFunc(time.Second, add("a"))
	f.AfterFunc(time.Second, add("b"))
	f.Advance(5 * time.Second)
	if got := order[0] + order[1] + order[2]; got != "abc" {
		t.Fatalf("order = %q, want abc", got)
	}
}

func TestClock_FakeCallbackSeesDeadlineAndMayRearmWithinAdvance(t *testing.T) {
	f := NewFake(epoch)
	var seen []time.Duration
	f.AfterFunc(time.Second, func() {
		seen = append(seen, f.Now().Sub(epoch))
		f.AfterFunc(time.Second, func() { seen = append(seen, f.Now().Sub(epoch)) })
	})
	f.Advance(10 * time.Second)
	if len(seen) != 2 || seen[0] != time.Second || seen[1] != 2*time.Second {
		t.Fatalf("callback times = %v, want [1s 2s]", seen)
	}
	if want := epoch.Add(10 * time.Second); !f.Now().Equal(want) {
		t.Fatalf("Now = %v after Advance, want %v", f.Now(), want)
	}
}

func TestClock_FakeStopAndReset(t *testing.T) {
	f := NewFake(epoch)
	tm := f.NewTimer(time.Second)
	if !tm.Stop() {
		t.Fatal("Stop on a pending timer reported false")
	}
	if tm.Stop() {
		t.Fatal("second Stop reported true")
	}
	f.Advance(time.Hour)
	idle(t, tm.C())

	if tm.Reset(time.Second) {
		t.Fatal("Reset on a stopped timer reported true")
	}
	if !tm.Reset(2 * time.Second) {
		t.Fatal("Reset on a pending timer reported false")
	}
	f.Advance(time.Second)
	idle(t, tm.C())
	f.Advance(time.Second)
	recv(t, tm.C())
}

func TestClock_FakeStopDiscardsUndeliveredTick(t *testing.T) {
	f := NewFake(epoch)
	tm := f.NewTimer(time.Second)
	f.Advance(time.Second)
	tm.Stop()
	idle(t, tm.C())

	tm.Reset(time.Second)
	f.Advance(time.Second)
	tm.Reset(time.Second)
	idle(t, tm.C())
}

func TestClock_FakeAfterFuncHasNoChannel(t *testing.T) {
	f := NewFake(epoch)
	if f.AfterFunc(time.Second, func() {}).C() != nil {
		t.Fatal("AfterFunc timer has a channel")
	}
}

func TestClock_FakeTickerTicksEveryPeriodAndDropsMissed(t *testing.T) {
	f := NewFake(epoch)
	tk := f.NewTicker(time.Second)
	for i := 1; i <= 3; i++ {
		f.Advance(time.Second)
		if got, want := recv(t, tk.C()), epoch.Add(time.Duration(i)*time.Second); !got.Equal(want) {
			t.Fatalf("tick %d at %v, want %v", i, got, want)
		}
	}
	f.Advance(10 * time.Second) // ten periods, no receiver: one tick is held, the rest dropped
	recv(t, tk.C())
	idle(t, tk.C())
	tk.Stop()
	if f.Pending() != 0 {
		t.Fatalf("Pending = %d after Stop", f.Pending())
	}
	f.Advance(time.Hour)
	idle(t, tk.C())
}

func TestClock_FakeNonPositiveTickerPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewTicker(0) did not panic")
		}
	}()
	NewFake(epoch).NewTicker(0)
}

func TestClock_FakeAfterAndPending(t *testing.T) {
	f := NewFake(epoch)
	c := f.After(time.Second)
	f.NewTicker(time.Minute)
	if f.Pending() != 2 {
		t.Fatalf("Pending = %d, want 2", f.Pending())
	}
	f.Advance(time.Second)
	recv(t, c)
}

// Run under -race: timers armed from other goroutines while the clock advances.
func TestClock_FakeConcurrentUse(t *testing.T) {
	f := NewFake(epoch)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				tm := f.NewTimer(time.Duration(j) * time.Millisecond)
				f.Now()
				f.Pending()
				tm.Stop()
			}
		}()
	}
	for i := 0; i < 50; i++ {
		f.Advance(time.Millisecond)
	}
	wg.Wait()
}
