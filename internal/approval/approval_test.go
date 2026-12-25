package approval_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/approval"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	ownMember   = "01J0000000000000000000000A"
	ownerMember = "01J0000000000000000000000B"
	adminMember = "01J0000000000000000000000C"
	peerMember  = "01J0000000000000000000000D"
	projectID   = "01J0000000000000000000000P"

	sessionID    = "550e8400-e29b-41d4-a716-446655440000"
	otherSession = "550e8400-e29b-41d4-a716-446655440001"

	commandText = "echo command-sentinel-7431"
)

var testStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type caller struct {
	member, device string
	role           rpc.Role
}

func (c caller) Pairing() bool                  { return false }
func (c caller) Role() rpc.Role                 { return c.role }
func (c caller) Revoked() bool                  { return false }
func (c caller) MemberID() string               { return c.member }
func (c caller) DeviceID() string               { return c.device }
func (c caller) HasProjectAccess(p string) bool { return p == projectID }

var callers = map[string]caller{
	"own":   {ownMember, "01J0000000000000000000000E", rpc.RoleMember},
	"owner": {ownerMember, "01J0000000000000000000000F", rpc.RoleOwner},
	"admin": {adminMember, "01J0000000000000000000000G", rpc.RoleAdmin},
	"peer":  {peerMember, "01J0000000000000000000000H", rpc.RoleMember},
}

type note struct {
	event  string
	params []byte
	to     rpc.Audience
}

type notes struct {
	mu   sync.Mutex
	list []note
	sent chan note
}

func (n *notes) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	b, err := json.Marshal(params)
	if err != nil {
		b = nil
	}
	v := note{event, b, to}
	n.mu.Lock()
	n.list = append(n.list, v)
	n.mu.Unlock()
	select {
	case n.sent <- v:
	default:
	}
}

func (n *notes) of(event string) []note {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []note
	for _, v := range n.list {
		if v.event == event {
			out = append(out, v)
		}
	}
	return out
}

// recorder is the audit log with a fault that can be switched on.
type recorder struct {
	*audit.Log
	mu   sync.Mutex
	fail bool
}

func (r *recorder) setFail(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = v
}

func (r *recorder) RecordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return fmt.Errorf("audit is down")
	}
	return r.Log.RecordTx(ctx, tx, e)
}

// plainRecorder cannot write inside a transaction.
type plainRecorder struct{}

func (plainRecorder) Record(context.Context, audit.Entry) error { return nil }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t      *testing.T
	db     *sql.DB
	clk    *clock.Fake
	notes  *notes
	audit  *recorder
	logs   *syncBuffer
	svc    *approval.Service
	router *rpc.Router
	seq    int64
}

func newHarness(t *testing.T, mods ...func(*approval.Config)) *harness {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "approval.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clk := clock.NewFake(testStart)
	h := &harness{t: t, db: db, clk: clk, notes: &notes{sent: make(chan note, 100)}, logs: &syncBuffer{},
		audit: &recorder{Log: audit.New(db, clk)}}

	for name, c := range callers {
		role := map[string]string{"own": "member", "owner": "owner", "admin": "admin", "peer": "member"}[name]
		h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, 1)`, c.member, name, role)
		h.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
			VALUES (?, ?, ?, 'ios', ?, x'00', x'00', 1)`, c.device, c.member, name+" phone",
			bytes.Repeat([]byte{c.device[len(c.device)-1]}, 32))
	}
	h.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', '/p', 'main', 1)`, projectID)
	for i, s := range []string{sessionID, otherSession} {
		h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
			VALUES (?, ?, ?, 'stub-agent', ?, 'awaiting_approval', '/p', 1, 1, 1)`, s, projectID, ownMember, fmt.Sprint("s", i))
	}

	logger := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := approval.Config{DB: db, Clock: clk, Logger: logger, Notifier: h.notes, Audit: h.audit,
		Features: feature.New([]string{string(feature.Sessions)}, logger)}
	for _, mod := range mods {
		mod(&cfg)
	}
	if h.svc, err = approval.New(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.svc.Close() })
	h.router = rpc.NewRouter(logger)
	h.svc.Register(h.router)
	return h
}

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) state(approvalID string) string {
	h.t.Helper()
	var st string
	if err := h.db.QueryRow(`SELECT state FROM approvals WHERE id = ?`, approvalID).Scan(&st); err != nil {
		h.t.Fatal(err)
	}
	return st
}

func approvalID(n int) string { return "01J" + strings.Repeat("0", 21) + fmt.Sprintf("%02d", n) }

// request stores the approval_requested event of a new request, as the intake does, and
// returns the request and the stored payload.
func (h *harness) request(sess, tool string, mods ...func(payload map[string]any)) (agent.ApprovalRequest, string) {
	h.t.Helper()
	h.seq++
	req := agent.ApprovalRequest{
		Tool: tool, Input: json.RawMessage(`{"command":"` + commandText + `"}`), ID: approvalID(int(h.seq)), Seq: h.seq,
		// The agent's second entry was left out, so the numbers have a gap.
		Suggestions: []agent.Suggestion{
			{Label: "first", Index: 0, Raw: json.RawMessage(`{"raw":"raw-sentinel-9"}`)},
			{Label: "third", Index: 2, Raw: json.RawMessage(`{"raw":"raw-sentinel-9"}`)},
		},
	}
	payload := map[string]any{
		"approval_id": req.ID, "session_id": sess, "tool": tool, "input": map[string]any{"command": commandText},
		"suggestions": []map[string]any{{"label": "first", "index": 0}, {"label": "third", "index": 2}}, "cwd": "/p",
	}
	for _, mod := range mods {
		mod(payload)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO session_events (session_id, seq, ts, kind, payload) VALUES (?, ?, 1, 'approval_requested', ?)`,
		sess, req.Seq, string(b))
	return req, string(b)
}

