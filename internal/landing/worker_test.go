package landing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const workerWait = 10 * time.Second

// workerNotes keeps the states that landing.updated announced, by landing.
type workerNotes struct {
	mu     sync.Mutex
	states map[string][]string
}

func (n *workerNotes) Notify(_ context.Context, event string, params any, _ rpc.Audience) {
	u, ok := params.(updated)
	if event != "landing.updated" || !ok {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.states[u.LandingID] = append(n.states[u.LandingID], u.State)
}

func (n *workerNotes) of(id string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.states[id])
}

type workerAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *workerAudit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *workerAudit) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

type workerRig struct {
	t     *testing.T
	s     *Service
	db    *sql.DB
	notes *workerNotes
	audit *workerAudit

	mu       sync.Mutex
	sessions int
	aborted  []string
}

// newWorkerRig returns a service with the project p1 and steps that all succeed. A test
// replaces the ones it needs before the first worker runs.
func newWorkerRig(t *testing.T) *workerRig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &workerRig{t: t, db: db, notes: &workerNotes{states: map[string][]string{}}, audit: &workerAudit{}}
	h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES ('m1', 'Member', 'owner', 1)`)
	h.project("p1")
	h.s, err = New(Config{DB: db, Notifier: h.notes, Audit: h.audit})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.s.Close() })
	ok := func(context.Context, Landing) (step, error) { return next, nil }
	h.s.steps = steps{
		prepare: ok,
		rebase:  func(context.Context, Landing, string) ([]string, error) { return nil, nil },
		resolve: func(context.Context, Landing) (step, error) { return wait, nil },
		check:   ok,
		finish:  ok,
		abort: func(_ context.Context, l Landing) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.aborted = append(h.aborted, l.ID)
			return nil
		},
	}
	return h
}

func (h *workerRig) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.db.ExecContext(context.Background(), query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *workerRig) project(id string) {
	h.t.Helper()
	h.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, ?, ?, 'main', 1)`,
		id, id, id, "/projects/"+id)
}

