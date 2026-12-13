package update

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shipafk/shipafk/internal/release"
)

// defaultHealthWindow is how long a restarted daemon has to answer with the expected
// version when Updater.HealthWindow is 0; healthPoll is the pause between probes.
const (
	defaultHealthWindow = 30 * time.Second
	healthPoll          = 500 * time.Millisecond
)

// ErrRolledBack reports that the new daemon was not healthy within 30 s and the previous
// binaries were restored and restarted.
var ErrRolledBack = errors.New("update: new daemon not healthy within 30 s, previous version restored")

// ErrRollbackUnhealthy reports that the previous binaries were restored and restarted but
// the previous version did not answer within the health window either.
var ErrRollbackUnhealthy = errors.New("update: previous version restored but not answering")

// errNotHealthy is the same failure when restoring the previous version failed too.
var errNotHealthy = errors.New("update: new daemon not healthy within 30 s")

// awaitHealthy probes the daemon until it reports the version of tag, for at most
// the health window on u.Clock. A probe is cancelled when the window closes.
func (u *Updater) awaitHealthy(ctx context.Context, tag string) (string, bool) {
	window := u.HealthWindow
	if window <= 0 {
		window = defaultHealthWindow
	}
	deadline := u.Clock.Now().Add(window)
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

// rollback puts the previous binaries back, restarts the service on them and waits for
// the previous version to answer (ErrRollbackUnhealthy when it does not).
func (u *Updater) rollback(ctx context.Context, s *staging) error {
	if err := s.restore(s.bins); err != nil {
		return err
	}
	if err := u.Service.Restart(u.ServiceName); err != nil {
		return fmt.Errorf("update: previous binaries restored, service restart failed: %w", err)
	}
	if _, ok := u.awaitHealthy(ctx, u.Current); !ok {
		return ErrRollbackUnhealthy
	}
	return nil
}
