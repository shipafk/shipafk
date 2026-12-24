// The worker of each project's queue. A project has at most one worker goroutine, and only
// while it has something to do. The slot of a project is held by the row: an entry is taken
// from the queue only while no other entry of the project is in a busy state.
//
// A step may change the state of its entry itself, so the worker reads the row again after
// each step and goes on from what it finds. An entry that waits for a resolution goes on to
// the checks when something moves it to checking.
//
// An entry gives up its slot only after its rebase has been undone (leave). While that fails
// it keeps its state, no step runs for it, and it is tried again later.
package landing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

// abortRetry is how long the worker waits before it tries a failed undo again.
const abortRetry = time.Minute

// The modes of a landing that the worker knows by name.
const modeQueue = "queue"

// The reasons the worker gives for needs_attention.
const (
	reasonStepFailed    = "Landing failed. The server log has the details."
	reasonRestarted     = "The server restarted while a conflict was being resolved, so the rebase was undone."
	reasonUpdateStopped = "The server restarted during the branch update, so it was undone. Start it again."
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
	workers     map[string]bool     // by project: true when it has to look again
	parked      map[string]string   // by project: the entry that waits for a resolution
	inflight    map[string]stepRun  // by landing: the step that runs for it
	cancelling  map[string]int      // by landing: how many cancels are at work on it
	leavings    map[string]*leaving // by landing
	undoEvery   time.Duration       // zero: abortRetry
	modes       map[string]Mode
	onLanded    []func(ctx context.Context, l Landing)

	// gate makes a cancel, and an approval, exclude the move of the pipeline to another state,
	// so that a cancel never stops a push that has started. It is taken before queueMu.
	gate sync.Mutex
}

// stepRun is the step that runs for an entry.
type stepRun struct {
	cancel context.CancelFunc
	done   chan struct{} // closed when the step and what follows it have returned
}

// leaving is the undo of one entry's rebase and where the entry goes after it.
type leaving struct {
	mu sync.Mutex // held while abort and the move after it run: one abort per entry at a time

	// The rest is guarded by queueMu.
	due      bool // the entry has not got to its target yet
	from, to string
	detail   Detail
	retrying bool // a goroutine will try again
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
		// A project without an interrupted entry does not wait for the others.
		for _, projectID := range queued {
			if !slices.ContainsFunc(left, func(l Landing) bool { return l.ProjectID == projectID }) {
				s.wake(projectID)
			}
		}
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
// member, because the resolution is lost. One whose rebase cannot be undone yet keeps its
// state and is tried again, without holding up the others. A branch update is not taken up
// again: its entry goes back to pr_open.
func (s *Service) restore(ctx context.Context, left []Landing) {
	// Every target is remembered first, so that nothing runs for an entry before its undo.
	planned := make([]*leaving, len(left))
	for i, l := range left {
		to, detail := StateQueued, Detail{}
		if l.State == StateConflict || l.State == StateResolving || l.State == StateAwaitingReview {
			to, detail = StateNeedsAttention, Detail{Files: l.Detail.Files, Reason: reasonRestarted}
		}
		if l.Detail.Update {
			detail = Detail{Reason: reasonUpdateStopped} // plan sends it to pr_open
		}
		planned[i] = s.plan(l, to, detail)
	}
	var wg sync.WaitGroup
	for i, l := range left {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.arrive(ctx, l.ID, planned[i]) // logged and tried again there
		}()
	}
	wg.Wait()
}

// leave is how an entry with a rebase of ours leaves its state: abort first, and the move to
// the state to only after that has succeeded. When abort fails, the entry keeps its state and
// its commit, the worker tries again later, and the error is returned.
func (s *Service) leave(ctx context.Context, l Landing, to string, detail Detail) error {
	return s.arrive(ctx, l.ID, s.plan(l, to, detail))
}

// plan remembers that l is to go to the state to once its rebase is undone. A target that is
// remembered already stays, unless the new one is cancelled. A branch update always goes back
// to pr_open, whatever was asked for, because its pull request stays open.
func (s *Service) plan(l Landing, to string, detail Detail) *leaving {
	if l.Detail.Update {
		to, detail = StatePROpen, Detail{Reason: detail.Reason}
	}
	u := s.leavingOf(l.ID)
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if !u.due || to == StateCancelled {
		u.due, u.from, u.to, u.detail = true, l.State, to, detail
	}
	return u
}

func (s *Service) leavingOf(landingID string) *leaving {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.leavings == nil {
		s.leavings = map[string]*leaving{}
	}
	u := s.leavings[landingID]
	if u == nil {
		u = &leaving{}
		s.leavings[landingID] = u
	}
	return u
}

// arrive undoes the rebase of an entry and moves it to its remembered target, if it still has
// one.
func (s *Service) arrive(ctx context.Context, landingID string, u *leaving) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	s.queueMu.Lock()
	due, from, to, detail := u.due, u.from, u.to, u.detail
	s.queueMu.Unlock()
	if !due {
		return nil
	}
	// Forgotten before the move, which wakes a worker that may take the entry at once.
	forget := func() {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		u.due = false
	}

	read := context.WithoutCancel(ctx)
	cur, err := s.get(read, landingID)
	if errors.Is(err, errNoLanding) || err == nil && cur.State != from {
		forget() // something else has moved or removed it
		return nil
	}
	if err == nil {
		err = s.stepsOf().abort(ctx, cur)
	}
	if err == nil {
		forget()
		if err = s.move(read, landingID, from, to, detail); err == nil || errors.Is(err, errMoved) {
			return nil
		}
	}
	if ctx.Err() == nil {
		s.cfg.Logger.Error("a rebase was not undone", "landing", landingID, "error", err)
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	u.due = true
	s.retryLocked(landingID, u)
	return err
}

