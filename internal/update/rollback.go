package update

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shipafk/shipafk/internal/release"
)

// healthWindow is how long the restarted daemon has to answer with the new version;
// healthPoll is the pause between probes.
const (
	healthWindow = 30 * time.Second
	healthPoll   = 500 * time.Millisecond
)

// ErrRolledBack reports that the new daemon was not healthy within 30 s and the previous
// binaries were restored and restarted.
var ErrRolledBack = errors.New("update: new daemon not healthy within 30 s, previous version restored")

// errNotHealthy is the same failure when restoring the previous version failed too.
var errNotHealthy = errors.New("update: new daemon not healthy within 30 s")

// awaitHealthy probes the daemon until it reports the version of tag, for at most
// healthWindow on u.Clock. A probe is cancelled when the window closes.
func (u *Updater) awaitHealthy(ctx context.Context, tag string) (string, bool) {
	deadline := u.Clock.Now().Add(healthWindow)
	for {
		left := deadline.Sub(u.Clock.Now())
		if left <= 0 {
			return "", false
		}
		pctx, cancel := context.WithCancel(ctx)
		t := u.Clock.AfterFunc(left, cancel)
		v, err := u.Health(pctx)
		t.Stop()
		cancel()
		if err == nil {
			if c, cerr := release.Compare(v, tag); cerr == nil && c == 0 {
				return v, true
			}
		}
		<-u.Clock.After(healthPoll)
	}
}

// rollback puts the previous binaries back and restarts the service on them.
func (u *Updater) rollback(s *staging) error {
	if err := s.restore(s.bins); err != nil {
		return err
	}
	if err := u.Service.Restart(u.ServiceName); err != nil {
		return fmt.Errorf("update: previous binaries restored, service restart failed: %w", err)
	}
	return nil
}