func (h *workerRig) session(projectID string) string {
	h.t.Helper()
	h.mu.Lock()
	h.sessions++
	id := fmt.Sprintf("s%d", h.sessions)
	h.mu.Unlock()
	h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, 'm1', 'stub-agent', ?, 'ended', '/work', 1, 1, 1)`, id, projectID, id)
	return id
}

func (h *workerRig) insert(projectID, sessionID string) Landing {
	h.t.Helper()
	l, err := h.s.insert(context.Background(), Landing{ProjectID: projectID, SessionID: sessionID, Mode: "queue"})
	if err != nil {
		h.t.Fatal(err)
	}
	return l
}

func (h *workerRig) enqueue(projectID string) Landing {
	h.t.Helper()
	return h.insert(projectID, h.session(projectID))
}

// put writes a row as an earlier run could have left it.
func (h *workerRig) put(id, projectID, state string) {
	h.t.Helper()
	var position any
	if state == StateQueued {
		position = 1
	}
	h.exec(`INSERT INTO landings (id, project_id, session_id, mode, state, position, detail, created_at, updated_at)
		VALUES (?, ?, ?, 'queue', ?, ?, '{"files":["a.txt"]}', 1, 1)`, id, projectID, h.session(projectID), state, position)
}

func (h *workerRig) get(id string) Landing {
	h.t.Helper()
	l, err := h.s.get(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return l
}

func (h *workerRig) start() {
	h.t.Helper()
	if err := h.s.Start(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *workerRig) until(what string, done func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(workerWait); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (h *workerRig) waitState(id, state string) {
	h.t.Helper()
	h.until(id+" to be "+state, func() bool { return h.get(id).State == state })
}

func (h *workerRig) undone() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.aborted)
}

func workerReceive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(workerWait):
		t.Fatal("timed out")
		var zero T
		return zero
	}
}

func workerIsConflict(err error) bool {
	var e *rpc.Error
	return errors.As(err, &e) && e.DataCode == "conflict"
}

func TestF19_1_EntriesLandOneAfterTheOther(t *testing.T) {
	h := newWorkerRig(t)
	var mu sync.Mutex
	var active, most int
	var order, onto []string
	entered, release := make(chan string, 2), make(chan struct{})
	landed := make(chan Landing, 4)
	h.s.steps.prepare = func(_ context.Context, l Landing) (step, error) {
		mu.Lock()
		defer mu.Unlock()
		active++
		most = max(most, active)
		order = append(order, l.ID)
		return next, nil
	}
	h.s.steps.rebase = func(_ context.Context, _ Landing, ref string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		onto = append(onto, ref)
		return nil, nil
	}
	h.s.steps.check = func(_ context.Context, l Landing) (step, error) {
		entered <- l.ID
		<-release
		return next, nil
	}
	h.s.steps.finish = func(context.Context, Landing) (step, error) {
		mu.Lock()
		defer mu.Unlock()
		active--
		return next, nil
	}
	h.s.OnLanded(func(_ context.Context, l Landing) { landed <- l })
	h.start()

	a := h.enqueue("p1")
	workerReceive(t, entered)
	b := h.enqueue("p1")
	if got := h.get(b.ID); got.State != StateQueued || got.Position != 1 {
		t.Fatalf("the second entry is %s at %d while the first is checked", got.State, got.Position)
	}
	close(release)

	first, second := workerReceive(t, landed), workerReceive(t, landed)
	if first.ID != a.ID || second.ID != b.ID {
		t.Fatalf("landed %s then %s, want %s then %s", first.ID, second.ID, a.ID, b.ID)
	}
	mu.Lock()
	if most != 1 || !slices.Equal(order, []string{a.ID, b.ID}) {
		t.Errorf("most at once %d, order %v", most, order)
	}
	if !slices.Equal(onto, []string{"refs/heads/main", "refs/heads/main"}) {
		t.Errorf("rebased onto %v", onto)
	}
	mu.Unlock()
	want := []string{StateQueued, StateRebasing, StateChecking, StatePushing, StateLanded}
	if got := h.notes.of(a.ID); !slices.Equal(got, want) {
		t.Errorf("announced %v, want %v", got, want)
	}
	entries := h.audit.all()
	if len(entries) != 2 {
		t.Fatalf("%d audit entries, want 2", len(entries))
	}
	if e := entries[0]; e.Action != "landing.landed" || e.Target != a.ID || e.MemberID != "m1" {
		t.Errorf("audit entry %+v", e)
	}

	// A landed entry never lands a second time.
	for _, from := range []string{StatePushing, StateLanded} {
		if err := h.s.move(context.Background(), a.ID, from, StateLanded, Detail{}); !workerIsConflict(err) {
			t.Errorf("move from %s: %v, want conflict", from, err)
		}
	}
	if len(h.audit.all()) != 2 || len(landed) != 0 {
		t.Error("an entry landed twice")
	}
}

// F-28: the device kept in a row survives every move, is on the one landing.landed entry and
// is no part of the Detail that clients get. The row gets it as savedCommit sets a commit:
// the served connection it comes from is covered by test/integration.
func TestF28_1_theLandedEntryHasTheKeptDevice(t *testing.T) {
	for _, c := range []struct {
		name, kept, want string
		audit            bool
	}{
		{"kept", "d1", "d1", true},
		{"queued without one", "", "", true},
		{"switch off", "d1", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newWorkerRig(t)
			if c.audit {
				h.s.cfg.Features = feature.New([]string{string(feature.Audit)}, nil)
			}
			ctx := context.Background()
			l := h.enqueue("p1")
			if c.kept != "" {
				h.exec(`UPDATE landings SET detail = json_set(detail, '$.device', ?) WHERE id = ?`, c.kept, l.ID)
			}
			from := StateQueued
			for _, to := range []string{StateRebasing, StateChecksFailed, StateQueued, StateChecking, StatePROpen,
				StateCancelled, StateQueued, StatePushing, StateLanded} {
				if err := h.s.move(ctx, l.ID, from, to, Detail{}); err != nil {
					t.Fatalf("%s to %s: %v", from, to, err)
				}
				from = to
				var kept string
				if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(detail, '$.device'), '')
					FROM landings WHERE id = ?`, l.ID).Scan(&kept); err != nil {
					t.Fatal(err)
				}
				if kept != c.kept {
					t.Fatalf("%s: the row keeps %q, want %q", to, kept, c.kept)
				}
				sent, err := json.Marshal(h.get(l.ID).Detail)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(sent), "device") || (c.kept != "" && strings.Contains(string(sent), c.kept)) {
					t.Fatalf("%s: the detail holds the device: %s", to, sent)
				}
			}
			got := h.audit.all()
			if len(got) != 1 || got[0].Action != "landing.landed" || got[0].Target != l.ID ||
				got[0].MemberID != "m1" || got[0].DeviceID != c.want {
				t.Errorf("entries %+v, want one with device %q", got, c.want)
			}
		})
	}
}