// retryLocked starts the goroutine that tries an undo again, unless one waits already or the
// service does not run. The caller holds queueMu.
func (s *Service) retryLocked(landingID string, u *leaving) {
	if u.retrying || s.queueCtx == nil || s.queueClosed {
		return
	}
	u.retrying = true
	ctx, every := s.queueCtx, s.undoEvery
	if every == 0 {
		every = abortRetry
	}
	s.queueWG.Add(1)
	go func() {
		defer s.queueWG.Done()
		for {
			timer := s.cfg.Clock.NewTimer(every)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C():
			}
			_ = s.arrive(ctx, landingID, u) // logged there
			s.queueMu.Lock()
			done := !u.due
			u.retrying = !done
			s.queueMu.Unlock()
			if done {
				return
			}
		}
	}()
}

// held reports whether a cancel, or an undo that has not succeeded yet, has the entry. No step
// runs for it then.
func (s *Service) held(landingID string) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return s.heldLocked(landingID)
}

func (s *Service) heldLocked(landingID string) bool {
	u := s.leavings[landingID]
	return s.cancelling[landingID] > 0 || u != nil && u.due
}

// markCancelling keeps steps from starting for an entry until unmark is called.
func (s *Service) markCancelling(landingID string) (unmark func()) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.cancelling == nil {
		s.cancelling = map[string]int{}
	}
	s.cancelling[landingID]++
	return func() {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		if s.cancelling[landingID]--; s.cancelling[landingID] == 0 {
			delete(s.cancelling, landingID)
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

// stopStep stops the step that runs for a landing, if one does, and waits until it has
// returned.
func (s *Service) stopStep(landingID string) {
	s.queueMu.Lock()
	run, ok := s.inflight[landingID]
	s.queueMu.Unlock()
	if ok {
		run.cancel()
		<-run.done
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
		switch {
		case l.State != StateChecking:
		case l.Detail.Update: // approved: only published, never checked or merged
			s.publishApproved(ctx, l)
		default: // the resolution was approved
			s.runTurn(ctx, l, func(ctx context.Context) (string, Detail, error) {
				return "", Detail{}, s.pipeline(ctx, l, StateChecking)
			})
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
	run := stepRun{cancel: cancel, done: make(chan struct{})}
	s.queueMu.Lock()
	if s.heldLocked(l.ID) {
		s.queueMu.Unlock()
		return
	}
	if s.inflight == nil {
		s.inflight = map[string]stepRun{}
	}
	s.inflight[l.ID] = run
	s.queueMu.Unlock()
	// A cancel waits for all of this, what follows the step included.
	defer func() {
		s.queueMu.Lock()
		// A new update of the entry may have begun since this step moved it to pr_open.
		if s.inflight[l.ID].done == run.done {
			delete(s.inflight, l.ID)
		}
		s.queueMu.Unlock()
		close(run.done)
	}()
	to, detail, landErr := land(stepCtx)
	if ctx.Err() != nil {
		return // closing: the next Start takes the entry up
	}
	if s.held(l.ID) {
		return // the cancel, or the next try of the undo, goes on from here
	}

	cur, err := s.get(ctx, l.ID)
	if err != nil {
		s.cfg.Logger.Error("a landing was not read", "landing", l.ID, "error", err)
		return
	}
	switch {
	case cur.State == StateCancelled:
		s.unpark(cur.ProjectID, cur.ID)
	case landErr != nil:
		s.unpark(cur.ProjectID, cur.ID)
		s.failTurn(ctx, cur, landErr)
	case to != "" && to != cur.State:
		if err := s.move(ctx, cur.ID, cur.State, to, detail); err != nil {
			s.cfg.Logger.Error("a landing was not moved on", "landing", cur.ID, "error", err)
		}
	}
}

// failTurn ends an entry whose step failed and that still holds the slot.
func (s *Service) failTurn(ctx context.Context, l Landing, cause error) {
	s.cfg.Logger.Error("a landing failed", "landing", l.ID, "state", l.State, "error", cause)
	// A cancel, or an undo that is still due, keeps its own target and reason.
	if !busy(l.State) || s.held(l.ID) {
		return
	}
	detail := Detail{Files: l.Detail.Files, Reason: reasonStepFailed}
	// Only an rpc.Error carries a message that is written for the member.
	var told *rpc.Error
	if errors.As(cause, &told) {
		detail.Reason = told.Message
	}
	_ = s.leave(ctx, l, StateNeedsAttention, detail) // logged and tried again there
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
		s.gate.Lock()
		defer s.gate.Unlock()
		cur, err := s.get(read, id)
		if err != nil {
			return false, err
		}
		if !busy(cur.State) || ctx.Err() != nil || s.held(id) {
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
		if busy(cur.State) && !s.held(id) {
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
