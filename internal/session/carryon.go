package session

import (
	"context"
	"strconv"

	"github.com/shipafk/shipafk/internal/agent"
)

const (
	continuedKeyPrefix = "session_continued:"
	maxContinued       = 3 // turns in a row that restarts cut off and the server continues

	// continuePrompt is what the server asks after a restart in the middle of a turn.
	continuePrompt = "The server restarted while you were working. Look at what is already done, then go on where you stopped."
)

// carryOn asks the agent to go on with the turn that a restart of the server cut off, unless
// the project does not want that, a landing has the session, or restarts keep cutting it off.
func (s *Service) carryOn(r *run) {
	ctx := context.WithoutCancel(s.ctx)
	project, err := s.loadProject(ctx, r.projectID)
	if err != nil || !s.cfg.Settings(project.Dir, s.log).ContinueAfterRestart {
		return
	}
	if busy, err := s.landingIn(ctx, r.id, "queued", "rebasing", "conflict", "resolving", "awaiting_review", "checking", "pushing"); err != nil || busy {
		return
	}
	var n int
	if err := s.cfg.DB.QueryRowContext(ctx, `INSERT INTO meta (key, value) VALUES (?, '1')
		ON CONFLICT (key) DO UPDATE SET value = CAST(value AS INTEGER) + 1 RETURNING CAST(value AS INTEGER)`,
		continuedKeyPrefix+r.id).Scan(&n); err != nil {
		s.log.Warn("the continued turns of a session were not counted", "session_id", r.id, "error", err)
		return
	}
	if n > maxContinued {
		s.log.Warn("a session was cut off "+strconv.Itoa(maxContinued)+" times in a row and is left to its member", "session_id", r.id)
		return
	}
	if _, err := s.promptWith(ctx, r.id, promptSpec{text: continuePrompt, automatic: true}); err != nil && s.ctx.Err() == nil {
		s.log.Warn("a turn was not continued after a restart", "session_id", r.id, "error", err)
	}
}

// turnEnded is the OnEvent callback that forgets the count once a turn has ended by itself.
func (s *Service) turnEnded(ctx context.Context, v Session, _ int64, ev agent.Event) {
	if ev.Kind != "turn_finished" {
		return
	}
	if _, err := s.cfg.DB.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, continuedKeyPrefix+v.ID); err != nil {
		s.log.Warn("the continued turns of a session were not forgotten", "session_id", v.ID, "error", err)
	}
}