type outcome struct {
	d   agent.Decision
	err error
}

func (h *harness) start(ctx context.Context, sess string, req agent.ApprovalRequest) <-chan outcome {
	out := make(chan outcome, 1)
	go func() {
		d, err := h.svc.Ask(ctx, session.Session{ID: sess, ProjectID: projectID, MemberID: ownMember}, req)
		out <- outcome{d, err}
	}()
	return out
}

// pending asks and returns once the request is announced.
func (h *harness) pending(ctx context.Context, sess, tool string) (agent.ApprovalRequest, <-chan outcome) {
	h.t.Helper()
	req, _ := h.request(sess, tool)
	out := h.start(ctx, sess, req)
	h.announced()
	return req, out
}

func (h *harness) announced() note {
	h.t.Helper()
	for {
		select {
		case v := <-h.notes.sent:
			if v.event == "approval.requested" {
				return v
			}
		case <-time.After(5 * time.Second):
			h.t.Fatal("no approval.requested")
		}
	}
}

func (h *harness) released(out <-chan outcome) outcome {
	h.t.Helper()
	select {
	case o := <-out:
		return o
	case <-time.After(5 * time.Second):
		h.t.Fatal("Ask did not return")
		return outcome{}
	}
}

func (h *harness) stillWaiting(out <-chan outcome) {
	h.t.Helper()
	select {
	case o := <-out:
		h.t.Fatalf("Ask returned %q, want it to wait", o.d.Behavior)
	case <-time.After(50 * time.Millisecond):
	}
}

type answer struct {
	Result struct {
		State string `json:"state"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a answer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// send calls approval.decide. It is safe from any goroutine.
func (h *harness) send(who string, params map[string]any) answer {
	var a answer
	raw, err := json.Marshal(params)
	if err != nil {
		h.t.Error(err)
		return a
	}
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"approval.decide","params":%s}`, raw)
	if err := json.Unmarshal(h.router.Serve(context.Background(), callers[who], []byte(msg)), &a); err != nil {
		h.t.Error(err)
	}
	return a
}

func params(approvalID, decision string, more ...any) map[string]any {
	p := map[string]any{"approval_id": approvalID, "decision": decision}
	for i := 0; i+1 < len(more); i += 2 {
		p[more[i].(string)] = more[i+1]
	}
	return p
}

func (h *harness) decided(p map[string]any, state string) {
	h.t.Helper()
	a := h.send("own", p)
	if a.Error != nil || a.Result.State != state {
		h.t.Fatalf("decide: code %q, state %q, want state %q", a.code(), a.Result.State, state)
	}
}

func (h *harness) refused(who string, p map[string]any, code string) {
	h.t.Helper()
	if got := h.send(who, p).code(); got != code {
		h.t.Errorf("decide as %s: code %q, want %q", who, got, code)
	}
}

func (h *harness) resolved(approvalID, state string, byDevice any) {
	h.t.Helper()
	list := h.notes.of("approval.resolved")
	if len(list) != 1 {
		h.t.Fatalf("%d approval.resolved, want 1", len(list))
	}
	var got map[string]any
	if err := json.Unmarshal(list[0].params, &got); err != nil {
		h.t.Fatal(err)
	}
	want := map[string]any{"approval_id": approvalID, "state": state, "by_device": byDevice}
	if !reflect.DeepEqual(got, want) {
		h.t.Errorf("approval.resolved = %v, want %v", got, want)
	}
	if list[0].to != (rpc.Audience{Kind: rpc.AudienceProject, ProjectID: projectID}) {
		h.t.Errorf("approval.resolved went to %+v", list[0].to)
	}
}

