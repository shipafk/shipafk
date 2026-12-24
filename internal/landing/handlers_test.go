package landing

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	handlerProject = "01J0000000000000000000000H"
	handlerMember  = "m1" // the member of every session of the rig, with the role member
)

// handlerSessions are the sessions of the rig.
type handlerSessions struct {
	Sessions
	mu          sync.Mutex
	list        map[string]session.Session
	interrupted []string
}

func (f *handlerSessions) Get(_ context.Context, id string) (session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.list[id]
	if !ok {
		return session.Session{}, &rpc.Error{Code: -32000, DataCode: "not_found", Message: "No session."}
	}
	return v, nil
}

func (f *handlerSessions) Interrupt(_ context.Context, id string) (session.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupted = append(f.interrupted, id)
	return session.StateAwaitingInput, nil
}

// handlerCaller is a device of a member.
type handlerCaller struct {
	member string
	role   rpc.Role
	access bool
}

func (handlerCaller) Pairing() bool                  { return false }
func (c handlerCaller) Role() rpc.Role               { return c.role }
func (handlerCaller) Revoked() bool                  { return false }
func (c handlerCaller) MemberID() string             { return c.member }
func (handlerCaller) DeviceID() string               { return "d" }
func (c handlerCaller) HasProjectAccess(string) bool { return c.access }

var (
	handlerOwn      = handlerCaller{handlerMember, rpc.RoleMember, true}
	handlerPeer     = handlerCaller{"m2", rpc.RoleMember, true}
	handlerAdmin    = handlerCaller{"m3", rpc.RoleAdmin, false}
	handlerOwner    = handlerCaller{"m4", rpc.RoleOwner, false}
	handlerViewer   = handlerCaller{"m5", rpc.RoleViewer, true}
	handlerOutsider = handlerCaller{"m6", rpc.RoleMember, false}
)

type handlerRig struct {
	*checkRig
	router   *rpc.Router
	sessions *handlerSessions
	count    int
}

// newHandlerRig serves the landing methods through the real router, over a real main checkout
// and a clean worktree. No worker runs unless a test starts it.
func newHandlerRig(t *testing.T, features ...string) *handlerRig {
	t.Helper()
	h := &handlerRig{checkRig: newCheckRig(t), sessions: &handlerSessions{list: map[string]session.Session{}}}
	h.s.steps.check = func(context.Context, Landing) (step, error) { return next, nil }
	quiet := slog.New(slog.DiscardHandler)
	h.s.cfg.Features = feature.New(features, quiet)
	h.s.cfg.Sessions = h.sessions
	h.exec(`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`)
	h.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'h', 'h', ?, 'main', 1)`,
		handlerProject, h.main)
	h.router = rpc.NewRouter(quiet)
	h.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: id}, nil
	})
	h.router.SetResolver("session_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: handlerProject, SessionID: id}, nil
	})
	h.s.Register(h.router)
	return h
}

// newSession is a session of the rig's member on the clean worktree.
func (h *handlerRig) newSession() string {
	h.t.Helper()
	h.count++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", h.count)
	h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, branch, created_at, updated_at)
		VALUES (?, ?, ?, 'stub-agent', 's', 'awaiting_input', ?, 1, 'side', 1, 1)`, id, handlerProject, handlerMember, h.tree)
	h.sessions.mu.Lock()
	defer h.sessions.mu.Unlock()
	h.sessions.list[id] = session.Session{ID: id, ProjectID: handlerProject, MemberID: handlerMember, Workdir: h.tree,
		Branch: "side", Isolated: true, State: session.StateAwaitingInput}
	return id
}

// entry makes an entry of a new session in state.
func (h *handlerRig) entry(state string, d Detail) Landing {
	h.t.Helper()
	l := h.insert(handlerProject, h.newSession())
	if state != StateQueued {
		if err := h.s.move(context.Background(), l.ID, StateQueued, state, d); err != nil {
			h.t.Fatal(err)
		}
	}
	return h.get(l.ID)
}

