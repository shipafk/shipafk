// The worker of each project's queue. A project has at most one worker goroutine, and only
// while it has something to do. The slot of a project is held by the row: an entry is taken
// from the queue only while no other entry of the project is in a busy state.
//
// A step may change the state of its entry itself, so the worker reads the row again after
// each step and goes on from what it finds. An entry that waits for a resolution goes on to
// the checks when something moves it to checking.
package landing

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/rpc"
)

// The modes of a landing that the worker knows by name.
const modeQueue = "queue"

// The reasons the worker gives for needs_attention.
const (
	reasonStepFailed    = "Landing failed. The server log has the details."
	reasonRestarted     = "The server restarted while a conflict was being resolved, so the rebase was undone."
	reasonNotUndone     = "The server restarted and the rebase of this session could not be undone."
	reasonNoLandingMode = "This way of landing is not available on this server."
)

var errStopped = errors.New("landing: a step stopped and left its entry unfinished")

// steps are what the worker calls for an entry. A nil one is the method of the Service.
type steps struct {
	prepare func(context.Context, Landing) (step, error)
	rebase  func(context.Context, Landing, string) ([]string, error)
	resolve func(context.Context, Landing) (step, error)
	check   func(context.Context, Landing) (step, error)
	finish  func(context.Context, Landing) (step, error)
	abort   func(context.Context, Landing) error
}

// workerState is what the workers hold.
type workerState struct {
	steps steps // set before any worker runs

	queueMu     sync.Mutex
	queueCtx    context.Context // of every worker; nil until Start
	stopQueue   context.CancelFunc
	queueClosed bool
	queueWG     sync.WaitGroup
	workers     map[string]bool               // by project: true when it has to look again
	parked      map[string]string             // by project: the entry that waits for a resolution
	inflight    map[string]context.CancelFunc // by landing: stops the step that runs for it
	modes       map[string]Mode
	onLanded    []func(ctx context.Context, l Landing)
}

// RegisterMode sets how entries of the mode name are landed.
func (s *Service) RegisterMode(name string, m Mode) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.modes == nil {
		s.modes = map[string]Mode{}
	}
	s.modes[name] = m
}

// mode returns how entries of the mode name are landed, and nil when nothing does. The queue
// is built in.
func (s *Service) mode(name string) Mode {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if m := s.modes[name]; m != nil {
		return m
	}
	if name == modeQueue {
		return queueMode{s}
	}
	return nil
}

// OnLanded adds a function that is called after an entry has landed.
func (s *Service) OnLanded(fn func(ctx context.Context, l Landing)) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	s.onLanded = append(s.onLanded, fn)
}

func (s *Service) landedCallbacks() []func(context.Context, Landing) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return slices.Clone(s.onLanded)
}

func (s *Service) stepsOf() steps {
	st := s.steps
	if st.prepare == nil {
		st.prepare = s.prepare
	}
	if st.rebase == nil {
		st.rebase = s.Rebase
	}
	if st.resolve == nil {
		st.resolve = s.resolve
	}
	if st.check == nil {
		st.check = s.check
	}
	if st.finish == nil {
		st.finish = s.finish
	}
	if st.abort == nil {
		st.abort = s.abort
	}
	return st
}