func TestF15_1_allowReleasesTheWaiter(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.stillWaiting(out)

	begun := time.Now()
	h.decided(params(req.ID, "allow"), "allowed")
	o := h.released(out)
	if took := time.Since(begun); took >= 100*time.Millisecond {
		t.Errorf("the waiter was released after %v", took)
	}
	if o.err != nil || !reflect.DeepEqual(o.d, agent.Decision{Behavior: "allow"}) {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if st := h.state(req.ID); st != "allowed" {
		t.Errorf("state = %s", st)
	}
	if n := h.count(`SELECT count(*) FROM approvals WHERE id = ? AND decision = 'allow' AND decided_by = ? AND decided_at IS NOT NULL`,
		req.ID, callers["own"].device); n != 1 {
		t.Error("the decision is not stored with its device")
	}
	h.resolved(req.ID, "allowed", "own phone")
}

func TestF15_editedInputOnlyForBash(t *testing.T) {
	h := newHarness(t)
	bash, bashOut := h.pending(context.Background(), sessionID, "Bash")
	h.decided(params(bash.ID, "allow", "input", map[string]any{"command": "ls"}), "allowed")
	if o := h.released(bashOut); string(o.d.UpdatedInput) != `{"command":"ls"}` {
		t.Error("the edited input was not passed on")
	}

	edit, editOut := h.pending(context.Background(), sessionID, "Edit")
	h.refused("own", params(edit.ID, "allow", "input", map[string]any{"file_path": "x"}), "invalid_argument")
	h.stillWaiting(editOut)
	if st := h.state(edit.ID); st != "pending" {
		t.Errorf("state = %s", st)
	}
}

// asked asks two questions: one color, and any number of sizes.
func (h *harness) asked() (agent.ApprovalRequest, <-chan outcome) {
	h.t.Helper()
	req, _ := h.request(sessionID, "Ask")
	req.Questions = []agent.Question{
		{Text: "Which color?", Options: []string{"Amber", "Teal"}},
		{Text: "Which sizes?", Options: []string{"S", "M", "L"}, Multiple: true},
	}
	out := h.start(context.Background(), sessionID, req)
	h.announced()
	return req, out
}

func picks(options ...int) map[string]any {
	return map[string]any{"options": append([]int{}, options...)}
}

func answers(list ...map[string]any) map[string]any { return map[string]any{"answers": list} }

func TestF15_answersReachTheAgent(t *testing.T) {
	h := newHarness(t)
	for _, tt := range []struct {
		name  string
		input map[string]any
		want  []agent.Answer
	}{
		{"options", answers(picks(1), picks(2, 0)), []agent.Answer{{Options: []int{1}}, {Options: []int{0, 2}}}},
		{
			"own words", answers(map[string]any{"options": []int{}, "other": " violet \n"}, map[string]any{"options": []int{1}, "other": "XXL"}),
			[]agent.Answer{{Options: []int{}, Other: "violet"}, {Options: []int{1}, Other: "XXL"}},
		},
		{
			"longest own words", answers(map[string]any{"options": []int{}, "other": strings.Repeat("é", 2000)}, picks(0)),
			[]agent.Answer{{Options: []int{}, Other: strings.Repeat("é", 2000)}, {Options: []int{0}}},
		},
	} {
		req, out := h.asked()
		h.decided(params(req.ID, "allow", "input", tt.input), "allowed")
		o := h.released(out)
		if want := (agent.Decision{Behavior: "allow", Answers: tt.want}); o.err != nil || !reflect.DeepEqual(o.d, want) {
			t.Errorf("%s: Ask = %+v, %v, want %+v", tt.name, o.d, o.err, want)
		}
	}
}

func TestF15_aQuestionIsNotAllowedWithoutItsAnswers(t *testing.T) {
	h := newHarness(t)
	req, out := h.asked()
	for name, input := range map[string]any{
		"an edited input":         map[string]any{"command": "ls"},
		"no answers":              answers(),
		"one answer is missing":   answers(picks(0)),
		"one answer too many":     answers(picks(0), picks(0), picks(0)),
		"one answer is empty":     answers(picks(0), picks()),
		"blank own words":         answers(map[string]any{"options": []int{}, "other": "  "}, picks(0)),
		"option past the end":     answers(picks(2), picks(0)),
		"negative option":         answers(picks(-1), picks(0)),
		"two for a single choice": answers(picks(0, 1), picks(0)),
		"option and own words":    answers(map[string]any{"options": []int{0}, "other": "x"}, picks(0)),
		"the same option twice":   answers(picks(0), picks(1, 1)),
		"a label for an option":   answers(map[string]any{"options": []string{"Amber"}}, picks(0)),
		"own words too long":      answers(map[string]any{"options": []int{}, "other": strings.Repeat("é", 2001)}, picks(0)),
	} {
		if code := h.send("own", params(req.ID, "allow", "input", input)).code(); code != "invalid_argument" {
			t.Errorf("%s: code %q, want invalid_argument", name, code)
		}
	}
	h.refused("own", params(req.ID, "allow"), "invalid_argument")
	h.refused("own", params(req.ID, "allow_always", "suggestion", 0), "invalid_argument")
	h.stillWaiting(out)
	if st := h.state(req.ID); st != "pending" {
		t.Fatalf("state = %s", st)
	}

	// Refusing it and leaving it to the terminal need no answers.
	h.decided(params(req.ID, "deny", "message", "Decide yourself", "stop", false), "denied")
	h.released(out)
	later, laterOut := h.asked()
	h.decided(params(later.ID, "defer_to_terminal"), "deferred")
	if o := h.released(laterOut); o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v", o.d)
	}
}