type handlerAnswer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

// call returns the result, or the data code of the refusal.
func (h *handlerRig) call(who handlerCaller, method string, params map[string]any) (json.RawMessage, string) {
	h.t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		h.t.Fatal(err)
	}
	var a handlerAnswer
	if err := json.Unmarshal(h.router.Serve(context.Background(), who, msg), &a); err != nil {
		h.t.Fatal(err)
	}
	if a.Error != nil {
		return nil, a.Error.Data.Code
	}
	return a.Result, ""
}

func (h *handlerRig) refused(who handlerCaller, method string, params map[string]any, want string) {
	h.t.Helper()
	if _, code := h.call(who, method, params); code != want {
		h.t.Errorf("%s as %s: code %q, want %q", method, who.member, code, want)
	}
}

// landing is the one landing of a result.
func (h *handlerRig) landing(who handlerCaller, method string, params map[string]any) wireLanding {
	h.t.Helper()
	raw, code := h.call(who, method, params)
	if code != "" {
		h.t.Fatalf("%s: code %q", method, code)
	}
	var res landingResult
	if err := json.Unmarshal(raw, &res); err != nil {
		h.t.Fatal(err)
	}
	return res.Landing
}

func of(l Landing) map[string]any { return map[string]any{"landing_id": l.ID} }

// The role table of SPEC 4.6: viewers only read, a member lands only their own session, and an
// admin may also stop another member's landing but never answer or land for them.
func TestF19_TheRoleTable(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	callers := []handlerCaller{handlerOwn, handlerPeer, handlerAdmin, handlerOwner, handlerViewer, handlerOutsider}
	const yes, no = "", "permission_denied"
	cases := []struct {
		method string
		want   [6]string
		params func() map[string]any
	}{
		{"landing.enqueue", [6]string{yes, no, no, no, no, no}, func() map[string]any {
			return map[string]any{"session_id": h.newSession()}
		}},
		{"landing.list", [6]string{yes, yes, yes, yes, yes, no}, func() map[string]any {
			return map[string]any{"project_id": handlerProject}
		}},
		{"landing.cancel", [6]string{yes, no, yes, yes, no, no}, func() map[string]any {
			return of(h.entry(StateQueued, Detail{}))
		}},
		{"landing.retry", [6]string{yes, no, no, no, no, no}, func() map[string]any {
			return of(h.entry(StateNeedsAttention, Detail{}))
		}},
		{"landing.resolution.approve", [6]string{yes, no, no, no, no, no}, func() map[string]any {
			p := of(h.entry(StateAwaitingReview, Detail{}))
			p["approve"] = true
			return p
		}},
		{"landing.continue", [6]string{yes, no, no, no, no, no}, func() map[string]any {
			p := of(h.entry(StateNeedsAttention, Detail{Dirty: true, Reason: reasonMainDirty}))
			p["stash"] = true
			return p
		}},
	}
	for _, c := range cases {
		for i, who := range callers {
			h.refused(who, c.method, c.params(), c.want[i])
		}
	}
}

func TestF19_WithTheSwitchOffEveryMethodIsUnavailable(t *testing.T) {
	h := newHandlerRig(t)
	l := h.entry(StateQueued, Detail{})
	for method, params := range map[string]map[string]any{
		"landing.enqueue":            {"session_id": h.newSession()},
		"landing.list":               {"project_id": handlerProject},
		"landing.cancel":             of(l),
		"landing.retry":              of(l),
		"landing.resolution.approve": {"landing_id": l.ID, "approve": true},
		"landing.continue":           {"landing_id": l.ID, "stash": true},
	} {
		h.refused(handlerOwn, method, params, "unavailable")
	}
	if got := h.get(l.ID); got.State != StateQueued {
		t.Errorf("the entry is %s", got.State)
	}
	var n int
	if err := h.db.QueryRow(`SELECT count(*) FROM landings`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d entries, %v", n, err)
	}
}