// Start takes up the entries an earlier run left. The daemon calls it only with the landing
// switch on. It does not wait for the rebases it has to undo.
func (s *Service) Start() error {
	s.queueMu.Lock()
	if s.queueCtx != nil || s.queueClosed {
		s.queueMu.Unlock()
		return nil
	}
	s.queueMu.Unlock()
	// Read before any worker can take an entry, so that these are all from the earlier run.
	left, err := s.interrupted(context.Background())
	if err != nil {
		return err
	}
	queued, err := s.queuedProjects(context.Background())
	if err != nil {
		return err
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queueCtx != nil || s.queueClosed {
		return nil
	}
	s.queueCtx, s.stopQueue = context.WithCancel(context.Background())
	ctx := s.queueCtx
	s.queueWG.Add(1)
	go func() {
		defer s.queueWG.Done()
		s.restore(ctx, left)
		for _, projectID := range queued {
			s.wake(projectID)
		}
	}()
	return nil
}

// Close stops the workers and waits for them. An entry whose step is stopped keeps its state,
// for the next Start.
func (s *Service) Close() error {
	s.queueMu.Lock()
	s.queueClosed = true
	if s.stopQueue != nil {
		s.stopQueue()
	}
	s.queueMu.Unlock()
	s.queueWG.Wait()
	return nil
}

// interrupted returns the entries that hold a slot.
func (s *Service) interrupted(ctx context.Context) ([]Landing, error) {
	return s.query(ctx, `SELECT `+landingColumns+` FROM landings WHERE state IN `+busyList+` ORDER BY created_at, id`)
}

func (s *Service) queuedProjects(ctx context.Context) ([]string, error) {
	list, err := s.query(ctx, `SELECT `+landingColumns+` FROM landings WHERE state = 'queued' ORDER BY project_id, position`)
	if err != nil {
		return nil, err
	}
	var projects []string
	for _, l := range list {
		projects = append(projects, l.ProjectID)
	}
	return slices.Compact(projects), nil
}

// restore undoes the rebase of each entry an earlier run left. One that was being rebased,
// checked or pushed goes back to the front of the queue. One that had a conflict needs its
// member, because the resolution is lost.
func (s *Service) restore(ctx context.Context, left []Landing) {
	for _, l := range left {
		abortErr := s.stepsOf().abort(ctx, l)
		if ctx.Err() != nil {
			return // closing: the next start does this again
		}
		to, detail := StateQueued, Detail{}
		switch {
		case abortErr != nil:
			s.cfg.Logger.Error("a rebase was not undone", "landing", l.ID, "error", abortErr)
			to, detail = StateNeedsAttention, Detail{Files: l.Detail.Files, Reason: reasonNotUndone}
		case l.State == StateConflict || l.State == StateResolving || l.State == StateAwaitingReview:
			to, detail = StateNeedsAttention, Detail{Files: l.Detail.Files, Reason: reasonRestarted}
		}
		if err := s.move(ctx, l.ID, l.State, to, detail); err != nil {
			s.cfg.Logger.Error("a landing was not taken up again", "landing", l.ID, "error", err)
		}
	}
}

// wake makes the worker of a project look at its entries. Without Start, or after Close, it
// does nothing.
func (s *Service) wake(projectID string) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queueCtx == nil || s.queueClosed {
		return
	}
	if s.workers == nil {
		s.workers = map[string]bool{}
	}
	if _, running := s.workers[projectID]; running {
		s.workers[projectID] = true
		return
	}
	s.workers[projectID] = false
	ctx := s.queueCtx
	s.queueWG.Add(1)
	go func() {
		defer s.queueWG.Done()
		for {
			s.run(ctx, projectID)
			s.queueMu.Lock()
			if !s.workers[projectID] || ctx.Err() != nil {
				delete(s.workers, projectID)
				s.queueMu.Unlock()
				return
			}
			s.workers[projectID] = false
			s.queueMu.Unlock()
		}
	}()
}

// interrupt stops the step that runs for a landing, if one does.
func (s *Service) interrupt(landingID string) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if cancel := s.inflight[landingID]; cancel != nil {
		cancel()
	}
}

func (s *Service) park(projectID, landingID string) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.parked == nil {
		s.parked = map[string]string{}
	}
	s.parked[projectID] = landingID
}

// unpark forgets the parked entry of a project, and reports false when it is no longer
// landingID.
func (s *Service) unpark(projectID, landingID string) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.parked[projectID] != landingID {
		return false
	}
	delete(s.parked, projectID)
	return true
}

// run lands the queued entries of one project, one at a time.
func (s *Service) run(ctx context.Context, projectID string) {
	for ctx.Err() == nil && s.turn(ctx, projectID) {
	}
}