func TestF15_2_allowAlwaysPassesTheSuggestion(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	for _, index := range []int{1, -1, 5} {
		h.refused("own", params(req.ID, "allow_always", "suggestion", index), "invalid_argument")
	}
	h.stillWaiting(out)
	if st := h.state(req.ID); st != "pending" {
		t.Fatalf("state = %s", st)
	}

	h.decided(params(req.ID, "allow_always", "suggestion", 2), "allowed")
	o := h.released(out)
	if o.d.Behavior != "allow" || o.d.Suggestion == nil || *o.d.Suggestion != 2 {
		t.Errorf("Ask = %+v", o.d)
	}
}

func TestF15_3_denyPassesTheMessageAndStop(t *testing.T) {
	h := newHarness(t)
	for _, stop := range []bool{false, true} {
		req, out := h.pending(context.Background(), sessionID, "Bash")
		h.decided(params(req.ID, "deny", "message", "Use the other tool", "stop", stop), "denied")
		o := h.released(out)
		want := agent.Decision{Behavior: "deny", Message: "Use the other tool", Interrupt: stop}
		if !reflect.DeepEqual(o.d, want) {
			t.Errorf("Ask = %+v, want %+v", o.d, want)
		}
		if st := h.state(req.ID); st != "denied" {
			t.Errorf("state = %s", st)
		}
	}
}

func TestF15_3_messageLimitCountsCharacters(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.refused("own", params(req.ID, "deny", "message", strings.Repeat("é", 2001), "stop", false), "invalid_argument")
	h.stillWaiting(out)
	h.decided(params(req.ID, "deny", "message", strings.Repeat("é", 2000), "stop", false), "denied")
	h.released(out)
}

func TestF15_4_deferToTerminal(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.decided(params(req.ID, "defer_to_terminal"), "deferred")
	if o := h.released(out); o.err != nil || !reflect.DeepEqual(o.d, agent.Decision{Behavior: "terminal"}) {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
	h.resolved(req.ID, "deferred", "own phone")
}

func TestF15_5_oneDecisionWins(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")

	answers := make([]answer, 50)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := params(req.ID, "allow")
			if i%2 == 1 {
				p = params(req.ID, "deny", "stop", false)
			}
			answers[i] = h.send("own", p)
		}()
	}
	wg.Wait()

	applied := h.state(req.ID)
	won, lost := 0, 0
	for _, a := range answers {
		switch {
		case a.Error == nil && a.Result.State == applied:
			won++
		case a.code() == "conflict" && strings.Contains(a.Error.Message, applied):
			lost++
		}
	}
	if won != 1 || lost != 49 {
		t.Errorf("%d won and %d got conflict with %q, want 1 and 49", won, lost, applied)
	}
	o := h.released(out)
	if want := map[string]string{"allowed": "allow", "denied": "deny"}[applied]; o.d.Behavior != want {
		t.Errorf("behaviour %q with state %q", o.d.Behavior, applied)
	}
	if n := h.count(`SELECT count(*) FROM audit_log`); n != 1 {
		t.Errorf("%d audit entries, want 1", n)
	}
	if n := len(h.notes.of("approval.resolved")); n != 1 {
		t.Errorf("%d approval.resolved, want 1", n)
	}
}

func TestF15_6_onlyTheSessionsMemberDecides(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	for _, who := range []string{"admin", "owner", "peer"} {
		h.refused(who, params(req.ID, "allow"), "permission_denied")
	}
	h.stillWaiting(out)
	if st := h.state(req.ID); st != "pending" {
		t.Errorf("state = %s", st)
	}
	if n := h.count(`SELECT count(*) FROM audit_log`); n != 0 {
		t.Errorf("%d audit entries", n)
	}
	// Another member learns nothing about a decided request either.
	h.decided(params(req.ID, "allow"), "allowed")
	h.refused("admin", params(req.ID, "allow"), "permission_denied")
}

func TestF15_aDecisionBeforeTheRowIsNotRemembered(t *testing.T) {
	h := newHarness(t)
	req, _ := h.request(sessionID, "Bash")
	h.refused("own", params(req.ID, "allow"), "permission_denied")
	out := h.start(context.Background(), sessionID, req)
	h.announced()
	h.stillWaiting(out)
	if st := h.state(req.ID); st != "pending" {
		t.Errorf("state = %s", st)
	}
}