func TestF19_RestartEndsEveryStateAsWritten(t *testing.T) {
	h := newWorkerRig(t)
	cases := []struct {
		state, want, reason string
		position            int
		abort               bool
	}{
		{StateQueued, StateQueued, "", 1, false},
		{StateRebasing, StateQueued, "", 1, true},
		{StateChecking, StateQueued, "", 1, true},
		{StatePushing, StateQueued, "", 1, true},
		{StateConflict, StateNeedsAttention, reasonRestarted, 0, true},
		{StateResolving, StateNeedsAttention, reasonRestarted, 0, true},
		{StateAwaitingReview, StateNeedsAttention, reasonRestarted, 0, true},
	}
	for _, c := range cases {
		h.project("x" + c.state)
		h.put("l_"+c.state, "x"+c.state, c.state)
	}
	// An entry that was waiting behind the interrupted one stays behind it.
	h.put("l_behind", "x"+StateRebasing, StateQueued)

	ctx := context.Background()
	left, err := h.s.interrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.s.restore(ctx, left)

	for _, c := range cases {
		id := "l_" + c.state
		got := h.get(id)
		if got.State != c.want || got.Detail.Reason != c.reason || got.Position != c.position {
			t.Errorf("%s: %s at %d with %q, want %s at %d with %q",
				c.state, got.State, got.Position, got.Detail.Reason, c.want, c.position, c.reason)
		}
		if slices.Contains(h.undone(), id) != c.abort {
			t.Errorf("%s: abort called is %v, want %v", c.state, !c.abort, c.abort)
		}
	}
	if got := h.get("l_behind"); got.State != StateQueued || got.Position != 2 {
		t.Errorf("the entry behind is %s at %d, want queued at 2", got.State, got.Position)
	}
}

// workerAbort is an abort that fails until works is set.
type workerAbort struct {
	works atomic.Bool
	tries atomic.Int32
	mu    sync.Mutex
	seen  []Landing // the row at each call
}

