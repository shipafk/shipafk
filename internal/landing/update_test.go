package landing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	updateEntry  = "l_update"
	updateOnto   = "base-commit"
	updateRemote = "remote-commit"
)

// updateMode is a stub of the mode "pr".
type updateMode struct {
	publishErr error
	publishing func() // runs during Publish, when set

	mu        sync.Mutex
	published []Landing
}

func (m *updateMode) Land(context.Context, Landing) (string, Detail, error) {
	return StatePROpen, Detail{}, nil
}

func (m *updateMode) Onto(context.Context, Landing) (string, string, error) {
	return updateOnto, updateRemote, nil
}

func (m *updateMode) Publish(_ context.Context, l Landing) error {
	if m.publishing != nil {
		m.publishing()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.published = append(m.published, l)
	return m.publishErr
}

func (m *updateMode) calls() []Landing {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.published)
}

// openPull writes an entry whose pull request is open.
func (h *workerRig) openPull(id, projectID string) {
	h.t.Helper()
	h.exec(`INSERT INTO landings (id, project_id, session_id, mode, state, pr_number, created_at, updated_at)
		VALUES (?, ?, ?, 'pr', 'pr_open', 7, 1, 1)`, id, projectID, h.session(projectID))
}

// newUpdateRig has one open pull request. The checks and the queue's own steps must not run
// for it.
func newUpdateRig(t *testing.T) (*workerRig, *updateMode) {
	t.Helper()
	h := newWorkerRig(t)
	m := &updateMode{}
	h.s.RegisterMode("pr", m)
	h.s.cfg.Sessions = &resolveSessions{v: session.Session{MemberID: "m1"}}
	never := func(name string) func(context.Context, Landing) (step, error) {
		return func(context.Context, Landing) (step, error) {
			t.Errorf("%s ran for a branch update", name)
			return stop, errors.New("not for an update")
		}
	}
	h.s.steps.prepare, h.s.steps.check, h.s.steps.finish = never("prepare"), never("check"), never("finish")
	h.openPull(updateEntry, "p1")
	return h, m
}

// conflicting makes the rebase stop with a conflict and the resolve step leave it for review.
func (h *workerRig) conflicting() {
	h.s.steps.rebase = func(context.Context, Landing, string) ([]string, error) {
		return []string{"a.txt"}, nil
	}
	h.s.steps.resolve = func(ctx context.Context, l Landing) (step, error) {
		if err := h.s.move(ctx, l.ID, StateConflict, StateResolving, l.Detail); err != nil {
			return stop, err
		}
		return wait, h.s.move(ctx, l.ID, StateResolving, StateAwaitingReview, l.Detail)
	}
}

// toReview starts an update that conflicts and waits for its review.
func (h *workerRig) toReview() {
	h.t.Helper()
	got, err := h.s.Update(context.Background(), updateEntry)
	if err != nil || got.State != StateConflict || !slices.Equal(got.Detail.Files, []string{"a.txt"}) {
		h.t.Fatalf("Update: %s, %v", got.State, err)
	}
	h.waitState(updateEntry, StateAwaitingReview)
}

func (h *workerRig) wantOpen(reason string) {
	h.t.Helper()
	got := h.get(updateEntry)
	if got.State != StatePROpen || got.PRNumber != 7 || got.Detail.Reason != reason {
		h.t.Errorf("%s, number %d, reason %q, want pr_open, 7, %q", got.State, got.PRNumber, got.Detail.Reason, reason)
	}
	if got.Detail.Update || got.Detail.Remote != "" || got.Detail.Commit != "" || got.Detail.Diff != "" {
		h.t.Errorf("the update is still in the detail: %+v", got.Detail)
	}
}

func TestF20_UpdateWithoutConflictsReturnsToPROpen(t *testing.T) {
	h, m := newUpdateRig(t)
	var onto string
	h.s.steps.rebase = func(_ context.Context, _ Landing, ref string) ([]string, error) {
		onto = ref
		return nil, nil
	}
	h.start()

	got, err := h.s.Update(context.Background(), updateEntry)
	if err != nil || got.State != StatePROpen {
		t.Fatalf("Update: %s, %v", got.State, err)
	}
	h.wantOpen("")
	if onto != updateOnto {
		t.Errorf("rebased onto %q", onto)
	}
	calls := m.calls()
	if len(calls) != 1 || calls[0].State != StatePushing || calls[0].Detail.Remote != updateRemote {
		t.Errorf("published %+v", calls)
	}
	if len(h.undone()) != 0 {
		t.Errorf("aborted %v", h.undone())
	}
}

func TestF20_UpdateApprovedIsPublished(t *testing.T) {
	h, m := newUpdateRig(t)
	h.conflicting()
	h.start()
	h.toReview()

	if _, err := h.s.approve(context.Background(), h.get(updateEntry), "m1", true); err != nil {
		t.Fatal(err)
	}
	h.waitState(updateEntry, StatePROpen)
	h.wantOpen("")
	if calls := m.calls(); len(calls) != 1 || calls[0].Detail.Remote != updateRemote {
		t.Errorf("published %+v", calls)
	}
	if len(h.undone()) != 0 {
		t.Errorf("aborted %v", h.undone())
	}
}