func TestF15_auditAndUpdateFailuresLeaveItPending(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	untouched := func() {
		t.Helper()
		h.stillWaiting(out)
		if st := h.state(req.ID); st != "pending" {
			t.Errorf("state = %s", st)
		}
		if n := h.count(`SELECT count(*) FROM audit_log`); n != 0 {
			t.Errorf("%d audit entries", n)
		}
		if n := len(h.notes.of("approval.resolved")); n != 0 {
			t.Errorf("%d approval.resolved", n)
		}
	}

	h.audit.setFail(true)
	h.refused("own", params(req.ID, "allow"), "internal")
	untouched()
	h.audit.setFail(false)

	h.exec(`CREATE TRIGGER no_update BEFORE UPDATE ON approvals BEGIN SELECT RAISE(ABORT, 'no'); END`)
	h.refused("own", params(req.ID, "allow"), "internal")
	untouched()
	h.exec(`DROP TRIGGER no_update`)

	h.decided(params(req.ID, "allow"), "allowed")
	h.released(out)
}

func TestF15_aRecorderWithoutTransactionsAllowsNothing(t *testing.T) {
	h := newHarness(t, func(c *approval.Config) { c.Audit = plainRecorder{} })
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.refused("own", params(req.ID, "allow"), "internal")
	h.stillWaiting(out)
	if st := h.state(req.ID); st != "pending" {
		t.Errorf("state = %s", st)
	}
}

func TestF15_expiresAfter24Hours(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.clk.Advance(24*time.Hour - time.Second)
	h.stillWaiting(out)
	h.clk.Advance(time.Second)
	if o := h.released(out); o.err != nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if st := h.state(req.ID); st != "expired" {
		t.Errorf("state = %s", st)
	}
	h.resolved(req.ID, "expired", nil)
	h.refused("own", params(req.ID, "allow"), "conflict")
}

func TestF15_aFailedClosingStillSendsToTheTerminal(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.exec(`CREATE TRIGGER no_update BEFORE UPDATE ON approvals BEGIN SELECT RAISE(ABORT, 'no'); END`)
	h.clk.Advance(24 * time.Hour)
	if o := h.released(out); o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	h.exec(`DROP TRIGGER no_update`)
	// Nobody waits for the row that stayed pending, so it takes no decision.
	h.refused("own", params(req.ID, "allow"), "conflict")
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
}

func TestF15_clientGoneDefers(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	req, out := h.pending(ctx, sessionID, "Bash")
	cancel()
	if o := h.released(out); o.err != nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
	h.resolved(req.ID, "deferred", nil)
	h.refused("own", params(req.ID, "allow"), "conflict")
}

func TestF15_aRowClosedElsewhereIsStillAnnounced(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	req, out := h.pending(ctx, sessionID, "Bash")
	// Parking a session defers its rows itself.
	h.exec(`UPDATE approvals SET state = 'deferred' WHERE id = ?`, req.ID)
	cancel()
	if o := h.released(out); o.d.Behavior != "terminal" {
		t.Errorf("behaviour %q", o.d.Behavior)
	}
	h.resolved(req.ID, "deferred", nil)
}

func TestF15_anEndedSessionTakesNoDecision(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	h.exec(`UPDATE sessions SET state = 'ended' WHERE id = ?`, sessionID)
	h.refused("own", params(req.ID, "allow"), "conflict")
	if o := h.released(out); o.d.Behavior != "terminal" {
		t.Errorf("behaviour %q", o.d.Behavior)
	}
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
	h.resolved(req.ID, "deferred", nil)
}

func TestF15_withdrawDefersOneSession(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	kept, keptOut := h.pending(context.Background(), otherSession, "Bash")
	h.svc.Withdraw(context.Background(), sessionID, "ended")
	// The row is written before Withdraw returns.
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
	if o := h.released(out); o.d.Behavior != "terminal" {
		t.Errorf("behaviour %q", o.d.Behavior)
	}
	h.stillWaiting(keptOut)
	if st := h.state(kept.ID); st != "pending" {
		t.Errorf("state of the other session = %s", st)
	}
	h.resolved(req.ID, "deferred", nil)
}

func TestF15_shutdownDefers(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
	if st := h.state(req.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}
	if o := h.released(out); o.d.Behavior != "terminal" {
		t.Errorf("behaviour %q", o.d.Behavior)
	}

	late, _ := h.request(sessionID, "Bash")
	if o := h.released(h.start(context.Background(), sessionID, late)); o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask after Close = %+v, %v", o.d, o.err)
	}
	if n := h.count(`SELECT count(*) FROM approvals WHERE id = ?`, late.ID); n != 0 {
		t.Error("a row was stored after Close")
	}
}