func TestF19_Enqueue(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	id := h.newSession()
	params := map[string]any{"session_id": id}

	h.write(h.tree, "new.txt", "new\n")
	h.refused(handlerOwn, "landing.enqueue", params, "failed_precondition")
	h.git(h.tree, "add", "new.txt")
	h.git(h.tree, "commit", "-m", "new")

	h.exec(`UPDATE projects SET landing = 'pr' WHERE id = ?`, handlerProject)
	h.refused(handlerOwn, "landing.enqueue", params, "unavailable")
	h.exec(`UPDATE projects SET landing = 'queue' WHERE id = ?`, handlerProject)

	// The project row wins over the project file.
	h.write(h.tree, brand.ProjectFile, `{"landing":"pr"}`)
	h.git(h.tree, "add", brand.ProjectFile)
	h.git(h.tree, "commit", "-m", "file")
	got := h.landing(handlerOwn, "landing.enqueue", params)
	if got.State != StateQueued || got.Mode != "queue" || got.SessionID != id || got.ProjectID != handlerProject ||
		got.Position == nil || *got.Position != 1 || got.PRNumber != nil || got.CreatedAt == 0 || got.UpdatedAt == 0 {
		t.Errorf("enqueued %+v", got)
	}
	h.refused(handlerOwn, "landing.enqueue", params, "conflict")

	other := h.newSession()
	h.sessions.mu.Lock()
	v := h.sessions.list[other]
	v.Isolated, v.Branch = false, ""
	h.sessions.list[other] = v
	h.sessions.mu.Unlock()
	h.refused(handlerOwn, "landing.enqueue", map[string]any{"session_id": other}, "failed_precondition")
}

func TestF19_CancelByState(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	for _, state := range []string{StatePushing, StateLanded} {
		l := h.entry(state, Detail{})
		h.refused(handlerOwn, "landing.cancel", of(l), "failed_precondition")
		if got := h.get(l.ID); got.State != state {
			t.Errorf("a refused cancel left %s as %s", state, got.State)
		}
	}
	for _, state := range []string{StateQueued, StateChecksFailed, StateNeedsAttention, StateRebasing,
		StateConflict, StateResolving, StateAwaitingReview, StateChecking} {
		l := h.entry(state, Detail{})
		got := h.landing(handlerOwn, "landing.cancel", of(l))
		if got.State != StateCancelled || got.Position != nil {
			t.Errorf("%s: cancelled as %s", state, got.State)
		}
		if slices.Contains(h.sessions.interrupted, l.SessionID) != (state == StateResolving) {
			t.Errorf("%s: the agent was interrupted wrongly", state)
		}
		if slices.Contains(h.undone(), l.ID) != busy(state) {
			t.Errorf("%s: abort called is %v", state, !busy(state))
		}
		h.refused(handlerOwn, "landing.cancel", of(l), "failed_precondition")
	}
}

func TestF19_ACancelUndoesWithTheCommitAndThenDropsItAndTheDiff(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	var seen Landing
	h.s.steps.abort = func(ctx context.Context, l Landing) (err error) {
		seen, err = h.s.get(ctx, l.ID)
		return err
	}
	l := h.entry(StateAwaitingReview, Detail{Commit: "abc", Diff: "d", DiffCut: true})
	h.landing(handlerOwn, "landing.cancel", of(l))
	if seen.State != StateAwaitingReview || seen.Detail.Commit != "abc" {
		t.Errorf("abort saw the entry %s with commit %q", seen.State, seen.Detail.Commit)
	}
	if got := h.get(l.ID).Detail; got.Commit != "" || got.Diff != "" || got.DiffCut {
		t.Errorf("%+v", got)
	}
}

