package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/protocol"
)

const (
	storeMember  = "01J0000000000000000000000M"
	storeProject = "01J0000000000000000000000P"
	storeOther   = "01J0000000000000000000000Q"
	storeTerm    = "01J0000000000000000000000T"
)

type storeSent struct {
	event string
	e     EventRecord
	to    rpc.Audience
}

type storeNotifier struct {
	mu   sync.Mutex
	sent []storeSent
}

func (n *storeNotifier) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	e, _ := params.(EventRecord)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, storeSent{event, e, to})
}

func (n *storeNotifier) all() []storeSent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.sent)
}

type storeHarness struct {
	t     *testing.T
	s     *Service
	clk   *clock.Fake
	n     *storeNotifier
	data  string
	count int
}

func newStoreHarness(t *testing.T) *storeHarness {
	t.Helper()
	data := t.TempDir()
	db, err := store.Open(filepath.Join(data, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &storeHarness{t: t, clk: clock.NewFake(time.UnixMilli(1_765_000_000_000)), n: &storeNotifier{}, data: data}
	h.s, err = New(Config{DB: db, Clock: h.clk, Notifier: h.n, DataDir: data})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.s.Close() })
	h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, storeMember)
	for i, p := range []string{storeProject, storeOther} {
		h.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, 'P', ?, 'main', 1)`,
			p, "p"+strconv.Itoa(i), "/p/"+strconv.Itoa(i))
	}
	h.exec(`INSERT INTO terminals (id, member_id, project_id, kind, title, cwd, cols, rows, state, created_at)
		VALUES (?, ?, ?, 'agent', 't', '/p/0', 80, 24, 'running', 1)`, storeTerm, storeMember, storeProject)
	return h
}

func (h *storeHarness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.s.cfg.DB.Exec(query, args...); err != nil {
		h.t.Fatal(err)
	}
}

// session inserts an isolated session.
func (h *storeHarness) session(project, name string) Session {
	h.t.Helper()
	h.count++
	v, err := h.s.insertRow(context.Background(), Session{
		ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", h.count), ProjectID: project, MemberID: storeMember,
		Agent: "test-agent", Name: name, Workdir: "/w", Isolated: true,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}

func (h *storeHarness) append(id, kind string, payload []byte) int64 {
	h.t.Helper()
	seq, err := h.s.Append(context.Background(), id, agent.Event{Kind: kind, Payload: payload})
	if err != nil {
		h.t.Fatal(err)
	}
	return seq
}

func (h *storeHarness) events(id string) []EventRecord {
	h.t.Helper()
	list, err := h.s.Events(context.Background(), id, 0, 0, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return list
}

func (h *storeHarness) lastSeq(id string) int64 {
	h.t.Helper()
	v, err := h.s.Get(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return v.LastSeq
}

func (h *storeHarness) blob(id string, seq int64, field string) []byte {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.data, "sessions", id, "blobs", fmt.Sprintf("%d-%s", seq, field)))
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

func storeJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func storeSchemas(t *testing.T) *jsonschema.Set {
	t.Helper()
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := jsonschema.Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

type storePayload struct {
	Input     json.RawMessage `json:"input"`
	Output    *string         `json:"output"`
	Truncated *bool           `json:"truncated"`
}

// cut reads the only stored event of a session and checks what every cut row must be. A
// failure never prints a payload.
func (h *storeHarness) cut(id, kind string) storePayload {
	h.t.Helper()
	list := h.events(id)
	if len(list) != 1 {
		h.t.Fatalf("%d events, want 1", len(list))
	}
	raw := list[0].Payload
	if len(raw) > maxEventPayload {
		h.t.Errorf("row payload is %d bytes, want at most %d", len(raw), maxEventPayload)
	}
	if !utf8.Valid(raw) {
		h.t.Error("row payload is not valid UTF-8")
	}
	if err := storeSchemas(h.t).Validate(kind+".payload", raw); err != nil {
		h.t.Errorf("%s payload does not match its schema: %v", kind, err)
	}
	var p storePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		h.t.Fatal(err)
	}
	if p.Truncated == nil || !*p.Truncated {
		h.t.Error("truncated is not true")
	}
	sent := h.n.all()
	if len(sent) != 1 || string(sent[0].e.Payload) != string(raw) {
		h.t.Error("the sent payload is not the stored one")
	}
	return p
}

func storeToolStarted(input string) []byte {
	return []byte(`{"tool_use_id":"toolu_01","tool":"Write","input":` + input + `}`)
}

func storeToolFinished(t *testing.T, output string) []byte {
	return storeJSON(t, map[string]any{"tool_use_id": "toolu_01", "ok": true, "duration_ms": 1,
		"summary": map[string]any{}, "diff": nil, "output": output, "truncated": false})
}

func TestF14_2_ConcurrentAppendsAreGapFreeAndSentInStoreOrder(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	var mu sync.Mutex
	bySeq := map[int64]string{}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				payload := fmt.Sprintf(`{"text":"%d-%d"}`, g, i)
				seq, err := h.s.Append(context.Background(), id, agent.Event{Kind: "assistant_message", Payload: []byte(payload)})
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				bySeq[seq] = payload
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	list, sent := h.events(id), h.n.all()
	if len(list) != 200 || len(sent) != 200 || len(bySeq) != 200 {
		t.Fatalf("stored %d, sent %d, numbers %d, want 200 each", len(list), len(sent), len(bySeq))
	}
	for i := range 200 {
		seq := int64(i + 1)
		if list[i].Seq != seq || sent[i].e.Seq != seq {
			t.Fatalf("position %d: stored %d, sent %d, want %d", i, list[i].Seq, sent[i].e.Seq, seq)
		}
		if string(list[i].Payload) != bySeq[seq] || string(sent[i].e.Payload) != bySeq[seq] {
			t.Fatalf("number %d holds another event", seq)
		}
		if sent[i].event != "session.event" || sent[i].to != (rpc.Audience{Kind: rpc.AudienceProject, ProjectID: storeProject}) {
			t.Fatalf("number %d was sent as %q to %+v", seq, sent[i].event, sent[i].to)
		}
	}
	if got := h.lastSeq(id); got != 200 {
		t.Errorf("last_seq = %d, want 200", got)
	}

	h.append(id, "turn_finished", []byte(`{}`))
	page, err := h.s.Events(context.Background(), id, 0, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != maxEventPage || page[0].Seq != 1 {
		t.Errorf("a page holds %d events, want %d from the first", len(page), maxEventPage)
	}
}

func TestF14_EventsPagesForwardAndBackward(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	for range 5 {
		h.append(id, "turn_finished", []byte(`{}`))
	}
	for _, c := range []struct {
		after, before int64
		limit         int
		want          []int64
	}{
		{0, 0, 0, []int64{1, 2, 3, 4, 5}},
		{2, 0, 2, []int64{3, 4}},
		{5, 0, 10, nil},
		{0, 4, 2, []int64{2, 3}},
		{0, 1, 2, nil},
	} {
		list, err := h.s.Events(context.Background(), id, c.after, c.before, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, e := range list {
			got = append(got, e.Seq)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("after %d before %d limit %d: got %v, want %v", c.after, c.before, c.limit, got, c.want)
		}
	}
}

func TestF14_FailedInsertLeavesLastSeq(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	h.exec(`CREATE TRIGGER refuse BEFORE INSERT ON session_events BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if _, err := h.s.Append(context.Background(), id, agent.Event{Kind: "turn_finished", Payload: []byte(`{}`)}); err == nil {
		t.Fatal("Append succeeded with a refused insert")
	}
	if got := h.lastSeq(id); got != 0 {
		t.Errorf("last_seq = %d, want 0", got)
	}
	if len(h.n.all()) != 0 {
		t.Error("an event that was not stored was sent")
	}
	h.exec(`DROP TRIGGER refuse`)
	if seq := h.append(id, "turn_finished", []byte(`{}`)); seq != 1 {
		t.Errorf("next number = %d, want 1", seq)
	}
}