func TestF15_restartDefersPendingRows(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := newHarness(t)
		h.exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
			VALUES (?, ?, 1, 'Bash', '{}', 'pending', 1)`, approvalID(90), sessionID)
		var names []string
		want := "pending"
		if on {
			names, want = []string{string(feature.Sessions)}, "deferred"
		}
		svc, err := approval.New(approval.Config{DB: h.db, Notifier: h.notes, Audit: h.audit, Features: feature.New(names, slog.New(slog.DiscardHandler))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		if st := h.state(approvalID(90)); st != want {
			t.Errorf("switch on=%v: state = %s, want %s", on, st, want)
		}
	}
}

func TestF15_switchOff(t *testing.T) {
	h := newHarness(t, func(c *approval.Config) { c.Features = nil })
	req, _ := h.request(sessionID, "Bash")
	o := h.released(h.start(context.Background(), sessionID, req))
	if o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if n := h.count(`SELECT count(*) FROM approvals`); n != 0 {
		t.Errorf("%d rows", n)
	}
	h.exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
		VALUES (?, ?, 1, 'Bash', '{}', 'pending', 1)`, req.ID, sessionID)
	h.refused("own", params(req.ID, "allow"), "unavailable")
}

func TestF15_askRefusesARequestWithoutItsEvent(t *testing.T) {
	for name, spoil := range map[string]func(*agent.ApprovalRequest){
		"no id":            func(r *agent.ApprovalRequest) { r.ID = "" },
		"invalid id":       func(r *agent.ApprovalRequest) { r.ID = "not-a-ulid" },
		"no seq":           func(r *agent.ApprovalRequest) { r.Seq = 0 },
		"no event":         func(r *agent.ApprovalRequest) { r.Seq = 99 },
		"another approval": func(r *agent.ApprovalRequest) { r.ID = approvalID(77) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			req, _ := h.request(sessionID, "Bash")
			spoil(&req)
			o := h.released(h.start(context.Background(), sessionID, req))
			if o.err == nil || !reflect.DeepEqual(o.d, agent.Decision{Behavior: "terminal"}) {
				t.Errorf("Ask = %+v, %v", o.d, o.err)
			}
			if n := h.count(`SELECT count(*) FROM approvals`); n != 0 {
				t.Errorf("%d rows", n)
			}
			if n := len(h.notes.of("approval.requested")); n != 0 {
				t.Errorf("%d notifications", n)
			}
		})
	}
}

func TestF15_theRowAndTheNotificationFollowTheStoredEvent(t *testing.T) {
	for name, mod := range map[string]func(map[string]any){
		"whole": func(map[string]any) {},
		"cut": func(p map[string]any) {
			p["input"] = map[string]any{"command": "echo"}
			p["truncated"] = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			req, payload := h.request(sessionID, "Bash", mod)
			h.start(context.Background(), sessionID, req)
			v := h.announced()
			var got, want any
			if err := json.Unmarshal(v.params, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(payload), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Error("the notification differs from the stored payload")
			}
			if v.to != (rpc.Audience{Kind: rpc.AudienceProject, ProjectID: projectID}) {
				t.Errorf("sent to %+v", v.to)
			}
			var suggestions string
			if err := h.db.QueryRow(`SELECT suggestions FROM approvals WHERE id = ? AND session_id = ? AND seq = ? AND state = 'pending'`,
				req.ID, sessionID, req.Seq).Scan(&suggestions); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(suggestions, "raw-sentinel") || strings.Contains(string(v.params), "raw-sentinel") {
				t.Error("the agent's own suggestion object was stored or sent")
			}
			var list []agent.Suggestion
			if err := json.Unmarshal([]byte(suggestions), &list); err != nil ||
				!slices.EqualFunc(list, req.Suggestions, func(a, b agent.Suggestion) bool { return a.Index == b.Index && a.Label == b.Label }) {
				t.Error("the stored suggestions differ from the event")
			}
		})
	}
}

func TestF15_theStoredInputIsMasked(t *testing.T) {
	const secret = "masked-sentinel-5521"
	m := redact.New()
	m.SetSource("test", func(context.Context, string, string) []string { return []string{secret} })
	h := newHarness(t, func(c *approval.Config) { c.Masker = m })
	// The intake stores the event already masked.
	req, _ := h.request(sessionID, "Bash", func(p map[string]any) { p["input"] = map[string]any{"command": "echo ••••"} })
	req.Input = json.RawMessage(`{"command":"echo ` + secret + `"}`)
	h.start(context.Background(), sessionID, req)
	v := h.announced()
	var input string
	if err := h.db.QueryRow(`SELECT tool_input FROM approvals WHERE id = ?`, req.ID).Scan(&input); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(input, secret) {
		t.Error("the row holds the secret")
	}
	if strings.Contains(string(v.params), secret) {
		t.Error("the notification holds the secret")
	}
}