func TestF19_Retry(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	h.entry(StateQueued, Detail{})
	for i, state := range []string{StateChecksFailed, StateNeedsAttention, StateCancelled} {
		l := h.entry(state, Detail{Reason: "why"})
		got := h.landing(handlerOwn, "landing.retry", of(l))
		if got.State != StateQueued || got.Position == nil || *got.Position != i+2 || got.Attempts != 1 || got.Detail.Reason != "" {
			t.Errorf("%s: retried as %+v", state, got)
		}
		h.refused(handlerOwn, "landing.retry", of(l), "failed_precondition")
	}
	for _, state := range []string{StateRebasing, StateLanded} {
		h.refused(handlerOwn, "landing.retry", of(h.entry(state, Detail{})), "failed_precondition")
	}
}

func TestF19_RejectingAResolutionNeedsAttention(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	l := h.entry(StateAwaitingReview, Detail{Files: []string{"a.txt"}, Diff: "d"})
	raw, code := h.call(handlerOwn, "landing.resolution.approve", map[string]any{"landing_id": l.ID, "approve": false})
	if code != "" || string(raw) != `{"state":"needs_attention"}` {
		t.Fatalf("answered %s %q", raw, code)
	}
	if got := h.get(l.ID); got.Detail.Diff != "" || got.Detail.Reason == "" {
		t.Errorf("%+v", got.Detail)
	}
	if !slices.Contains(h.undone(), l.ID) {
		t.Error("the rebase was not undone")
	}
	h.refused(handlerOwn, "landing.resolution.approve", map[string]any{"landing_id": l.ID, "approve": true}, "failed_precondition")
}

func TestF19_ListOrderAgeAndCount(t *testing.T) {
	h := newHandlerRig(t, string(feature.Landing))
	now := time.Now()
	put := func(id, state string, position any, at time.Time) {
		t.Helper()
		h.exec(`INSERT INTO landings (id, project_id, session_id, mode, state, position, detail, created_at, updated_at)
			VALUES (?, ?, ?, 'queue', ?, ?, '{}', ?, ?)`,
			id, handlerProject, h.newSession(), state, position, at.UnixMilli(), at.UnixMilli())
	}
	put("stopped", StateNeedsAttention, nil, now)
	put("second", StateQueued, 2, now)
	put("running", StateChecking, nil, now)
	put("first", StateQueued, 1, now)
	put("too-old", StateLanded, nil, now.Add(-31*24*time.Hour))
	for i := range finishedMax + 5 {
		put(fmt.Sprintf("done-%03d", i), StateLanded, nil, now.Add(time.Duration(i-1000)*time.Minute))
	}

	raw, code := h.call(handlerViewer, "landing.list", map[string]any{"project_id": handlerProject})
	if code != "" {
		t.Fatal(code)
	}
	var res struct {
		Landings []wireLanding `json:"landings"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range res.Landings {
		ids = append(ids, l.ID)
	}
	if len(ids) != 4+finishedMax {
		t.Fatalf("%d entries, want %d", len(ids), 4+finishedMax)
	}
	want := []string{"running", "first", "second", "stopped", "done-104", "done-103"}
	if !slices.Equal(ids[:6], want) || ids[len(ids)-1] != "done-005" || slices.Contains(ids, "too-old") {
		t.Errorf("order %v ... %s", ids[:6], ids[len(ids)-1])
	}
}

func TestF19_AListFitsOneFrame(t *testing.T) {
	long := Detail{Reason: "why", LogTail: strings.Repeat("x", 4096)}
	var open, finished []wireLanding
	for range 30 {
		open = append(open, wireLanding{State: StateChecksFailed, Detail: long})
		finished = append(finished, wireLanding{State: StateLanded, Detail: long})
	}
	list, err := fitList(open, finished)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"landings": list})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > listFrame {
		t.Errorf("%d bytes", len(raw))
	}
	if len(list) < len(open) || list[len(open)-1].Detail.Reason != "why" || list[len(open)-1].Detail.LogTail != "" {
		t.Error("an open entry is missing, or one that did not fit kept its long parts")
	}
}
