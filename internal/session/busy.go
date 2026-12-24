// What keeps a server up on behalf of its sessions.
package session

import (
	"context"
	"time"
)

// backgroundHold is how long a report of background tasks keeps a session busy. The agent
// does not promise a further report when a task ends.
const backgroundHold = 4 * time.Hour

// reportBackground records the number of background tasks the process r reported.
func (s *Service) reportBackground(r *run, n int) {
	now := s.cfg.Clock.Now()
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r.background, r.backgroundAt = n, now
}

// Busy says whether a session is starting or working, or an agent process has background
// tasks. Sessions that cannot be read count as busy.
func (s *Service) Busy() (reason string, busy bool) {
	var n int
	if err := s.cfg.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM sessions WHERE state IN (?, ?)`,
		string(StateStarting), string(StateWorking)).Scan(&n); err != nil {
		return "the sessions cannot be read", true
	}
	if n > 0 {
		return "a session is working", true
	}
	now := s.cfg.Clock.Now()
	s.runMu.Lock()
	defer s.runMu.Unlock()
	for _, r := range s.runs {
		// The tasks of a process that is gone are gone with it.
		if !r.stopped && !r.exited && r.background > 0 && now.Sub(r.backgroundAt) < backgroundHold {
			return "an agent has background tasks", true
		}
	}
	return "", false
}