func (a *workerAbort) rows() []Landing {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// flakyAbort replaces the abort step and makes the worker try again soon. It is called before
// the first worker runs.
func (h *workerRig) flakyAbort() *workerAbort {
	a := &workerAbort{}
	h.s.undoEvery = 5 * time.Millisecond
	h.s.steps.abort = func(_ context.Context, l Landing) error {
		row, err := h.s.get(context.Background(), l.ID)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.seen = append(a.seen, row)
		a.mu.Unlock()
		a.tries.Add(1)
		if !a.works.Load() {
			return errors.New("no")
		}
		return nil
	}
	return a
}

// savedCommit gives an entry the commit that Rebase would have saved.
func (h *workerRig) savedCommit(id string) {
	h.t.Helper()
	h.exec(`UPDATE landings SET detail = json_set(detail, '$.commit', 'abc') WHERE id = ?`, id)
}

// wantKeptThenMoved checks that the entry stays in from, with its commit, while the abort
// fails and is tried again, and that it gets to to once the abort works.
func (h *workerRig) wantKeptThenMoved(a *workerAbort, id, from, to string) Landing {
	h.t.Helper()
	h.until("another try", func() bool { return a.tries.Load() >= 3 })
	if got := h.get(id); got.State != from || got.Detail.Commit != "abc" {
		h.t.Fatalf("while the abort fails the entry is %s with commit %q, want %s", got.State, got.Detail.Commit, from)
	}
	a.works.Store(true)
	h.waitState(id, to)
	got := h.get(id)
	if got.Detail.Commit != "" {
		h.t.Errorf("the commit %q was kept in %s", got.Detail.Commit, to)
	}
	return got
}

func TestF19_RestartWithFailedAbortKeepsTheEntryAndTriesAgain(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	h.put("l1", "p1", StateResolving)
	h.savedCommit("l1")
	h.put("l_behind", "p1", StateQueued)
	// Neither another entry of the restart nor another project waits for it.
	h.project("p2")
	h.put("l_other", "p2", StateQueued)
	h.start()

	h.waitState("l_other", StateLanded)
	if got := h.get("l_behind"); got.State != StateQueued {
		t.Errorf("the entry behind is %s while the slot is held", got.State)
	}
	got := h.wantKeptThenMoved(undo, "l1", StateResolving, StateNeedsAttention)
	if got.Detail.Reason != reasonRestarted {
		t.Errorf("reason %q", got.Detail.Reason)
	}
	h.waitState("l_behind", StateLanded)
}

func TestF19_AFailedAbortInGiveUpKeepsTheEntryAndTriesAgain(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	h.start()
	h.put("l1", "p1", StateResolving)
	h.savedCommit("l1")

	res, err := h.s.giveUp(context.Background(), h.get("l1"), "why")
	if err != nil || res != stop {
		t.Fatalf("giveUp: %v, %v", res, err)
	}
	if got := h.wantKeptThenMoved(undo, "l1", StateResolving, StateNeedsAttention); got.Detail.Reason != "why" {
		t.Errorf("reason %q", got.Detail.Reason)
	}
}

func TestF19_AFailedAbortInHaltKeepsTheEntryAndTriesAgain(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	h.start()
	h.put("l1", "p1", StatePushing)
	h.savedCommit("l1")

	res, err := h.s.halt(context.Background(), h.get("l1"), Detail{Reason: "why"})
	if err != nil || res != stop {
		t.Fatalf("halt: %v, %v", res, err)
	}
	if got := h.wantKeptThenMoved(undo, "l1", StatePushing, StateNeedsAttention); got.Detail.Reason != "why" {
		t.Errorf("reason %q", got.Detail.Reason)
	}
}

// A pending undo is no failure of a step: its target and its reason stay.
func TestF19_APendingUndoKeepsItsReason(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	first := h.session("p1")
	told := &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The worktree is not clean."}
	h.s.steps.rebase = func(ctx context.Context, l Landing, _ string) ([]string, error) {
		if l.SessionID != first {
			return nil, nil
		}
		if _, err := h.db.ExecContext(ctx, `UPDATE landings SET detail = json_set(detail, '$.commit', 'abc') WHERE id = ?`,
			l.ID); err != nil {
			return nil, err
		}
		return nil, told
	}
	a, b := h.insert("p1", first), h.enqueue("p1")
	h.start()

	if got := h.wantKeptThenMoved(undo, a.ID, StateRebasing, StateNeedsAttention); got.Detail.Reason != told.Message {
		t.Errorf("reason %q", got.Detail.Reason)
	}
	h.waitState(b.ID, StateLanded)
}

func TestF19_ACancelWhoseAbortFailsEndsInCancelledLater(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("an undo was pending: %t", pending), func(t *testing.T) {
			h := newWorkerRig(t)
			undo := h.flakyAbort()
			h.start()
			h.put("l1", "p1", StateResolving)
			h.savedCommit("l1")
			ctx := context.Background()
			if pending { // towards needs_attention, which the cancel changes
				if _, err := h.s.giveUp(ctx, h.get("l1"), "why"); err != nil {
					t.Fatal(err)
				}
			}

			if err := h.s.cancel(ctx, "l1"); err == nil {
				t.Fatal("the cancel did not return the error of the abort")
			}
			h.wantKeptThenMoved(undo, "l1", StateResolving, StateCancelled)
		})
	}
}

