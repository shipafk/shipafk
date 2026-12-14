package pace

import "sync"

// Disable turns pacing off until restore is called: the baseline of the fast-link guard.
func Disable() (restore func()) {
	off.Store(true)
	return func() { off.Store(false) }
}

// ResetLogOnce lets a test watch the first-failure log again.
func ResetLogOnce() { logged = sync.Once{} }
