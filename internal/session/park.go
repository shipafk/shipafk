// Parking, restarts and archiving. A session is parked when its process is about to go away
// or is already gone: before an update restarts the daemon, and at start for every session
// that was still live. Parked sessions are then resumed. The state a session had before it
// was parked is kept in the meta table, so that it survives the restart.
package session

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
)

const (
	parkReason        = "daemon_restart" // of the parked and resumed events
	interruptedReason = "interrupted"    // of the turn_failed event
	parkedKeyPrefix   = "session_parked:"
	resumeAtOnce      = 2

	noTerminalReason = "The session was interrupted before its agent started."
)

// liveStates are the states of a session whose agent process should be running.
var liveStates = []State{StateStarting, StateWorking, StateAwaitingApproval, StateAwaitingInput}

// parkState is what parking and resuming after a restart keep in memory.
type parkState struct {
	// parking is set from the start of Park, so that nothing more is resumed in a daemon
	// that is about to restart.
	parking atomic.Bool
}

// Park parks every live session before the daemon restarts: it stops the agent, closes its
// terminal, forgets its token and records the parked state. It returns how many sessions
// it parked. When it returns an error the daemon does not restart, so the sessions that
// were parked are resumed again.
func (s *Service) Park(ctx context.Context) (int, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return 0, nil
	}
	s.begin()
	s.parking.Store(true)
	list, err := s.listRows(ctx, "", liveStates)
	if err != nil {
		s.parking.Store(false)
		return 0, err
	}
	// A caller that gives up must not leave a session half parked.
	work := context.WithoutCancel(ctx)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		parked int
		errs   []error
	)
	// All at once: each terminal may take its grace period to end.
	for _, v := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			done, err := s.parkRunning(work, v.ID)
			mu.Lock()
			defer mu.Unlock()
			if done {
				parked++
			}
			errs = append(errs, err)
		}()
	}
	wg.Wait()
	err = errors.Join(append(errs, ctx.Err())...)
	if err != nil {
		s.parking.Store(false)
		s.ResumeParked()
	}
	return parked, err
}

// parkRunning stops the process of one session and parks it, unless it is no longer live.
func (s *Service) parkRunning(ctx context.Context, id string) (bool, error) {
	live := func(st State) bool { return slices.Contains(liveStates, st) }
	v, unlock, err := s.lockStopped(ctx, id, live)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !live(v.State) {
		return false, nil
	}
	return s.markParked(ctx, v)
}