func TestF19_CloseEndsAPendingUndo(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	h.s.undoEvery = time.Hour
	h.start()
	h.put("l1", "p1", StatePushing)
	h.savedCommit("l1")
	if _, err := h.s.halt(context.Background(), h.get("l1"), Detail{Reason: "why"}); err != nil {
		t.Fatal(err)
	}

	closed := make(chan error, 1)
	go func() { closed <- h.s.Close() }()
	if err := workerReceive(t, closed); err != nil {
		t.Fatal(err)
	}
	if got := h.get("l1"); got.State != StatePushing || got.Detail.Commit != "abc" || undo.tries.Load() != 1 {
		t.Errorf("%s with commit %q after %d tries", got.State, got.Detail.Commit, undo.tries.Load())
	}
}

func TestF19_TheSavedCommitStaysOnlyWhileTheEntryHoldsTheSlot(t *testing.T) {
	h := newWorkerRig(t)
	ctx := context.Background()
	move := func(id, from, to string, d Detail) Detail {
		t.Helper()
		if err := h.s.move(ctx, id, from, to, d); err != nil {
			t.Fatal(err)
		}
		return h.get(id).Detail
	}

	l := h.enqueue("p1")
	from := StateQueued
	for _, to := range []string{StateRebasing, StateConflict, StateResolving, StateAwaitingReview, StateChecking, StatePushing} {
		d := Detail{Diff: "d", DiffCut: true}
		if to == StateRebasing {
			d.Commit = "abc"
		}
		got := move(l.ID, from, to, d)
		if got.Commit != "abc" {
			t.Errorf("%s: commit %q", to, got.Commit)
		}
		if review := to == StateAwaitingReview; (got.Diff == "d") != review || got.DiffCut != review {
			t.Errorf("%s: diff %q, cut %t", to, got.Diff, got.DiffCut)
		}
		from = to
	}
	move(l.ID, from, StateNeedsAttention, Detail{})

	for _, to := range []string{StateQueued, StateChecksFailed, StateNeedsAttention, StatePROpen, StateLanded, StateCancelled} {
		h.project("x" + to)
		l := h.enqueue("x" + to)
		move(l.ID, StateQueued, StateChecking, Detail{Commit: "abc"})
		if got := move(l.ID, StateChecking, to, Detail{Commit: "abc", Diff: "d"}); got.Commit != "" || got.Diff != "" {
			t.Errorf("%s: commit %q, diff %q", to, got.Commit, got.Diff)
		}
	}
	if got := h.get(l.ID).Detail.Commit; got != "" {
		t.Errorf("needs_attention after the walk kept %q", got)
	}
}

func TestF19_StartTakesUpTheQueue(t *testing.T) {
	h := newWorkerRig(t)
	landed := make(chan Landing, 2)
	h.s.OnLanded(func(_ context.Context, l Landing) { landed <- l })
	h.put("l_waiting", "p1", StateQueued)
	h.put("l_running", "p1", StateRebasing)
	h.start()

	if first, second := workerReceive(t, landed), workerReceive(t, landed); first.ID != "l_running" || second.ID != "l_waiting" {
		t.Errorf("landed %s then %s", first.ID, second.ID)
	}
}

