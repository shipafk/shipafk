package harness

import (
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

// Baseline is the goroutine count at one moment. Take it after one warm-up run of what
// the test starts, because the runtime and some packages start a goroutine on first use
// and keep it.
type Baseline struct {
	n int
	// Wait is how long Check waits for goroutines that are still ending; NewBaseline sets 5 s.
	Wait time.Duration
}

// NewBaseline records the current goroutine count.
func NewBaseline() *Baseline { return &Baseline{n: runtime.NumGoroutine(), Wait: 5 * time.Second} }

// Check fails t if more goroutines run than at the baseline once Wait has passed, and
// reports the stacks of all goroutines (call arguments only, no memory contents).
func (b *Baseline) Check(t testkit.Reporter) {
	t.Helper()
	deadline := time.Now().Add(b.Wait)
	for {
		n := runtime.NumGoroutine()
		if n <= b.n {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Errorf("harness: %d goroutines running, %d at the baseline; stacks:\n%s", n, b.n, buf)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
