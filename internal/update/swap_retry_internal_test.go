package update

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestF05_C_renameRetryHelper(t *testing.T) {
	sharing := errors.New("the process cannot access the file because it is being used by another process")
	t.Run("succeeds after two sharing errors", func(t *testing.T) {
		var sleeps []time.Duration
		calls := 0
		err := retry(5, 200*time.Millisecond, func(d time.Duration) { sleeps = append(sleeps, d) }, func() error {
			calls++
			if calls <= 2 {
				return sharing
			}
			return nil
		})
		if err != nil || calls != 3 {
			t.Errorf("retry = %v after %d calls, want nil after 3", err, calls)
		}
		if want := []time.Duration{200 * time.Millisecond, 200 * time.Millisecond}; !reflect.DeepEqual(sleeps, want) {
			t.Errorf("sleeps = %v, want %v", sleeps, want)
		}
	})
	t.Run("gives up after the attempt bound", func(t *testing.T) {
		calls, sleeps := 0, 0
		err := retry(3, time.Millisecond, func(time.Duration) { sleeps++ }, func() error { calls++; return sharing })
		if !errors.Is(err, sharing) || calls != 3 || sleeps != 2 {
			t.Errorf("retry = %v, calls %d, sleeps %d; want the error after 3 calls and 2 sleeps", err, calls, sleeps)
		}
	})
	t.Run("one attempt", func(t *testing.T) {
		calls, sleeps := 0, 0
		err := retry(1, time.Second, func(time.Duration) { sleeps++ }, func() error { calls++; return sharing })
		if !errors.Is(err, sharing) || calls != 1 || sleeps != 0 {
			t.Errorf("retry = %v, calls %d, sleeps %d; want one call and no sleep", err, calls, sleeps)
		}
	})
}