func TestF19_PositionsStayInOrderAfterACancel(t *testing.T) {
	h := newWorkerRig(t)
	ctx := context.Background()
	var all []Landing
	for i := range 4 {
		l := h.enqueue("p1")
		if l.Position != i+1 {
			t.Fatalf("entry %d is at %d", i+1, l.Position)
		}
		all = append(all, l)
	}
	positions := func() []int {
		var p []int
		for _, l := range all {
			p = append(p, h.get(l.ID).Position)
		}
		return p
	}

	if err := h.s.move(ctx, all[1].ID, StateQueued, StateCancelled, Detail{}); err != nil {
		t.Fatal(err)
	}
	if got := positions(); !slices.Equal(got, []int{1, 0, 2, 3}) {
		t.Fatalf("positions %v after a cancel", got)
	}
	if err := h.s.move(ctx, all[1].ID, StateQueued, StateCancelled, Detail{}); !workerIsConflict(err) {
		t.Errorf("a second cancel: %v, want conflict", err)
	}
	if err := h.s.move(ctx, all[1].ID, StateCancelled, StateQueued, Detail{}); err != nil {
		t.Fatal(err)
	}
	if got := positions(); !slices.Equal(got, []int{1, 4, 2, 3}) {
		t.Fatalf("positions %v after a retry", got)
	}

	// Stopped by its checks, an entry is still the session's one unfinished entry.
	if err := h.s.move(ctx, all[0].ID, StateQueued, StateChecksFailed, Detail{}); err != nil {
		t.Fatal(err)
	}
	for _, l := range all[:2] {
		_, err := h.s.insert(ctx, Landing{ProjectID: "p1", SessionID: l.SessionID, Mode: "queue"})
		if !workerIsConflict(err) {
			t.Errorf("a second entry for a session: %v, want conflict", err)
		}
	}
	if err := h.s.moveFirst(ctx, all[0].ID, StateChecksFailed, Detail{}); err != nil {
		t.Fatal(err)
	}
	if got := positions(); !slices.Equal(got, []int{1, 4, 2, 3}) {
		t.Fatalf("positions %v after a return to the front", got)
	}

	// A cancelled entry does not come back beside a newer one of its session.
	if err := h.s.move(ctx, all[2].ID, StateQueued, StateCancelled, Detail{}); err != nil {
		t.Fatal(err)
	}
	h.insert("p1", all[2].SessionID)
	if err := h.s.move(ctx, all[2].ID, StateCancelled, StateQueued, Detail{}); !workerIsConflict(err) {
		t.Errorf("retry beside a newer entry: %v, want conflict", err)
	}
	if got := h.get(all[2].ID); got.State != StateCancelled || got.Position != 0 {
		t.Errorf("the refused retry left %s at %d", got.State, got.Position)
	}
}

func TestF19_TwoWorkersCannotBothMoveAnEntry(t *testing.T) {
	h := newWorkerRig(t)
	ctx := context.Background()
	var mu sync.Mutex
	var calls []string
	release := make(chan struct{})
	h.s.steps.prepare = func(_ context.Context, l Landing) (step, error) {
		mu.Lock()
		calls = append(calls, l.ID)
		mu.Unlock()
		<-release
		return next, nil
	}
	// Without Start no worker of the service's own runs.
	a, b := h.enqueue("p1"), h.enqueue("p1")

	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			h.s.run(ctx, "p1")
			done <- struct{}{}
		}()
	}
	workerReceive(t, done) // the worker that found the slot taken
	h.until("the first step", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) > 0
	})
	if got := h.get(b.ID); got.State != StateQueued {
		t.Errorf("the second entry is %s", got.State)
	}
	err := h.s.transition(ctx, b.ID, StateQueued, StateRebasing, Detail{}, placement{onlyIfFree: true})
	if !workerIsConflict(err) {
		t.Errorf("taking a second entry: %v, want conflict", err)
	}
	close(release)
	workerReceive(t, done)

	if !slices.Equal(calls, []string{a.ID, b.ID}) {
		t.Errorf("steps ran for %v", calls)
	}

	c := h.enqueue("p1")
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- h.s.move(ctx, c.ID, StateQueued, StateCancelled, Detail{}) }()
	}
	first, second := workerReceive(t, results), workerReceive(t, results)
	if (first == nil) == (second == nil) || (!workerIsConflict(first) && !workerIsConflict(second)) {
		t.Errorf("two moves of one entry: %v and %v", first, second)
	}
}

