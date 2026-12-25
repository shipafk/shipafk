package session

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

// The devices of the rig, in the order of their ids.
const (
	noticePhone   = "01J0000000000000000000001A" // the session's member
	noticeMac     = "01J0000000000000000000001B" // the session's member
	noticeRevoked = "01J0000000000000000000001C" // the session's member, revoked
	noticePeer    = "01J0000000000000000000001D" // another member
	noticeTablet  = "01J0000000000000000000001E" // added by one test

	noticeFirst  = "01J0000000000000000000002A" // approval ids
	noticeSecond = "01J0000000000000000000002B"

	noticeCommand = "deploy --password notice-command-text"
)

type noticeAlert struct {
	devices  []string
	category string
	c        push.Content
}

type noticeWithdrawal struct{ device, collapse string }

// noticePush records what the pushes ask of the sender.
type noticePush struct {
	mu          sync.Mutex
	alerts      []noticeAlert
	withdrawals []noticeWithdrawal
}

func (p *noticePush) Notify(_ context.Context, devices []string, category string, c push.Content) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.alerts = append(p.alerts, noticeAlert{slices.Clone(devices), category, c})
	return nil
}

func (p *noticePush) Withdraw(_ context.Context, device, collapse string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.withdrawals = append(p.withdrawals, noticeWithdrawal{device, collapse})
	return nil
}

// take returns the alerts since the last call.
func (p *noticePush) take() []noticeAlert {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.alerts
	p.alerts = nil
	return out
}

func (p *noticePush) takeWithdrawals() []noticeWithdrawal {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.withdrawals
	p.withdrawals = nil
	return out
}

// noticeRig is a service with the switch on and no agent process: the tests store the events
// and move the states themselves, and the callbacks run before those calls return.
type noticeRig struct {
	t     *testing.T
	s     *Service
	clk   *clock.Fake
	push  *noticePush
	n     *storeNotifier
	count int
}

func newNoticeRig(t *testing.T, mods ...func(*Config)) *noticeRig {
	t.Helper()
	data := t.TempDir()
	db, err := store.Open(filepath.Join(data, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &noticeRig{t: t, clk: clock.NewFake(time.UnixMilli(1_765_000_000_000)), push: &noticePush{}, n: &storeNotifier{}}
	cfg := Config{
		DB: db, Clock: h.clk, Notifier: h.n, DataDir: data, Push: h.push,
		Features: feature.New([]string{string(feature.Sessions)}, slog.New(slog.DiscardHandler)),
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	h.s, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.s.Close() })
	h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, storeMember)
	h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Ravi', 'member', 1)`, rpcPeer)
	h.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'demo', 'Demo', '/p/demo', 'main', 1)`, storeProject)
	h.device(noticePhone, storeMember)
	h.device(noticeMac, storeMember)
	h.device(noticeRevoked, storeMember)
	h.device(noticePeer, rpcPeer)
	h.exec(`UPDATE devices SET revoked_at = 1 WHERE id = ?`, noticeRevoked)
	return h
}

func (h *noticeRig) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.s.cfg.DB.Exec(query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *noticeRig) device(id, member string) {
	h.t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, 'd', 'ios', ?, x'00', x'00', 1)`, id, member, k.PublicKey().Bytes())
}