// turn does the next piece of work of a project, and reports false when there is none.
func (s *Service) turn(ctx context.Context, projectID string) bool {
	s.queueMu.Lock()
	parked := s.parked[projectID]
	s.queueMu.Unlock()
	if parked != "" {
		l, err := s.get(ctx, parked)
		if err != nil {
			s.cfg.Logger.Error("a waiting landing was not read", "landing", parked, "error", err)
			return false
		}
		switch l.State {
		case StateConflict, StateResolving, StateAwaitingReview:
			return false
		}
		if !s.unpark(projectID, l.ID) {
			return false
		}
		switch l.State {
		case StateChecking: // the resolution was approved
			s.runTurn(ctx, l, func(ctx context.Context) (string, Detail, error) {
				return "", Detail{}, s.pipeline(ctx, l, StateChecking)
			})
		case StateCancelled:
			s.undoRebase(ctx, l)
		}
		return true
	}

	l, ok, err := s.next(ctx, projectID)
	if err != nil {
		s.cfg.Logger.Error("the queue was not read", "project", projectID, "error", err)
	}
	if err != nil || !ok {
		return false
	}
	err = s.transition(ctx, l.ID, StateQueued, StateRebasing, l.Detail, placement{onlyIfFree: true})
	if errors.Is(err, errMoved) {
		return false // the slot is held, or another call changed the entry
	}
	if err != nil {
		s.cfg.Logger.Error("a landing was not started", "landing", l.ID, "error", err)
		return false
	}
	l.State, l.Position = StateRebasing, 0
	m := s.mode(l.Mode)
	if m == nil {
		if err := s.move(ctx, l.ID, l.State, StateNeedsAttention, Detail{Reason: reasonNoLandingMode}); err != nil {
			s.cfg.Logger.Error("a landing was not stopped", "landing", l.ID, "error", err)
			return false
		}
		return true
	}
	s.runTurn(ctx, l, func(ctx context.Context) (string, Detail, error) { return m.Land(ctx, l) })
	return true
}

// runTurn runs land for l, which a cancel stops, and settles the entry afterwards.
func (s *Service) runTurn(ctx context.Context, l Landing, land func(context.Context) (string, Detail, error)) {
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.queueMu.Lock()
	if s.inflight == nil {
		s.inflight = map[string]context.CancelFunc{}
	}
	s.inflight[l.ID] = cancel
	s.queueMu.Unlock()
	to, detail, landErr := land(stepCtx)
	s.queueMu.Lock()
	delete(s.inflight, l.ID)
	s.queueMu.Unlock()
	if ctx.Err() != nil {
		return // closing: the next Start takes the entry up
	}

	cur, err := s.get(ctx, l.ID)
	if err != nil {
		s.cfg.Logger.Error("a landing was not read", "landing", l.ID, "error", err)
		return
	}
	switch {
	case cur.State == StateCancelled:
		s.unpark(cur.ProjectID, cur.ID)
		s.undoRebase(ctx, cur)
	case landErr != nil:
		s.unpark(cur.ProjectID, cur.ID)
		s.failTurn(ctx, cur, landErr)
	case to != "" && to != cur.State:
		if err := s.move(ctx, cur.ID, cur.State, to, detail); err != nil {
			s.cfg.Logger.Error("a landing was not moved on", "landing", cur.ID, "error", err)
		}
	}
}

// undoRebase ends the rebase of an entry.
func (s *Service) undoRebase(ctx context.Context, l Landing) {
	if err := s.stepsOf().abort(ctx, l); err != nil {
		s.cfg.Logger.Error("a rebase was not undone", "landing", l.ID, "error", err)
	}
}

// failTurn ends an entry whose step failed and that still holds the slot.
func (s *Service) failTurn(ctx context.Context, l Landing, cause error) {
	s.cfg.Logger.Error("a landing failed", "landing", l.ID, "state", l.State, "error", cause)
	if !busy(l.State) {
		return
	}
	// After the rebase the branch is complete, so only an unfinished rebase is undone.
	if l.State != StateChecking && l.State != StatePushing {
		s.undoRebase(ctx, l)
	}
	detail := Detail{Files: l.Detail.Files, Reason: reasonStepFailed}
	// Only an rpc.Error carries a message that is written for the member.
	var told *rpc.Error
	if errors.As(cause, &told) {
		detail.Reason = told.Message
	}
	if err := s.move(ctx, l.ID, l.State, StateNeedsAttention, detail); err != nil {
		s.cfg.Logger.Error("a landing was not stopped", "landing", l.ID, "error", err)
	}
}