func TestF20_UpdateRejectedIsUndone(t *testing.T) {
	h, m := newUpdateRig(t)
	h.conflicting()
	h.start()
	h.toReview()

	if _, err := h.s.approve(context.Background(), h.get(updateEntry), "m1", false); err != nil {
		t.Fatal(err)
	}
	h.waitState(updateEntry, StatePROpen)
	h.wantOpen("The resolution was rejected.")
	if !slices.Contains(h.undone(), updateEntry) || len(m.calls()) != 0 {
		t.Errorf("aborted %v, published %d times", h.undone(), len(m.calls()))
	}
}

func TestF20_UpdateThatCannotPublishIsUndone(t *testing.T) {
	h, m := newUpdateRig(t)
	told := &rpc.Error{Code: -32000, DataCode: "conflict", Message: "Someone pushed to this branch."}
	m.publishErr = told
	h.start()

	if _, err := h.s.Update(context.Background(), updateEntry); !errors.Is(err, told) {
		t.Fatalf("Update: %v", err)
	}
	// The undo is done by the time Update returns.
	h.wantOpen(told.Message)
	if !slices.Contains(h.undone(), updateEntry) {
		t.Error("the rebase was not undone")
	}
}

func TestF20_UpdateCancelledInReviewIsUndone(t *testing.T) {
	h, m := newUpdateRig(t)
	h.conflicting()
	h.start()
	h.toReview()

	if err := h.s.cancel(context.Background(), updateEntry); err != nil {
		t.Fatal(err)
	}
	h.wantOpen("")
	if !slices.Contains(h.undone(), updateEntry) || len(m.calls()) != 0 {
		t.Errorf("aborted %v, published %d times", h.undone(), len(m.calls()))
	}
}

func TestF20_UpdateCancelledInTheRebaseIsUndone(t *testing.T) {
	h, m := newUpdateRig(t)
	entered := make(chan struct{}, 1)
	h.s.steps.rebase = func(ctx context.Context, _ Landing, _ string) ([]string, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h.start()

	failed := make(chan error, 1)
	go func() {
		_, err := h.s.Update(context.Background(), updateEntry)
		failed <- err
	}()
	workerReceive(t, entered)
	if err := h.s.cancel(context.Background(), updateEntry); err != nil {
		t.Fatal(err)
	}
	if err := workerReceive(t, failed); !workerIsConflict(err) {
		t.Errorf("Update: %v, want conflict", err)
	}
	h.wantOpen("")
	if !slices.Contains(h.undone(), updateEntry) || len(m.calls()) != 0 {
		t.Errorf("aborted %v, published %d times", h.undone(), len(m.calls()))
	}
}

func TestF20_UpdateCannotBeCancelledDuringThePush(t *testing.T) {
	h, m := newUpdateRig(t)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	m.publishing = func() {
		entered <- struct{}{}
		<-release
	}
	h.start()

	failed := make(chan error, 1)
	go func() {
		_, err := h.s.Update(context.Background(), updateEntry)
		failed <- err
	}()
	workerReceive(t, entered)
	if err := h.s.cancel(context.Background(), updateEntry); !errors.Is(err, errPushing) {
		t.Errorf("cancel: %v", err)
	}
	close(release)
	if err := workerReceive(t, failed); err != nil {
		t.Fatal(err)
	}
	h.wantOpen("")
}

func TestF20_UpdateInterruptedByARestartIsUndone(t *testing.T) {
	for _, state := range busyStates {
		t.Run(state, func(t *testing.T) {
			h, m := newUpdateRig(t)
			h.exec(`UPDATE landings SET state = ?, detail = '{"update":true,"remote":"r","commit":"abc"}'
				WHERE id = ?`, state, updateEntry)
			ctx := context.Background()
			left, err := h.s.interrupted(ctx)
			if err != nil {
				t.Fatal(err)
			}
			h.s.restore(ctx, left)

			h.wantOpen(reasonUpdateStopped)
			if !slices.Contains(h.undone(), updateEntry) || len(m.calls()) != 0 {
				t.Errorf("aborted %v, published %d times", h.undone(), len(m.calls()))
			}
		})
	}
}

func TestF20_UpdateWaitsForNoBusySlot(t *testing.T) {
	h, m := newUpdateRig(t)
	h.start()
	h.put("l_busy", "p1", StateAwaitingReview)

	if _, err := h.s.Update(context.Background(), updateEntry); !errors.Is(err, errUpdateBusy) || !workerIsConflict(err) {
		t.Fatalf("Update: %v", err)
	}
	h.wantOpen("")
	if len(m.calls()) != 0 || len(h.undone()) != 0 {
		t.Error("something ran")
	}
}

func TestF20_UpdateLeavesTheRestartOfOtherEntriesAlone(t *testing.T) {
	h, _ := newUpdateRig(t)
	cases := []struct{ id, mode, state, want string }{
		{"l_pr_rebasing", "pr", StateRebasing, StateQueued},
		{"l_pr_conflict", "pr", StateConflict, StateNeedsAttention},
		{"l_queue_pushing", "queue", StatePushing, StateQueued},
	}
	for _, c := range cases {
		h.project("x" + c.id)
		h.put(c.id, "x"+c.id, c.state)
		h.exec(`UPDATE landings SET mode = ? WHERE id = ?`, c.mode, c.id)
	}
	ctx := context.Background()
	left, err := h.s.interrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.s.restore(ctx, left)

	for _, c := range cases {
		if got := h.get(c.id); got.State != c.want {
			t.Errorf("%s is %s, want %s", c.id, got.State, c.want)
		}
	}
}