// Recover parks every session that is still in a live state. It is for the start of the
// daemon, before anything can reach a session: no process of the last run survived, so
// each of them was cut off.
func (s *Service) Recover(ctx context.Context) error {
	if !s.cfg.Features.On(feature.Sessions) {
		return nil
	}
	list, err := s.listRows(ctx, "", liveStates)
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range list {
		unlock := s.lockLife(v.ID)
		_, err := s.markParked(ctx, v)
		unlock()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// markParked records that the session v, whose process is gone, is parked. The state is
// written last, so that a daemon that dies in between does this again at its next start,
// without repeating an event. A step that fails does not keep the session from being
// parked: parked reports whether its state says so now. The caller holds the life lock.
func (s *Service) markParked(ctx context.Context, v Session) (parked bool, err error) {
	var errs []error
	if _, err := s.cfg.DB.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, parkedKeyPrefix+v.ID, string(v.State)); err != nil {
		errs = append(errs, fmt.Errorf("session: remember the state: %w", err))
	}
	// The agent does not ask again after the resume: the turn that waited for the answer is over.
	if err := s.deferApprovals(ctx, v); err != nil {
		errs = append(errs, fmt.Errorf("session: defer the approvals: %w", err))
	}
	failed, noted, err := s.parkRecorded(ctx, v)
	errs = append(errs, err)
	if (v.State == StateWorking || v.State == StateAwaitingApproval) && !failed {
		errs = append(errs, s.note(ctx, v.ID, "turn_failed", interruptedReason))
	}
	if !noted {
		errs = append(errs, s.note(ctx, v.ID, "parked", parkReason))
	}
	if err := s.SetState(ctx, v.ID, StateParked, ""); err != nil {
		return false, errors.Join(append(errs, err)...)
	}
	return true, errors.Join(errs...)
}

// deferApprovals closes the requests that a daemon which was killed left open, with their
// cards: a device would offer them forever otherwise.
func (s *Service) deferApprovals(ctx context.Context, v Session) error {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM approvals WHERE session_id = ? AND state = 'pending' ORDER BY created_at, id`, v.ID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		payload, err := json.Marshal(map[string]any{"approval_id": id, "state": approvalDeferred, "by_device": nil})
		if err == nil {
			_, err = s.Append(ctx, v.ID, agent.Event{Kind: "approval_resolved", Payload: payload})
		}
		errs = append(errs, err)
		_, err = s.cfg.DB.ExecContext(ctx, `UPDATE approvals SET state = 'deferred', decided_at = ?
			WHERE id = ? AND state = 'pending'`, s.cfg.Clock.Now().UnixMilli(), id)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// parkRecorded says which events of this parking the end of the log already holds, after a
// daemon that died while it parked the session.
func (s *Service) parkRecorded(ctx context.Context, v Session) (failed, parked bool, err error) {
	last, err := s.Events(ctx, v.ID, 0, v.LastSeq+1, 2)
	if err != nil {
		return false, false, err
	}
	if n := len(last); n > 0 && last[n-1].Kind == "parked" {
		parked, last = true, last[:n-1]
	}
	if n := len(last); n > 0 && last[n-1].Kind == "turn_failed" {
		var payload struct {
			Reason string `json:"reason"`
		}
		failed = json.Unmarshal(last[n-1].Payload, &payload) == nil && payload.Reason == interruptedReason
	}
	return failed, parked, nil
}

// note appends an event whose payload is a reason.
func (s *Service) note(ctx context.Context, id, kind, reason string) error {
	payload, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		return errEventPayload
	}
	_, err = s.Append(context.WithValue(ctx, ownEvent{}, true), id, agent.Event{Kind: kind, Payload: payload})
	return err
}

// ResumeParked resumes the parked sessions in the background, resumeAtOnce at a time, the
// oldest first. It is for the start of the daemon, after every module has started. Close
// waits for it.
func (s *Service) ResumeParked() {
	if !s.cfg.Features.On(feature.Sessions) {
		return
	}
	s.begin()
	s.parking.Store(false)
	s.spawn(s.resumeAll)
}

func (s *Service) resumeAll() {
	list, err := s.listRows(s.ctx, "", []State{StateParked})
	if err != nil {
		s.log.Warn("the parked sessions were not resumed", "error", err)
		return
	}
	slices.SortFunc(list, func(a, b Session) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	next := make(chan string, len(list))
	for _, v := range list {
		next <- v.ID
	}
	close(next)
	var wg sync.WaitGroup
	for range resumeAtOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range next {
				if s.ctx.Err() != nil || s.parking.Load() {
					return
				}
				if err := s.resumeParked(id); err != nil && s.ctx.Err() == nil {
					s.log.Warn("a parked session was not resumed", "session_id", id, "error", err)
				}
			}
		}()
	}
	wg.Wait()
}

// resumeParked resumes one session and waits until its agent has started, so that only
// resumeAtOnce agents start at a time. A session that cannot resume becomes failed.
func (s *Service) resumeParked(id string) error {
	r, was, err := s.reopen(id)
	if r == nil {
		return err
	}
	ok := s.settled(r)
	close(r.ready)
	switch {
	case ok && (was == StateWorking || was == StateAwaitingApproval):
		s.spawn(func() { s.carryOn(r) })
	case !ok && r.ctx.Err() == nil:
		s.fail(r, unsettledReason)
	}
	return err
}

// reopen starts the agent of a parked session again and moves the session back to where it
// was. It returns the new run, whose ready channel the caller closes, and the state the
// session had before it was parked, or nil when nothing was started. A session that someone else has taken over meanwhile is left as it is.
func (s *Service) reopen(id string) (opened *run, was State, err error) {
	ctx := context.WithoutCancel(s.ctx)
	unlock := s.lockLife(id)
	defer unlock()
	v, err := s.Get(ctx, id)
	if err != nil || v.State != StateParked || s.currentRun(id) != nil {
		return nil, was, err
	}
	was, err = s.stateBefore(ctx, id)
	if err != nil {
		return nil, was, err
	}
	fail := func(reason string) {
		s.finish(id, StateFailed, reason, reason, nil)
		s.forgetParked(ctx, id)
	}
	_, err = s.loadProject(ctx, v.ProjectID)
	if errors.Is(err, errNoProject) {
		// Archived while the session was not running to be ended.
		s.finish(id, StateEnded, "", "ended", nil)
		s.forgetParked(ctx, id)
		return nil, was, nil
	}
	if err != nil {
		return nil, was, err
	}
	if was == StateStarting && v.TerminalID == "" {
		fail(noTerminalReason)
		return nil, was, nil
	}
	if info, err := os.Stat(v.Workdir); v.Workdir == "" || err != nil || !info.IsDir() {
		fail(errFolderGone.Message)
		return nil, was, nil
	}
	adapter, ok := s.cfg.Agents(v.Agent)
	if !ok {
		fail(errNoAgent.Message)
		return nil, was, nil
	}
	r := s.newRun(v, adapter)
	s.addRun(r)
	abandon := func() {
		close(r.ready)
		close(r.done)
		s.release(r, true)
	}
	if err := s.openAgent(r, v, true); err != nil {
		if s.ctx.Err() != nil {
			// The daemon is stopping: the session stays parked for the next start.
			abandon()
			return nil, was, nil
		}
		reason := s.reason(id, err)
		abandon()
		fail(reason)
		return nil, was, nil
	}
	// Whatever the agent was doing was cut off, a question it had asked included.
	if err := s.SetState(ctx, id, StateAwaitingInput, ""); err != nil {
		abandon()
		return nil, was, err
	}
	close(r.done)
	s.forgetParked(ctx, id)
	return r, was, s.note(ctx, id, "resumed", parkReason)
}

// stateBefore is the state a parked session had, awaiting_input when none was kept.
func (s *Service) stateBefore(ctx context.Context, id string) (State, error) {
	var was string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, parkedKeyPrefix+id).Scan(&was)
	if errors.Is(err, sql.ErrNoRows) {
		return StateAwaitingInput, nil
	}
	if err != nil {
		return "", fmt.Errorf("session: read the parked state: %w", err)
	}
	if !slices.Contains(liveStates, State(was)) {
		return StateAwaitingInput, nil
	}
	return State(was), nil
}

func (s *Service) forgetParked(ctx context.Context, id string) {
	if _, err := s.cfg.DB.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, parkedKeyPrefix+id); err != nil {
		s.log.Warn("the parked state of a session was not removed", "session_id", id, "error", err)
	}
}

// EndProject ends every session of an archived project. Worktrees and branches stay.
func (s *Service) EndProject(ctx context.Context, projectID string) {
	// "" would be every project.
	if !s.cfg.Features.On(feature.Sessions) || projectID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	list, err := s.Active(ctx, projectID)
	if err != nil {
		s.log.Warn("the sessions of an archived project were not ended", "project_id", projectID, "error", err)
		return
	}
	for _, v := range list {
		if _, err := s.End(ctx, v.ID); err != nil {
			s.log.Warn("a session of an archived project was not ended", "session_id", v.ID, "error", err)
			continue
		}
		s.forgetParked(ctx, v.ID)
	}
}
