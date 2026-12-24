// The update of an open entry's branch: rebased on the newest base with the resolve and review
// steps of the queue, then published by its mode. It holds the project's slot like a landing,
// but it never runs the checks and never moves the default branch. However it ends, the entry
// is pr_open again, and the worker's leave and plan see to that when it fails.
package landing

import (
	"context"
	"errors"

	"github.com/shipafk/shipafk/internal/rpc"
)

var (
	errUpdateBusy    = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "Another landing of this project is in progress."}
	errUpdateStopped = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "The branch update was stopped."}
	errNoUpdater     = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: reasonNoLandingMode}
)

// updateEnd is what Update answers.
type updateEnd struct {
	l   Landing
	err error
}

// Update brings the branch of the open entry landingID up to date. It returns when the branch
// is published, or, when there are conflicts, as soon as the entry waits for them to be
// resolved; the rest then goes on by itself. A caller that gives up does not stop the update.
func (s *Service) Update(ctx context.Context, landingID string) (Landing, error) {
	l, err := s.get(ctx, landingID)
	if err != nil {
		return Landing{}, err
	}
	m, ok := s.mode(l.Mode).(Updater)
	if !ok {
		return Landing{}, errNotBuilt
	}
	s.queueMu.Lock()
	if s.queueCtx == nil || s.queueClosed {
		s.queueMu.Unlock()
		return Landing{}, errNotBuilt
	}
	running := s.queueCtx
	s.queueWG.Add(1)
	s.queueMu.Unlock()

	// A caller that gives up must not leave an entry that nothing works on.
	err = s.transition(context.WithoutCancel(ctx), l.ID, StatePROpen, StateRebasing, Detail{Update: true},
		placement{onlyIfFree: true})
	if err != nil {
		defer s.queueWG.Done()
		if errors.Is(err, errMoved) {
			if cur, getErr := s.get(ctx, l.ID); getErr == nil && cur.State == StatePROpen {
				err = errUpdateBusy
			}
		}
		return Landing{}, err
	}
	l.State, l.Position, l.Detail = StateRebasing, 0, Detail{Update: true}

	end := make(chan updateEnd, 1) // gets exactly one answer
	go func() {
		defer s.queueWG.Done()
		answered := false
		var failed error = errUpdateStopped // stays when a cancel comes before the first step
		s.runTurn(running, l, func(ctx context.Context) (string, Detail, error) {
			failed = s.update(ctx, l, m, func(waiting Landing) {
				answered = true
				end <- updateEnd{l: waiting}
			})
			return "", Detail{}, failed
		})
		// runTurn has undone the rebase of a failed update by now.
		switch {
		case answered:
		case errors.Is(failed, context.Canceled):
			end <- updateEnd{err: errUpdateStopped}
		case failed != nil:
			end <- updateEnd{err: failed}
		default:
			cur, err := s.get(context.WithoutCancel(running), l.ID)
			end <- updateEnd{l: cur, err: err}
		}
	}()
	select {
	case r := <-end:
		return r.l, r.err
	case <-ctx.Done():
		return Landing{}, ctx.Err()
	}
}

// update does the steps of an update of l, which is rebasing. It calls waiting once, when the
// entry is left to its conflicts.
func (s *Service) update(ctx context.Context, l Landing, m Updater, waiting func(Landing)) error {
	onto, remote, err := m.Onto(ctx, l)
	if err != nil {
		return err
	}
	l.Detail = Detail{Update: true, Remote: remote}
	if err := s.move(ctx, l.ID, StateRebasing, StateRebasing, l.Detail); err != nil {
		return err
	}
	conflicts, err := s.stepsOf().rebase(ctx, l, onto)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return s.publishUpdate(ctx, l.ID, m)
	}

	// Rebase has stored what abort needs, so the row is read again.
	cur, err := s.enterUpdate(ctx, l.ID, StateRebasing)
	if err != nil {
		return err
	}
	detail := cur.Detail
	detail.Files = conflicts
	if err := s.move(context.WithoutCancel(ctx), l.ID, StateRebasing, StateConflict, detail); err != nil {
		return err
	}
	cur.State, cur.Detail = StateConflict, detail
	// Set before the step, so that an approval cannot be missed.
	s.park(cur.ProjectID, cur.ID)
	waiting(cur)
	res, err := s.stepsOf().resolve(ctx, cur)
	if err != nil {
		return err
	}
	if res == stop {
		now, err := s.get(context.WithoutCancel(ctx), l.ID)
		if err != nil {
			return err
		}
		if busy(now.State) && !s.held(l.ID) {
			return errStopped
		}
	}
	return nil
}

// enterUpdate moves an update to the state to, keeping its detail, and returns the entry. It
// gives errUpdateStopped when a cancel, a pending undo or Close has the entry.
func (s *Service) enterUpdate(ctx context.Context, landingID, to string) (Landing, error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	read := context.WithoutCancel(ctx)
	cur, err := s.get(read, landingID)
	if err != nil {
		return Landing{}, err
	}
	if !busy(cur.State) || ctx.Err() != nil || s.held(landingID) {
		return Landing{}, errUpdateStopped
	}
	if cur.State != to {
		if err := s.move(read, landingID, cur.State, to, cur.Detail); err != nil {
			return Landing{}, err
		}
		cur.State = to
	}
	return cur, nil
}

// publishUpdate publishes the rebased branch and puts the entry back in pr_open. It serves
// both an update without conflicts and an approved one.
func (s *Service) publishUpdate(ctx context.Context, landingID string, m Updater) error {
	// In pushing, a cancel is refused.
	if _, err := s.enterUpdate(ctx, landingID, StatePushing); err != nil {
		return err
	}
	cur, err := s.get(ctx, landingID)
	if err != nil {
		return err
	}
	if err := m.Publish(ctx, cur); err != nil {
		return err
	}
	// The remote has the branch by now, so the entry goes on even when Close has begun.
	return s.move(context.WithoutCancel(ctx), landingID, StatePushing, StatePROpen, Detail{})
}

// publishApproved takes up an update whose resolution its member has approved.
func (s *Service) publishApproved(ctx context.Context, l Landing) {
	// The goroutine that asked the agent may not have returned yet.
	s.queueMu.Lock()
	run, ok := s.inflight[l.ID]
	s.queueMu.Unlock()
	if ok {
		<-run.done
	}
	s.runTurn(ctx, l, func(ctx context.Context) (string, Detail, error) {
		m, ok := s.mode(l.Mode).(Updater)
		if !ok {
			return "", Detail{}, errNoUpdater
		}
		return "", Detail{}, s.publishUpdate(ctx, l.ID, m)
	})
}