func TestF15_auditHoldsToolAndDecisionOnly(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	const edited, message = "echo edited-sentinel-1", "message-sentinel-2"
	h.decided(params(req.ID, "allow", "input", map[string]any{"command": edited}), "allowed")
	h.released(out)
	second, secondOut := h.pending(context.Background(), sessionID, "Bash")
	h.decided(params(second.ID, "deny", "message", message, "stop", false), "denied")
	h.released(secondOut)

	var member, device, action, target, detail string
	if err := h.db.QueryRow(`SELECT member_id, device_id, action, target, detail FROM audit_log WHERE target = ?`, req.ID).
		Scan(&member, &device, &action, &target, &detail); err != nil {
		t.Fatal(err)
	}
	if member != ownMember || device != callers["own"].device || action != "approval.decide" {
		t.Errorf("entry of %s on %s: %s", member, device, action)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(detail), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"tool": "Bash", "decision": "allow"}) {
		t.Error("the detail holds more than the tool and the decision")
	}
	if n := h.count(`SELECT count(*) FROM audit_log WHERE detail LIKE '%sentinel%' OR target LIKE '%sentinel%'`); n != 0 {
		t.Errorf("%d entries hold input or message text", n)
	}
	if strings.Contains(h.logs.String(), "sentinel") {
		t.Error("the log holds input or message text")
	}
}

// carded stores the event of a new request and returns the request as the intake passes it,
// with no id and no number, and the card that has them. The card starts with an ending that
// Ask must replace.
func (h *harness) carded() (agent.ApprovalRequest, *session.ApprovalCard) {
	h.t.Helper()
	req, _ := h.request(sessionID, "Bash")
	card := &session.ApprovalCard{ID: req.ID, Seq: req.Seq, State: "allowed", ByDevice: "stale phone"}
	req.ID, req.Seq = "", 0
	return req, card
}

// pendingCard asks with a card and returns once the request is announced.
func (h *harness) pendingCard(ctx context.Context) (*session.ApprovalCard, <-chan outcome) {
	h.t.Helper()
	req, card := h.carded()
	out := h.start(session.WithApprovalCard(ctx, card), sessionID, req)
	h.follows(card, h.announced())
	return card, out
}

// follows checks that the row and the notification are those of the card.
func (h *harness) follows(card *session.ApprovalCard, v note) {
	h.t.Helper()
	// Only the id and the number are read: Ask may still write the rest of the card.
	if n := h.count(`SELECT count(*) FROM approvals WHERE id = ? AND session_id = ? AND seq = ?`, card.ID, sessionID, card.Seq); n != 1 {
		h.t.Errorf("%d rows with the card's id and number, want 1", n)
	}
	var got struct {
		ApprovalID string `json:"approval_id"`
	}
	if err := json.Unmarshal(v.params, &got); err != nil {
		h.t.Fatal(err)
	}
	if got.ApprovalID != card.ID {
		h.t.Errorf("approval.requested is of %q, want %q", got.ApprovalID, card.ID)
	}
}

// says checks the ending on a card. Call it only after Ask has returned.
func (h *harness) says(card *session.ApprovalCard, state, byDevice string) {
	h.t.Helper()
	if card.State != state || card.ByDevice != byDevice {
		h.t.Errorf("the card says %q by %q, want %q by %q", card.State, card.ByDevice, state, byDevice)
	}
}

func TestF15_theCardFollowsADecision(t *testing.T) {
	for decision, want := range map[string]struct {
		state, behavior string
		more            []any // the other parameters the schema requires
	}{
		"allow":             {"allowed", "allow", nil},
		"deny":              {"denied", "deny", []any{"stop", false}},
		"defer_to_terminal": {"deferred", "terminal", nil},
	} {
		t.Run(decision, func(t *testing.T) {
			h := newHarness(t)
			card, out := h.pendingCard(context.Background())
			h.decided(params(card.ID, decision, want.more...), want.state)
			if o := h.released(out); o.err != nil || o.d.Behavior != want.behavior {
				t.Errorf("Ask = %+v, %v", o.d, o.err)
			}
			if st := h.state(card.ID); st != want.state {
				t.Errorf("state = %s", st)
			}
			h.says(card, want.state, "own phone")
			h.resolved(card.ID, want.state, "own phone")
		})
	}
}

func TestF15_theCardFollowsAnEndingWithoutADecision(t *testing.T) {
	for name, tc := range map[string]struct {
		end   func(h *harness, leave context.CancelFunc)
		state string
	}{
		"client gone": {func(_ *harness, leave context.CancelFunc) { leave() }, "deferred"},
		"withdraw":    {func(h *harness, _ context.CancelFunc) { h.svc.Withdraw(context.Background(), sessionID, "ended") }, "deferred"},
		"24 hours":    {func(h *harness, _ context.CancelFunc) { h.clk.Advance(24 * time.Hour) }, "expired"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			card, out := h.pendingCard(ctx)
			tc.end(h, cancel)
			if o := h.released(out); o.err != nil || o.d.Behavior != "terminal" {
				t.Errorf("Ask = %+v, %v", o.d, o.err)
			}
			if st := h.state(card.ID); st != tc.state {
				t.Errorf("state = %s", st)
			}
			h.says(card, tc.state, "")
			h.resolved(card.ID, tc.state, nil)
		})
	}
}