func TestF19_AConflictKeepsTheSlotUntilItIsApproved(t *testing.T) {
	h := newWorkerRig(t)
	ctx := context.Background()
	conflicting := h.session("p1")
	h.s.steps.rebase = func(_ context.Context, l Landing, _ string) ([]string, error) {
		if l.SessionID == conflicting {
			return []string{"a.txt"}, nil
		}
		return nil, nil
	}
	h.s.steps.resolve = func(ctx context.Context, l Landing) (step, error) {
		if err := h.s.move(ctx, l.ID, StateConflict, StateResolving, l.Detail); err != nil {
			return stop, err
		}
		return wait, h.s.move(ctx, l.ID, StateResolving, StateAwaitingReview, l.Detail)
	}
	h.start()
	a := h.insert("p1", conflicting)
	b := h.enqueue("p1")
	h.waitState(a.ID, StateAwaitingReview)
	if got := h.get(b.ID); got.State != StateQueued {
		t.Fatalf("the second entry is %s while a rebase is in progress", got.State)
	}

	if err := h.s.move(ctx, a.ID, StateAwaitingReview, StateChecking, h.get(a.ID).Detail); err != nil {
		t.Fatal(err)
	}
	h.waitState(a.ID, StateLanded)
	h.waitState(b.ID, StateLanded)
	want := []string{StateQueued, StateRebasing, StateConflict, StateResolving, StateAwaitingReview,
		StateChecking, StatePushing, StateLanded}
	if got := h.notes.of(a.ID); !slices.Equal(got, want) {
		t.Errorf("announced %v, want %v", got, want)
	}
	if got := h.get(a.ID).Detail.Files; !slices.Equal(got, []string{"a.txt"}) {
		t.Errorf("files %v", got)
	}
}