// queueMode lands an entry by rebasing it, checking it and moving the default branch.
type queueMode struct{ s *Service }

func (m queueMode) Land(ctx context.Context, l Landing) (string, Detail, error) {
	// The pipeline moves the entry itself, so there is no state to return.
	return "", Detail{}, m.s.pipeline(ctx, l, StateRebasing)
}

// pipeline calls the steps of the queue for l, from the one of the state at, until one says
// wait or stop, or something else has taken the entry out of its turn.
func (s *Service) pipeline(ctx context.Context, l Landing, at string) error {
	st := s.stepsOf()
	// What the row says is read even after a cancel has stopped ctx.
	read := context.WithoutCancel(ctx)
	id := l.ID

	// enter moves the entry to the state to, keeping its detail, and reports whether the
	// steps of that state may run.
	enter := func(to string) (bool, error) {
		cur, err := s.get(read, id)
		if err != nil {
			return false, err
		}
		if !busy(cur.State) || ctx.Err() != nil {
			return false, nil
		}
		if cur.State != to {
			err := s.move(read, id, cur.State, to, cur.Detail)
			if errors.Is(err, errMoved) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			cur.State = to
		}
		l = cur
		return true, nil
	}
	// goOn reports whether the step that answered res lets the entry go on.
	goOn := func(res step, stepErr error) (bool, error) {
		if stepErr != nil {
			return false, stepErr
		}
		switch res {
		case next:
			return true, nil
		case wait:
			return false, nil
		}
		cur, err := s.get(read, id)
		if err != nil {
			return false, err
		}
		if busy(cur.State) {
			return false, errStopped
		}
		return false, nil
	}

	for {
		if at == StateRebasing {
			if ok, err := enter(StateRebasing); !ok {
				return err
			}
			if ok, err := goOn(st.prepare(ctx, l)); !ok {
				return err
			}
			if ok, err := enter(StateRebasing); !ok {
				return err
			}
			var branch string
			if err := s.cfg.DB.QueryRowContext(ctx, `SELECT default_branch FROM projects WHERE id = ?`,
				l.ProjectID).Scan(&branch); err != nil {
				return err
			}
			conflicts, err := st.rebase(ctx, l, "refs/heads/"+branch)
			if err != nil {
				return err
			}
			if len(conflicts) > 0 {
				// Rebase may have stored what abort needs, so the row is read again.
				if ok, err := enter(StateRebasing); !ok {
					return err
				}
				detail := l.Detail
				detail.Files = conflicts
				if err := s.move(read, id, StateRebasing, StateConflict, detail); err != nil {
					return err
				}
				l.State, l.Detail = StateConflict, detail
				// Set before the step, so that an approval cannot be missed.
				s.park(l.ProjectID, id)
				if ok, err := goOn(st.resolve(ctx, l)); !ok {
					return err
				}
				s.unpark(l.ProjectID, id)
			}
		}

		if ok, err := enter(StateChecking); !ok {
			return err
		}
		if ok, err := goOn(st.check(ctx, l)); !ok {
			return err
		}
		if ok, err := enter(StatePushing); !ok {
			return err
		}
		res, stepErr := st.finish(ctx, l)
		if stepErr != nil {
			return stepErr
		}
		cur, err := s.get(read, id)
		if err != nil {
			return err
		}
		// A rejected push starts again from the beginning.
		if cur.State == StateRebasing {
			at = StateRebasing
			continue
		}
		if ok, err := goOn(res, nil); !ok {
			return err
		}
		if cur.State != StatePushing {
			return nil
		}
		return s.move(read, id, StatePushing, StateLanded, cur.Detail)
	}
}