func TestF15_closeWaitsForTheCard(t *testing.T) {
	h := newHarness(t)
	card, out := h.pendingCard(context.Background())
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
	// The card is complete before Close returns, so it is read before Ask's result.
	h.says(card, "deferred", "")
	if o := h.released(out); o.err != nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	if strings.Contains(h.logs.String(), "not confirmed") {
		t.Error("the card was not read from the row")
	}
	if st := h.state(card.ID); st != "deferred" {
		t.Errorf("state = %s", st)
	}

	req, late := h.carded()
	if o := h.released(h.start(session.WithApprovalCard(context.Background(), late), sessionID, req)); o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask after Close = %+v, %v", o.d, o.err)
	}
	h.says(late, "deferred", "")
}

func TestF15_askRefusesACardWithoutItsEvent(t *testing.T) {
	for name, spoil := range map[string]func(*session.ApprovalCard){
		"no id":            func(c *session.ApprovalCard) { c.ID = "" },
		"invalid id":       func(c *session.ApprovalCard) { c.ID = "not-a-ulid" },
		"no seq":           func(c *session.ApprovalCard) { c.Seq = 0 },
		"no event":         func(c *session.ApprovalCard) { c.Seq = 99 },
		"another approval": func(c *session.ApprovalCard) { c.ID = approvalID(77) },
	} {
		// The request may name its event correctly: that does not make up for the card.
		for _, named := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, request named=%v", name, named), func(t *testing.T) {
				h := newHarness(t)
				req, card := h.carded()
				if named {
					req.ID, req.Seq = card.ID, card.Seq
				}
				spoil(card)
				o := h.released(h.start(session.WithApprovalCard(context.Background(), card), sessionID, req))
				if o.err == nil || !reflect.DeepEqual(o.d, agent.Decision{Behavior: "terminal"}) {
					t.Errorf("Ask = %+v, %v", o.d, o.err)
				}
				h.says(card, "deferred", "")
				if n := h.count(`SELECT count(*) FROM approvals`); n != 0 {
					t.Errorf("%d rows", n)
				}
				if n := len(h.notes.of("approval.requested")); n != 0 {
					t.Errorf("%d notifications", n)
				}
			})
		}
	}
}

func TestF15_theCardWinsOverTheRequest(t *testing.T) {
	h := newHarness(t)
	// Both name a stored event of their own.
	other, _ := h.request(sessionID, "Bash")
	req, card := h.carded()
	req.ID, req.Seq = other.ID, other.Seq
	out := h.start(session.WithApprovalCard(context.Background(), card), sessionID, req)
	h.follows(card, h.announced())
	if n := h.count(`SELECT count(*) FROM approvals`); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	h.refused("own", params(other.ID, "allow"), "permission_denied")
	h.stillWaiting(out)
	h.decided(params(card.ID, "allow"), "allowed")
	if o := h.released(out); o.err != nil || o.d.Behavior != "allow" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	h.says(card, "allowed", "own phone")
}

func TestF15_theCardNeverSaysAllowedWithoutTheRow(t *testing.T) {
	h := newHarness(t)
	card, out := h.pendingCard(context.Background())
	// The row is pending again as soon as the decision is stored.
	h.exec(`CREATE TRIGGER undo AFTER UPDATE ON approvals WHEN NEW.state = 'allowed'
		BEGIN UPDATE approvals SET state = 'pending' WHERE id = NEW.id; END`)
	h.decided(params(card.ID, "allow"), "allowed")
	h.released(out)
	h.says(card, "deferred", "")
	logs := h.logs.String()
	if !strings.Contains(logs, "not confirmed") || !strings.Contains(logs, card.ID) {
		t.Error("no warning names the approval")
	}
	if strings.Contains(logs, "sentinel") {
		t.Error("the log holds input text")
	}
}

func TestF15_switchOffDefersTheCard(t *testing.T) {
	h := newHarness(t, func(c *approval.Config) { c.Features = nil })
	req, card := h.carded()
	o := h.released(h.start(session.WithApprovalCard(context.Background(), card), sessionID, req))
	if o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("Ask = %+v, %v", o.d, o.err)
	}
	h.says(card, "deferred", "")
	if n := h.count(`SELECT count(*) FROM approvals`); n != 0 {
		t.Errorf("%d rows", n)
	}
}

func TestF15_aRepeatedIDIsRefused(t *testing.T) {
	h := newHarness(t)
	req, out := h.pending(context.Background(), sessionID, "Bash")
	if o := h.released(h.start(context.Background(), sessionID, req)); o.err == nil || o.d.Behavior != "terminal" {
		t.Errorf("second Ask = %+v, %v", o.d, o.err)
	}
	h.stillWaiting(out)
	h.decided(params(req.ID, "allow"), "allowed")
	h.released(out)
}