func TestF19_AStoppedEntryFreesTheSlot(t *testing.T) {
	told := &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The worktree is not clean."}
	cases := []struct {
		name, want, reason string
		abort              bool
		set                func(h *workerRig, first string)
	}{
		{"checks fail", StateChecksFailed, "", false, func(h *workerRig, first string) {
			h.s.steps.check = func(ctx context.Context, l Landing) (step, error) {
				if l.SessionID != first {
					return next, nil
				}
				return stop, h.s.move(ctx, l.ID, StateChecking, StateChecksFailed, l.Detail)
			}
		}},
		{"a step refuses", StateNeedsAttention, told.Message, true, func(h *workerRig, first string) {
			h.s.steps.rebase = func(_ context.Context, l Landing, _ string) ([]string, error) {
				if l.SessionID != first {
					return nil, nil
				}
				return nil, told
			}
		}},
		{"a step fails", StateNeedsAttention, reasonStepFailed, true, func(h *workerRig, first string) {
			h.s.steps.finish = func(_ context.Context, l Landing) (step, error) {
				if l.SessionID != first {
					return next, nil
				}
				return stop, errors.New("broken")
			}
		}},
		{"a step stops without a state", StateNeedsAttention, reasonStepFailed, true, func(h *workerRig, first string) {
			h.s.steps.prepare = func(_ context.Context, l Landing) (step, error) {
				if l.SessionID != first {
					return next, nil
				}
				return stop, nil
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newWorkerRig(t)
			first := h.session("p1")
			c.set(h, first)
			a, b := h.insert("p1", first), h.enqueue("p1")
			h.start()

			h.waitState(b.ID, StateLanded)
			got := h.get(a.ID)
			if got.State != c.want || got.Detail.Reason != c.reason {
				t.Errorf("%s with %q, want %s with %q", got.State, got.Detail.Reason, c.want, c.reason)
			}
			if slices.Contains(h.undone(), a.ID) != c.abort {
				t.Errorf("abort called is %v, want %v", !c.abort, c.abort)
			}
		})
	}
}

func TestF19_CancelStopsTheStepAndUndoesTheRebase(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	undo.works.Store(true)
	var returned atomic.Bool
	abort := h.s.steps.abort
	h.s.steps.abort = func(ctx context.Context, l Landing) error {
		if !returned.Load() {
			t.Error("abort ran beside the step")
		}
		return abort(ctx, l)
	}
	first := h.session("p1")
	entered := make(chan struct{}, 1)
	h.s.steps.check = func(ctx context.Context, l Landing) (step, error) {
		if l.SessionID != first {
			return next, nil
		}
		entered <- struct{}{}
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		returned.Store(true)
		return stop, ctx.Err()
	}
	h.start()
	a, b := h.insert("p1", first), h.enqueue("p1")
	workerReceive(t, entered)

	if err := h.s.cancel(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	h.waitState(b.ID, StateLanded)
	if got := h.get(a.ID); got.State != StateCancelled {
		t.Errorf("the cancelled entry is %s", got.State)
	}
	if rows := undo.rows(); len(rows) != 1 || rows[0].ID != a.ID || rows[0].State != StateChecking {
		t.Errorf("abort saw %+v, want the entry once, before it was cancelled", rows)
	}
}

func TestF19_CancelOfAWaitingEntryUndoesTheRebase(t *testing.T) {
	h := newWorkerRig(t)
	undo := h.flakyAbort()
	undo.works.Store(true)
	first := h.session("p1")
	h.s.steps.rebase = func(_ context.Context, l Landing, _ string) ([]string, error) {
		if l.SessionID == first {
			return []string{"a.txt"}, nil
		}
		return nil, nil
	}
	h.start()
	a, b := h.insert("p1", first), h.enqueue("p1")
	// The resolve step of the rig waits and leaves the entry in conflict.
	h.waitState(a.ID, StateConflict)

	if err := h.s.cancel(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if rows := undo.rows(); len(rows) != 1 || rows[0].ID != a.ID || rows[0].State != StateConflict {
		t.Errorf("abort saw %+v, want the entry once, before it was cancelled", rows)
	}
	h.waitState(b.ID, StateLanded)
	if got := h.get(a.ID); got.State != StateCancelled {
		t.Errorf("the cancelled entry is %s", got.State)
	}
}

func TestF19_ARejectedPushStartsAgain(t *testing.T) {
	for _, back := range []string{StateQueued, StateRebasing} {
		t.Run(back, func(t *testing.T) {
			h := newWorkerRig(t)
			var mu sync.Mutex
			var prepared, pushed int
			h.s.steps.prepare = func(context.Context, Landing) (step, error) {
				mu.Lock()
				defer mu.Unlock()
				prepared++
				return next, nil
			}
			h.s.steps.finish = func(ctx context.Context, l Landing) (step, error) {
				mu.Lock()
				pushed++
				again := pushed == 1
				mu.Unlock()
				if !again {
					return next, nil
				}
				return stop, h.s.move(ctx, l.ID, StatePushing, back, l.Detail)
			}
			h.start()
			a := h.enqueue("p1")

			h.waitState(a.ID, StateLanded)
			mu.Lock()
			defer mu.Unlock()
			if prepared != 2 || pushed != 2 {
				t.Errorf("prepared %d times, pushed %d times", prepared, pushed)
			}
		})
	}
}

func TestF19_CloseLeavesARunningEntryForTheNextStart(t *testing.T) {
	h := newWorkerRig(t)
	entered := make(chan struct{}, 1)
	h.s.steps.check = func(ctx context.Context, _ Landing) (step, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return stop, ctx.Err()
	}
	h.start()
	a := h.enqueue("p1")
	workerReceive(t, entered)

	if err := h.s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.get(a.ID); got.State != StateChecking {
		t.Errorf("the entry is %s after Close", got.State)
	}
	if len(h.undone()) != 0 {
		t.Errorf("aborted %v", h.undone())
	}
}