// session makes a working session of the rig's member.
func (h *noticeRig) session(name string) Session {
	h.t.Helper()
	h.count++
	v, err := h.s.insertRow(context.Background(), Session{
		ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", h.count), ProjectID: storeProject, MemberID: storeMember,
		Agent: "stub-agent", Name: name, Workdir: "/w", Isolated: true,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.move(v.ID, StateWorking)
	return v
}

func (h *noticeRig) move(id string, to State) {
	h.t.Helper()
	if err := h.s.SetState(context.Background(), id, to, ""); err != nil {
		h.t.Fatal(err)
	}
}

func (h *noticeRig) event(id, kind, payload string) {
	h.t.Helper()
	if _, err := h.s.Append(context.Background(), id, agent.Event{Kind: kind, Payload: json.RawMessage(payload)}); err != nil {
		h.t.Fatal(err)
	}
}

// ask stores an approval request as the intake does.
func (h *noticeRig) ask(id, approvalID string) {
	h.t.Helper()
	h.event(id, "approval_requested", `{"approval_id":"`+approvalID+`","tool":"Bash","input":{"command":"`+noticeCommand+`"}}`)
	h.move(id, StateAwaitingApproval)
}

func (h *noticeRig) answer(id, approvalID, state string) {
	h.t.Helper()
	h.event(id, "approval_resolved", `{"approval_id":"`+approvalID+`","state":"`+state+`","by_device":null}`)
}

// one returns the single alert since the last look.
func (h *noticeRig) one() noticeAlert {
	h.t.Helper()
	alerts := h.push.take()
	if len(alerts) != 1 {
		h.t.Fatalf("%d pushes, want 1", len(alerts))
	}
	return alerts[0]
}

func (h *noticeRig) none(what string) {
	h.t.Helper()
	if n := len(h.push.take()); n != 0 {
		h.t.Errorf("%s: %d pushes, want none", what, n)
	}
}

var noticeDevices = []string{noticePhone, noticeMac}

func withdrawnOf(approvalID string) []noticeWithdrawal {
	return []noticeWithdrawal{{noticePhone, approvalID}, {noticeMac, approvalID}}
}

func TestF15_anApprovalSendsOnePushToTheSessionsMember(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("limiter")
	h.ask(v.ID, noticeFirst)
	got := h.one()
	if !slices.Equal(got.devices, noticeDevices) {
		t.Errorf("sent to %v, want the member's active devices only", got.devices)
	}
	if got.category != "approval" || got.c.Title != "limiter" || got.c.Body != "Bash needs your approval in Demo." {
		t.Errorf("category %q, title %q, body %q", got.category, got.c.Title, got.c.Body)
	}
	if got.c.Collapse != noticeFirst || len(got.c.IDs) != 2 || got.c.IDs["session_id"] != v.ID || got.c.IDs["approval_id"] != noticeFirst {
		t.Errorf("collapse %q, ids %v", got.c.Collapse, got.c.IDs)
	}
	if got.c.TTL < time.Second || strings.Contains(fmt.Sprint(got.c), "notice-command-text") {
		t.Error("the push has no lifetime, or holds the command")
	}
}

func TestF15_aQuestionIsAnnouncedAsOne(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("limiter")
	if _, err := h.s.Append(context.Background(), v.ID, agent.Event{
		Kind: "approval_requested", Question: true,
		Payload: json.RawMessage(`{"approval_id":"` + noticeFirst + `","tool":"Ask","input":{"questions":[{"question":"` + noticeCommand + `"}]}}`),
	}); err != nil {
		t.Fatal(err)
	}
	got := h.one()
	if got.category != "approval" || got.c.Body != "The agent has a question in Demo." || got.c.IDs["approval_id"] != noticeFirst {
		t.Errorf("category %q, body %q, ids %v", got.category, got.c.Body, got.c.IDs)
	}
}

func TestF08_nothingIsSentWhileADeviceIsViewing(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("watched")
	router := rpc.NewRouter(slog.New(slog.DiscardHandler))
	router.SetResolver("session_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: storeProject, SessionID: id}, nil
	})
	h.s.RegisterEventMethods(router)
	h.s.RecordViewing(router)
	read := func(who string) {
		t.Helper()
		msg := `{"jsonrpc":"2.0","id":1,"method":"session.events","params":{"session_id":"` + v.ID + `","after_seq":0,"limit":10}}`
		var a rpcAnswer
		if err := json.Unmarshal(router.Serve(context.Background(), rpcCallers[who], []byte(msg)), &a); err != nil || a.Error != nil {
			t.Fatalf("session.events as %s: %q %v", who, a.code(), err)
		}
	}

	read("other")
	h.event(v.ID, "turn_finished", `{}`)
	h.one() // another member's device does not count

	read("owner")
	h.ask(v.ID, noticeFirst)
	h.event(v.ID, "needs_input", `{}`)
	h.clk.Advance(viewingFor)
	h.event(v.ID, "turn_finished", `{}`)
	h.none("while viewing")

	h.clk.Advance(time.Second)
	h.ask(v.ID, noticeSecond)
	h.one()
}

func TestF08_thePushSenderDecidesOnTogglesAndQuietHours(t *testing.T) {
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	var gw *pushtest.Gateway
	h := newNoticeRig(t, func(c *Config) {
		gw = pushtest.New(t, c.Clock)
		n, err := push.NewNotifier(push.NotifierConfig{
			DB: c.DB, Server: srv, Clock: c.Clock, GatewayURL: gw.URL, RootCAs: gw.RootCAs(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		c.Push = n
	})
	h.device(noticeTablet, storeMember)
	off := push.Defaults()
	off.Categories.Finished = false
	quiet := push.Defaults()
	quiet.Quiet, quiet.TZ = &push.Quiet{From: "05:00", To: "07:00"}, "UTC" // the clock reads 05:46 UTC
	regs := map[string]string{
		noticePhone: "pr_01J0000000000000000000003A", noticeMac: "pr_01J0000000000000000000003B",
		noticeTablet: "pr_01J0000000000000000000003C",
	}
	for device, reg := range regs {
		h.exec(`UPDATE devices SET push_reg_id = ? WHERE id = ?`, reg, device)
		gw.Register(reg, srv.SignPublic())
	}
	for device, settings := range map[string]push.Settings{noticePhone: off, noticeMac: quiet} {
		b, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		h.exec(`UPDATE devices SET notify = ? WHERE id = ?`, string(b), device)
	}
	// reached waits for n requests and returns the registrations of those from the number from.
	reached := func(from, n int) []string {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); len(gw.Requests()) < n; time.Sleep(2 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d requests at the gateway, want %d", len(gw.Requests()), n)
			}
		}
		time.Sleep(50 * time.Millisecond) // for one that should not come
		var out []string
		for _, q := range gw.Requests()[from:] {
			var body struct {
				PushRegID string `json:"push_reg_id"`
			}
			if err := json.Unmarshal(q.Body, &body); err != nil {
				t.Fatal(err)
			}
			out = append(out, body.PushRegID)
		}
		slices.Sort(out)
		return out
	}

	v := h.session("quiet")
	h.event(v.ID, "turn_finished", `{}`)
	if got := reached(0, 1); !slices.Equal(got, []string{regs[noticeTablet]}) {
		t.Fatalf("finished reached %v", got)
	}
	h.ask(v.ID, noticeFirst)
	want := []string{regs[noticePhone], regs[noticeMac], regs[noticeTablet]}
	if got := reached(1, 4); !slices.Equal(got, want) {
		t.Errorf("approval reached %v, want every device", got)
	}
}

func TestF08_eachEndingSendsItsCategory(t *testing.T) {
	h := newNoticeRig(t)
	v, other := h.session("ends"), h.session("fails")
	check := func(what string, id, category, body string) {
		t.Helper()
		got := h.one()
		if got.category != category || got.c.Body != body {
			t.Errorf("%s: category %q, body %q", what, got.category, got.c.Body)
		}
		if got.c.Collapse != id || len(got.c.IDs) != 1 || got.c.IDs["session_id"] != id || !slices.Equal(got.devices, noticeDevices) {
			t.Errorf("%s: collapse %q, ids %v, devices %v", what, got.c.Collapse, got.c.IDs, got.devices)
		}
	}
	h.event(v.ID, "turn_finished", `{}`)
	check("turn finished", v.ID, "finished", "The turn finished in Demo.")
	h.event(v.ID, "turn_failed", `{"reason":"notice-error-text"}`)
	check("turn failed", v.ID, "failed", "A turn failed in Demo.")
	h.event(v.ID, "turn_failed", `{"reason":"`+interruptedReason+`"}`)
	h.none("an interrupted turn")
	h.event(v.ID, "needs_input", `{"reason":"idle_prompt","message":"notice-agent-text","terminal_only":false}`)
	check("the agent waits", v.ID, "needs_input", "The agent is waiting for you in Demo.")
	h.event(v.ID, "assistant_message", `{"text":"notice-agent-text"}`)
	h.none("a message")
	h.move(v.ID, StateEnded)
	check("ended", v.ID, "finished", "The session ended in Demo.")
	if err := h.s.SetState(context.Background(), other.ID, StateFailed, "notice-error-text"); err != nil {
		t.Fatal(err)
	}
	check("failed", other.ID, "failed", "The session failed in Demo.")
}

func TestF08_aTurnThatEndsRightAfterAPromptSendsNothing(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("quick")
	h.event(v.ID, "user_prompt", `{"text":"go","attachments":[],"by_device":null,"queued":false}`)
	h.clk.Advance(promptQuiet)
	h.event(v.ID, "turn_finished", `{}`)
	h.event(v.ID, "turn_failed", `{"reason":"x"}`)
	h.none("a turn right after the prompt")
	h.event(v.ID, "needs_input", `{}`)
	h.one()
	h.clk.Advance(time.Second)
	h.event(v.ID, "turn_finished", `{}`)
	h.one()

	// A session that fails is not a turn that ends.
	h.event(v.ID, "user_prompt", `{"text":"again","attachments":[],"by_device":null,"queued":false}`)
	h.move(v.ID, StateFailed)
	if got := h.one(); got.category != "failed" {
		t.Errorf("category %q", got.category)
	}
}

func TestF15_twoApprovalsHaveTheirOwnNotification(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("two")
	h.ask(v.ID, noticeFirst)
	h.ask(v.ID, noticeSecond)
	alerts := h.push.take()
	if len(alerts) != 2 || alerts[0].c.Collapse != noticeFirst || alerts[1].c.Collapse != noticeSecond {
		t.Fatalf("%d pushes, want one under each approval id", len(alerts))
	}
	h.answer(v.ID, noticeFirst, "allowed")
	if got := h.push.takeWithdrawals(); !slices.Equal(got, withdrawnOf(noticeFirst)) {
		t.Errorf("withdrawn %v", got)
	}
	h.answer(v.ID, noticeFirst, "allowed")
	if got := h.push.takeWithdrawals(); len(got) != 0 {
		t.Errorf("withdrawn twice: %v", got)
	}
	// Viewing holds back no withdraw.
	h.s.viewingBoard(t).saw(v.ID, storeMember)
	h.answer(v.ID, noticeSecond, "expired")
	if got := h.push.takeWithdrawals(); !slices.Equal(got, withdrawnOf(noticeSecond)) {
		t.Errorf("withdrawn %v", got)
	}
}

// viewingBoard is what the pushes of s keep.
func (s *Service) viewingBoard(t *testing.T) *notices {
	t.Helper()
	board, ok := noticeBoards.Load(s)
	if !ok {
		t.Fatal("the service sends no pushes")
	}
	return board.(*notices)
}

func TestF15_aSessionThatStopsWithAnApprovalPendingWithdrawsIt(t *testing.T) {
	for _, to := range []State{StateEnded, StateFailed, StateParked} {
		t.Run(string(to), func(t *testing.T) {
			h := newNoticeRig(t)
			v := h.session("stops")
			h.ask(v.ID, noticeFirst)
			h.push.take()
			h.move(v.ID, to)
			if got := h.push.takeWithdrawals(); !slices.Equal(got, withdrawnOf(noticeFirst)) {
				t.Errorf("withdrawn %v, want the approval and nothing under the session's id", got)
			}
			if to == StateParked {
				h.none("a parked session")
			}
			h.answer(v.ID, noticeFirst, "deferred")
			if got := h.push.takeWithdrawals(); len(got) != 0 {
				t.Errorf("withdrawn twice: %v", got)
			}
		})
	}
}

func TestF08_withTheSwitchOffNothingIsSent(t *testing.T) {
	h := newNoticeRig(t, func(c *Config) { c.Features = nil })
	v := h.session("off")
	h.ask(v.ID, noticeFirst)
	h.answer(v.ID, noticeFirst, "allowed")
	h.event(v.ID, "turn_finished", `{}`)
	h.move(v.ID, StateEnded)
	h.none("with the switch off")
	if len(h.push.takeWithdrawals()) != 0 {
		t.Error("something was withdrawn")
	}
}

func TestF16_1_eachStateChangeGivesOneUpdate(t *testing.T) {
	h := newNoticeRig(t)
	v := h.session("moves")
	updates := func() int {
		n := 0
		for _, s := range h.n.all() {
			if s.event == "session.updated" && s.to.Kind == rpc.AudienceProject && s.to.ProjectID == storeProject {
				n++
			}
		}
		return n
	}
	for _, to := range []State{
		StateAwaitingApproval, StateWorking, StateAwaitingInput, StateWorking, StateParked, StateAwaitingInput, StateEnded,
	} {
		before, start := updates(), time.Now()
		h.move(v.ID, to)
		if got := updates() - before; got != 1 {
			t.Errorf("to %s: %d session.updated", to, got)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("to %s took %v", to, took)
		}
	}
}

// listAs calls the handler of session.list for the owner.
func listAs(t *testing.T, s *Service, cursor string) listResult {
	t.Helper()
	params := map[string]any{"project_id": nil, "states": []string{}}
	if cursor != "" {
		params["cursor"] = cursor
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.handleList(context.Background(), &rpc.Request{Params: raw, Principal: rpcCallers["owner"]})
	if err != nil {
		t.Fatal(err)
	}
	return out.(listResult)
}

func TestF16_listShowsTheApprovalAndTheLastLine(t *testing.T) {
	h := newNoticeRig(t)
	v, quiet := h.session("busy"), h.session("quiet")
	row := func(id string) sessionView {
		t.Helper()
		for _, got := range listAs(t, h.s, "").Sessions {
			if got.ID == id {
				return got
			}
		}
		t.Fatal("the session is not listed")
		return sessionView{}
	}
	last := func() string {
		t.Helper()
		got := row(v.ID)
		if got.LastActivity == nil {
			t.Fatal("no last activity")
		}
		return *got.LastActivity
	}
	if got := row(quiet.ID); got.LastActivity != nil || got.PendingApproval != nil {
		t.Error("a session without events has an activity or an approval")
	}
	h.event(v.ID, "tool_started", `{"tool":"Bash","input":{"command":"`+noticeCommand+`"}}`)
	if got := last(); got != "Bash" {
		t.Errorf("after a tool: %q", got)
	}
	h.event(v.ID, "assistant_message", `{"text":"`+strings.Repeat("é", 300)+`"}`)
	h.event(v.ID, "tool_finished", `{}`)
	h.event(v.ID, "turn_finished", `{}`)
	if got := last(); got != strings.Repeat("é", 200) {
		t.Errorf("after a long message: %d characters", utf8.RuneCountInString(got))
	}
	h.exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
		VALUES (?, ?, 1, 'Bash', '{}', 'pending', 1)`, noticeFirst, v.ID)
	if got := row(v.ID); got.PendingApproval == nil || *got.PendingApproval != noticeFirst {
		t.Error("the pending approval is missing")
	}
	// session.get gives the same object.
	one, err := h.s.view(context.Background(), v)
	if err != nil || one.LastActivity == nil || *one.LastActivity != last() || one.Project != "demo" || one.Member != "Asha" {
		t.Errorf("view differs from the list: %v", err)
	}
}

// countingConnector opens connections that count the statements they prepare. Its connections
// offer nothing but Prepare to run a query with, so every query counts.
type countingConnector struct {
	d   driver.Driver
	dsn string
	n   *atomic.Int64
}

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.d.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return countingConn{conn, c.n}, nil
}

func (c countingConnector) Driver() driver.Driver { return c.d }

type countingConn struct {
	driver.Conn
	n *atomic.Int64
}

func (c countingConn) Prepare(query string) (driver.Stmt, error) {
	c.n.Add(1)
	return c.Conn.Prepare(query)
}

func TestF16_200SessionsAreListedWithOneQuery(t *testing.T) {
	h := newStoreHarness(t)
	for i := range 200 {
		v := h.session(storeProject, fmt.Sprintf("session %d", i))
		h.exec(`INSERT INTO session_events (session_id, seq, ts, kind, payload) VALUES (?, 1, 1, 'tool_started', '{"tool":"Bash"}')`, v.ID)
		h.exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
			VALUES (?, ?, 1, 'Bash', '{}', 'pending', 1)`, fmt.Sprintf("01J%023d", i), v.ID)
	}
	plainDB, err := sql.Open("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	sqlite := plainDB.Driver()
	_ = plainDB.Close()
	var queries atomic.Int64
	counted := sql.OpenDB(countingConnector{sqlite, filepath.Join(h.data, "test.db") + "?_busy_timeout=5000&_foreign_keys=1", &queries})
	t.Cleanup(func() { _ = counted.Close() })
	// The service has no goroutine here, so its database can be replaced.
	h.s.cfg.DB = counted

	listed, cursor := 0, ""
	for {
		before := queries.Load()
		page := listAs(t, h.s, cursor)
		if got := queries.Load() - before; got != 1 {
			t.Fatalf("%d queries for a page of %d sessions", got, len(page.Sessions))
		}
		for _, v := range page.Sessions {
			if v.PendingApproval == nil || v.LastActivity == nil || *v.LastActivity != "Bash" {
				t.Fatal("a row lacks its approval or its activity")
			}
		}
		listed += len(page.Sessions)
		if cursor = page.NextCursor; cursor == "" || listed > 200 {
			break
		}
	}
	if listed != 200 {
		t.Errorf("%d sessions listed", listed)
	}
}