func TestF14_NoRowWithoutItsBlob(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	// A file where the folder belongs makes every blob write fail.
	if err := os.WriteFile(filepath.Join(h.data, "sessions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ev := agent.Event{Kind: "tool_finished", Payload: storeToolFinished(t, strings.Repeat("x", 1<<20))}
	if _, err := h.s.Append(context.Background(), id, ev); err == nil {
		t.Fatal("Append succeeded without its blob")
	}
	if got := h.lastSeq(id); got != 0 || len(h.events(id)) != 0 || len(h.n.all()) != 0 {
		t.Errorf("last_seq = %d, want no row and nothing sent", got)
	}
}

func TestF14_LargeOutputIsCutInTheRowAndWholeInTheBlob(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	output := strings.Repeat("x", 1<<20)
	seq := h.append(id, "tool_finished", storeToolFinished(t, output))
	p := h.cut(id, "tool_finished")
	if p.Output == nil || *p.Output == "" || !strings.HasPrefix(output, *p.Output) {
		t.Error("the row does not hold the start of the output")
	}
	if string(h.blob(id, seq, "output")) != output {
		t.Error("the blob is not the whole output")
	}
}

func TestF14_CutTextStaysValidAndFits(t *testing.T) {
	for name, output := range map[string]string{
		"multi-byte": strings.Repeat("é€😀", 10_000),
		"escaped":    strings.Repeat("<\"\\\x01\n&>", 10_000),
	} {
		t.Run(name, func(t *testing.T) {
			h := newStoreHarness(t)
			id := h.session(storeProject, "a").ID
			seq := h.append(id, "tool_finished", storeToolFinished(t, output))
			p := h.cut(id, "tool_finished")
			if p.Output == nil || *p.Output == "" || !strings.HasPrefix(output, *p.Output) || !utf8.ValidString(*p.Output) {
				t.Error("the row does not hold a valid start of the output")
			}
			if string(h.blob(id, seq, "output")) != output {
				t.Error("the blob is not the whole output")
			}
		})
	}
}

func TestF14_LargeInputIsCutInTheRowAndWholeInTheBlob(t *testing.T) {
	big := strings.Repeat("y", 1<<19)
	// The spaces show that the blob is the input as given, not encoded again.
	input := `{"file_path": "a.go", "big_number": 12345678901234567890, "edits": [{"old_string": "` + big + `", "new_string": "` + big + `"}]}`
	for kind, payload := range map[string][]byte{
		"tool_started": storeToolStarted(input),
		"approval_requested": []byte(`{"approval_id":"01J0000000000000000000000A","session_id":"550e8400-e29b-41d4-a716-446655440000",` +
			`"tool":"Write","input":` + input + `,"suggestions":[],"cwd":"/w"}`),
	} {
		t.Run(kind, func(t *testing.T) {
			h := newStoreHarness(t)
			id := h.session(storeProject, "a").ID
			seq := h.append(id, kind, payload)
			p := h.cut(id, kind)
			var in struct {
				FilePath  string      `json:"file_path"`
				BigNumber json.Number `json:"big_number"`
				Edits     []struct {
					Old string `json:"old_string"`
					New string `json:"new_string"`
				} `json:"edits"`
			}
			if err := json.Unmarshal(p.Input, &in); err != nil {
				t.Fatal(err)
			}
			if in.FilePath != "a.go" || in.BigNumber != "12345678901234567890" {
				t.Error("a short value or a number changed")
			}
			if len(in.Edits) != 1 || in.Edits[0].Old == "" || !strings.HasPrefix(big, in.Edits[0].Old) || !strings.HasPrefix(big, in.Edits[0].New) {
				t.Error("the nested strings are not the start of the originals")
			}
			if string(h.blob(id, seq, "input")) != input {
				t.Error("the blob is not the input as given")
			}
		})
	}
}

func TestF14_InputWithoutLongStringsBecomesEmpty(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	input := `{"n":[` + strings.Repeat("1234,", 5000) + `1]}`
	seq := h.append(id, "tool_started", storeToolStarted(input))
	if p := h.cut(id, "tool_started"); string(p.Input) != `{}` {
		t.Error("input is not the empty object")
	}
	if string(h.blob(id, seq, "input")) != input {
		t.Error("the blob is not the whole input")
	}
}

func TestF14_PayloadsThatAreNotCut(t *testing.T) {
	big := strings.Repeat("z", 20_000)
	for name, c := range map[string]struct {
		kind    string
		payload []byte
	}{
		"small tool_started": {"tool_started", storeToolStarted(`{"command":"ls"}`)},
		"another kind":       {"assistant_message", []byte(`{"text":"` + big + `"}`)},
		"large diff": {"tool_finished", []byte(`{"tool_use_id":"t","ok":true,"duration_ms":1,"summary":{},` +
			`"diff":{"path":"` + big + `","hunks":[]},"output":null,"truncated":false}`)},
		"large suggestions": {"approval_requested", []byte(`{"input":{"command":"ls"},"suggestions":[{"label":"` + big + `","index":0}]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newStoreHarness(t)
			id := h.session(storeProject, "a").ID
			h.append(id, c.kind, c.payload)
			list := h.events(id)
			if len(list) != 1 || string(list[0].Payload) != string(c.payload) {
				t.Fatal("the payload was not stored unchanged")
			}
			if _, err := os.Stat(filepath.Join(h.data, "sessions", id)); !errors.Is(err, fs.ErrNotExist) {
				t.Error("a blob was written")
			}
		})
	}
}

func TestF14_SendStoresNothing(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	payload := `{"message_id":"m","index":0,"final":false,"text":"hi"}`
	if err := h.s.Send(context.Background(), id, agent.Event{Kind: "assistant_delta", Payload: []byte(payload)}); err != nil {
		t.Fatal(err)
	}
	if h.lastSeq(id) != 0 || len(h.events(id)) != 0 {
		t.Error("Send stored something")
	}
	sent := h.n.all()
	if len(sent) != 1 || sent[0].e.Seq != 0 || sent[0].to.ProjectID != storeProject {
		t.Fatalf("sent %d events, want one without a number to the project", len(sent))
	}
	if err := storeSchemas(t).Validate("session.event.params", storeJSON(t, sent[0].e)); err != nil {
		t.Errorf("session.event does not match its schema: %v", err)
	}
}

func TestF14_UnknownSessionAndBadPayload(t *testing.T) {
	h := newStoreHarness(t)
	ctx := context.Background()
	id := "00000000-0000-4000-8000-999999999999"
	ev := agent.Event{Kind: "turn_finished", Payload: []byte(`{}`)}
	_, getErr := h.s.Get(ctx, id)
	_, appendErr := h.s.Append(ctx, id, ev)
	_, eventsErr := h.s.Events(ctx, id, 0, 0, 10)
	_, stateErr := h.s.setRowState(ctx, id, StateWorking)
	_, nameErr := h.s.setRowName(ctx, id, "x")
	_, termErr := h.s.setRowTerminal(ctx, id, "")
	_, endErr := h.s.endRow(ctx, id, StateEnded, "")
	for i, err := range []error{getErr, appendErr, h.s.Send(ctx, id, ev), eventsErr, stateErr, nameErr, termErr, endErr} {
		if !errors.Is(err, errNoSession) {
			t.Errorf("call %d: %v, want not_found", i, err)
		}
	}
	known := h.session(storeProject, "a").ID
	bad := agent.Event{Kind: "turn_finished", Payload: []byte(`{`)}
	if _, err := h.s.Append(ctx, known, bad); err == nil {
		t.Error("Append took a payload that is not JSON")
	}
	if err := h.s.Send(ctx, known, bad); err == nil {
		t.Error("Send took a payload that is not JSON")
	}
	if h.lastSeq(known) != 0 || len(h.n.all()) != 0 {
		t.Error("a refused event left a trace")
	}
}

func TestF14_OnEventRunsInOrderAfterTheCommit(t *testing.T) {
	h := newStoreHarness(t)
	id := h.session(storeProject, "a").ID
	var calls []string
	h.s.OnEvent(func(ctx context.Context, v Session, seq int64, ev agent.Event) {
		calls = append(calls, fmt.Sprintf("first %d %s", seq, ev.Kind))
		if v.ID != id || v.LastSeq != seq || h.lastSeq(id) < seq {
			t.Error("the callback ran before the commit or got another session")
		}
		if ev.Kind == "turn_finished" { // a callback may append
			if _, err := h.s.Append(ctx, id, agent.Event{Kind: "compacted", Payload: []byte(`{}`)}); err != nil {
				t.Error(err)
			}
		}
	})
	h.s.OnEvent(func(_ context.Context, _ Session, seq int64, ev agent.Event) {
		calls = append(calls, fmt.Sprintf("second %d %s", seq, ev.Kind))
	})
	h.append(id, "turn_finished", []byte(`{}`))
	want := []string{"first 1 turn_finished", "first 2 compacted", "second 2 compacted", "second 1 turn_finished"}
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestF13_StoreRowsAndNames(t *testing.T) {
	h := newStoreHarness(t)
	ctx := context.Background()
	a, b, c := h.session(storeProject, "fix"), h.session(storeProject, "fix"), h.session(storeProject, "fix")
	other := h.session(storeOther, "fix")
	if a.Name != "fix" || b.Name != "fix 2" || c.Name != "fix 3" || other.Name != "fix" {
		t.Errorf("names = %q, %q, %q, %q", a.Name, b.Name, c.Name, other.Name)
	}
	if a.State != StateStarting || a.LastSeq != 0 || !a.EndedAt.IsZero() || !a.CreatedAt.Equal(h.clk.Now()) || !a.Isolated {
		t.Errorf("new row = %+v", a)
	}
	if got, err := h.s.Get(ctx, a.ID); err != nil || got != a {
		t.Errorf("Get = %+v, %v, want the inserted row", got, err)
	}

	h.clk.Advance(time.Second)
	if v, err := h.s.setRowName(ctx, c.ID, "fix"); err != nil || v.Name != "fix 3" {
		t.Errorf("rename to a taken name = %q, %v", v.Name, err)
	}
	if v, err := h.s.setRowName(ctx, a.ID, "fix"); err != nil || v.Name != "fix" {
		t.Errorf("rename to its own name = %q, %v", v.Name, err)
	}
	if v, err := h.s.setRowState(ctx, b.ID, StateWorking); err != nil || v.State != StateWorking || !v.UpdatedAt.Equal(h.clk.Now()) {
		t.Errorf("setRowState = %+v, %v", v, err)
	}
	if v, err := h.s.setRowTerminal(ctx, b.ID, storeTerm); err != nil || v.TerminalID != storeTerm {
		t.Errorf("setRowTerminal = %+v, %v", v, err)
	}
	if v, err := h.s.setRowTerminal(ctx, b.ID, ""); err != nil || v.TerminalID != "" {
		t.Errorf("clearing the terminal = %+v, %v", v, err)
	}
	if _, err := h.s.endRow(ctx, c.ID, StateWorking, ""); err == nil {
		t.Error("endRow took a state that does not end a session")
	}
	ended := h.clk.Now()
	if v, err := h.s.endRow(ctx, c.ID, StateFailed, "crashed"); err != nil || v.State != StateFailed || v.EndReason != "crashed" || !v.EndedAt.Equal(ended) {
		t.Errorf("endRow = %+v, %v", v, err)
	}

	ids := func(list []Session, err error) []string {
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range list {
			out = append(out, v.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := ids(h.s.Active(ctx, storeProject)); !slices.Equal(got, []string{a.ID, b.ID}) {
		t.Errorf("Active of the project = %v", got)
	}
	if got := ids(h.s.Active(ctx, "")); !slices.Equal(got, []string{a.ID, b.ID, other.ID}) {
		t.Errorf("Active of every project = %v", got)
	}
	if got := ids(h.s.listRows(ctx, storeProject, []State{StateFailed, StateWorking})); !slices.Equal(got, []string{b.ID, c.ID}) {
		t.Errorf("list by states = %v", got)
	}
	if got := ids(h.s.listRows(ctx, storeProject, nil)); !slices.Equal(got, []string{a.ID, b.ID, c.ID}) {
		t.Errorf("list of every state = %v", got)
	}
}

func TestF13_PruneRemovesOnlyLongEndedSessions(t *testing.T) {
	h := newStoreHarness(t)
	ctx := context.Background()
	start := h.clk.Now()
	old, recent, running := h.session(storeProject, "old").ID, h.session(storeProject, "recent").ID, h.session(storeProject, "running").ID
	for _, id := range []string{old, recent, running} {
		h.append(id, "tool_finished", storeToolFinished(t, strings.Repeat("x", 20_000)))
	}
	if _, err := h.s.endRow(ctx, old, StateEnded, ""); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(48 * time.Hour)
	if _, err := h.s.endRow(ctx, recent, StateEnded, ""); err != nil {
		t.Fatal(err)
	}
	now := start.Add(91 * 24 * time.Hour) // old ended 91 days ago, recent 89
	for range 2 {                         // a second run finds nothing left to do
		if err := h.s.Prune(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	for id, kept := range map[string]bool{old: false, recent: true, running: true} {
		if got := len(h.events(id)) == 1; got != kept {
			t.Errorf("session %s: events kept = %v, want %v", id, got, kept)
		}
		_, err := os.Stat(filepath.Join(h.data, "sessions", id))
		if kept && err != nil || !kept && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("session %s: folder: %v, want kept = %v", id, err, kept)
		}
		if h.lastSeq(id) != 1 {
			t.Errorf("session %s: the row changed", id)
		}
	}
}
