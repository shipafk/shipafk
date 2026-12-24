package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// eventsConnKey carries the grants of the calling connection in the context of a call, as
// the served connection does in the daemon.
type eventsConnKey struct{}

func eventsGrant(ctx context.Context, kind, ref string) error {
	g, ok := ctx.Value(eventsConnKey{}).(*conn.Grants)
	if !ok {
		return errors.New("not a connection")
	}
	g.Add(kind, ref)
	return nil
}

// newEventsHarness serves the event methods and returns a session to fill.
func newEventsHarness(t *testing.T, mods ...func(*Config)) (*rpcHarness, string) {
	t.Helper()
	all := append([]func(*Config){func(c *Config) { c.Grant = eventsGrant }}, mods...)
	h := newRPCHarness(t, nil, all...)
	h.s.RegisterEventMethods(h.router)
	return h, h.seed(1, storeProject, "ended", "events", 1)
}

func (h *rpcHarness) add(sessionID, kind string, payload any) int64 {
	h.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatal(err)
	}
	seq, err := h.s.Append(context.Background(), sessionID, agent.Event{Kind: kind, Payload: raw})
	if err != nil {
		h.t.Fatal(err)
	}
	return seq
}

// eventsPage reads one page. The whole answer must fit one frame and its result the schema.
func (h *rpcHarness) eventsPage(sessionID, direction string, from int64, limit int) ([]int64, int64) {
	h.t.Helper()
	raw := h.serve("viewer", "session.events", map[string]any{"session_id": sessionID, direction: from, "limit": limit})
	if len(raw) > frameMax {
		h.t.Fatalf("the answer has %d bytes, more than a frame", len(raw))
	}
	a := decodeInto[rpcAnswer](h.t, raw)
	if a.Error != nil {
		h.t.Fatalf("session.events: %s", a.code())
	}
	if err := h.results.Validate("session.events.result", a.Result); err != nil {
		h.t.Errorf("the result does not fit the schema: %v", err)
	}
	res := decodeInto[eventsResult](h.t, a.Result)
	seqs := []int64{}
	for _, e := range res.Events {
		if e.SessionID != sessionID {
			h.t.Fatal("an event of another session")
		}
		seqs = append(seqs, e.Seq)
	}
	return seqs, res.LastSeq
}

func seqRange(from, to int64) []int64 {
	out := []int64{}
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

func TestF14_3_lastHundredFirstThenBackWithoutGaps(t *testing.T) {
	h, id := newEventsHarness(t)
	for i := range 300 {
		h.add(id, "assistant_message", map[string]any{"text": fmt.Sprintf("message %d", i)})
	}

	got, last := h.eventsPage(id, "before_seq", 301, 100)
	if last != 300 || !slices.Equal(got, seqRange(201, 300)) {
		t.Fatalf("first load: %d events, last_seq %d", len(got), last)
	}
	all := got
	for all[0] > 1 {
		page, _ := h.eventsPage(id, "before_seq", all[0], 100)
		if len(page) == 0 || page[len(page)-1] != all[0]-1 {
			t.Fatalf("the page below %d does not join it", all[0])
		}
		all = append(page, all...)
	}
	if !slices.Equal(all, seqRange(1, 300)) {
		t.Errorf("paging back gave %d numbers, want 1 to 300 once each", len(all))
	}
	if page, _ := h.eventsPage(id, "before_seq", 1, 100); len(page) != 0 {
		t.Errorf("below the first event: %v", page)
	}
	if page, _ := h.eventsPage(id, "before_seq", 0, 100); len(page) != 0 {
		t.Errorf("before 0: %v", page)
	}
}

func TestF14_eventsAfterGiveTheNextOnes(t *testing.T) {
	h, id := newEventsHarness(t)
	for range 250 {
		h.add(id, "assistant_message", map[string]any{"text": "x"})
	}
	for _, c := range []struct {
		after    int64
		limit    int
		from, to int64
	}{
		{0, 1, 1, 1},
		{120, 100, 121, 220},
		{0, 1000, 1, 200},
		{249, 200, 250, 250},
		{250, 200, 251, 250},
	} {
		got, last := h.eventsPage(id, "after_seq", c.after, c.limit)
		if last != 250 || !slices.Equal(got, seqRange(c.from, c.to)) {
			t.Errorf("after %d, limit %d: %d events, last_seq %d", c.after, c.limit, len(got), last)
		}
	}
}

func TestF14_eventsPageOfLargeEventsFitsOneFrame(t *testing.T) {
	h, id := newEventsHarness(t)
	for range 10 {
		h.add(id, "assistant_message", map[string]any{"text": strings.Repeat("a", 16*1024-20)})
	}

	var forward []int64
	for after := int64(0); after < 10; after = forward[len(forward)-1] {
		page, _ := h.eventsPage(id, "after_seq", after, 200)
		if len(page) == 0 || len(page) >= 10 {
			t.Fatalf("after %d: %d events", after, len(page))
		}
		forward = append(forward, page...)
	}
	if !slices.Equal(forward, seqRange(1, 10)) {
		t.Errorf("forward: %v", forward)
	}

	var back []int64
	for before := int64(11); before > 1; before = back[0] {
		page, _ := h.eventsPage(id, "before_seq", before, 200)
		if len(page) == 0 || page[len(page)-1] != before-1 {
			t.Fatalf("before %d: %v", before, page)
		}
		back = append(page, back...)
	}
	if !slices.Equal(back, seqRange(1, 10)) {
		t.Errorf("backward: %v", back)
	}
}

// openBlob calls session.event.blob on the connection with grants.
func (h *rpcHarness) openBlob(grants *conn.Grants, who, sessionID string, seq int64, field string) (eventBlobResult, string) {
	h.t.Helper()
	h.n++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session.event.blob","params":{"session_id":%q,"seq":%d,"field":%q}}`,
		h.n, sessionID, seq, field)
	ctx := context.WithValue(context.Background(), eventsConnKey{}, grants)
	a := decodeInto[rpcAnswer](h.t, h.router.Serve(ctx, rpcCallers[who], []byte(msg)))
	if a.Error != nil {
		return eventBlobResult{}, a.code()
	}
	if err := h.results.Validate("session.event.blob.result", a.Result); err != nil {
		h.t.Errorf("the result does not fit the schema: %v", err)
	}
	return decodeInto[eventBlobResult](h.t, a.Result), ""
}

// noOtherBlob is the other owner of the blob channel; an event blob never reaches it.
func noOtherBlob(context.Context, string, io.Writer) error {
	return errors.New("sent to the other owner")
}

func finished(output string) map[string]any {
	return map[string]any{
		"tool_use_id": "t1", "ok": true, "duration_ms": 1, "summary": map[string]any{},
		"diff": nil, "output": output, "truncated": false,
	}
}

func TestF14_eventBlobIsTheWholeFieldOnce(t *testing.T) {
	ctx := context.Background()
	h, id := newEventsHarness(t)
	output := strings.Repeat("line <&> é \"quoted\"\n", 30_000) // more than two chunks
	input, err := json.Marshal(map[string]any{"command": strings.Repeat("c", 40_000), "n": 12345678901234567})
	if err != nil {
		t.Fatal(err)
	}
	outSeq := h.add(id, "tool_finished", finished(output))
	inSeq := h.add(id, "tool_started", map[string]any{"tool_use_id": "t2", "tool": "shell", "input": json.RawMessage(input)})

	send := BlobRoutes(noOtherBlob)
	for _, c := range []struct {
		seq   int64
		field string
		want  string
	}{{outSeq, "output", output}, {inSeq, "input", string(input)}} {
		grants := conn.NewGrants()
		res, code := h.openBlob(grants, "viewer", id, c.seq, c.field)
		if code != "" {
			t.Fatalf("%s: %s", c.field, code)
		}
		if res.Size != int64(len(c.want)) {
			t.Errorf("%s: size %d, want %d", c.field, res.Size, len(c.want))
		}
		if conn.NewGrants().Allow("blob", res.Blob) {
			t.Errorf("%s: another connection may open the blob", c.field)
		}
		if !grants.Allow("blob", res.Blob) {
			t.Fatalf("%s: the calling connection has no grant", c.field)
		}
		if grants.Allow("blob", res.Blob) {
			t.Errorf("%s: the grant admits a second open", c.field)
		}
		var got bytes.Buffer
		if err := send(ctx, res.Blob, &got); err != nil {
			t.Fatalf("%s: %v", c.field, err)
		}
		if got.String() != c.want {
			t.Errorf("%s: the blob has %d bytes and differs from the original", c.field, got.Len())
		}
		var again bytes.Buffer
		if err := send(ctx, res.Blob, &again); !errors.Is(err, errEventBlobChannel) || again.Len() != 0 {
			t.Errorf("%s: a second use gave %d bytes", c.field, again.Len())
		}
	}
}

func TestF14_eventBlobRefusals(t *testing.T) {
	h, id := newEventsHarness(t)
	long := strings.Repeat("o", 40_000)
	cut := h.add(id, "tool_finished", finished(long))
	short := h.add(id, "tool_finished", finished("short"))
	message := h.add(id, "assistant_message", map[string]any{"text": "hello"})
	other := h.seed(2, storeProject, "ended", "another", 1)
	grants := conn.NewGrants()

	for _, c := range []struct {
		name, who, session string
		seq                int64
		field, code        string
	}{
		{"wrong field", "viewer", id, cut, "input", "not_found"},
		{"unknown field", "viewer", id, cut, "summary", "invalid_argument"},
		{"not cut", "viewer", id, short, "output", "not_found"},
		{"no such field", "viewer", id, message, "output", "not_found"},
		{"no such event", "viewer", id, 99, "output", "not_found"},
		{"event of another session", "viewer", other, cut, "output", "not_found"},
		{"no access to the project", "outsider", id, cut, "output", "permission_denied"},
	} {
		if _, code := h.openBlob(grants, c.who, c.session, c.seq, c.field); code != c.code {
			t.Errorf("%s: code %q, want %q", c.name, code, c.code)
		}
	}
}

func TestF14_eventBlobWorksForFiveMinutes(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h, id := newEventsHarness(t, func(c *Config) { c.Clock = clk })
	seq := h.add(id, "tool_finished", finished(strings.Repeat("o", 40_000)))
	send := BlobRoutes(noOtherBlob)
	for _, c := range []struct {
		wait time.Duration
		ok   bool
	}{{5 * time.Minute, true}, {5*time.Minute + time.Second, false}} {
		res, code := h.openBlob(conn.NewGrants(), "viewer", id, seq, "output")
		if code != "" {
			t.Fatal(code)
		}
		clk.Advance(c.wait)
		var got bytes.Buffer
		err := send(context.Background(), res.Blob, &got)
		if (err == nil) != c.ok || (got.Len() > 0) != c.ok {
			t.Errorf("after %v: %d bytes, error %v", c.wait, got.Len(), err)
		}
	}
}

func TestF14_blobRoutesLeaveOtherIdsToTheirOwner(t *testing.T) {
	var asked []string
	send := BlobRoutes(func(_ context.Context, ref string, _ io.Writer) error {
		asked = append(asked, ref)
		return nil
	})
	const file = "b_01J0000000000000000000000A"
	if err := send(context.Background(), file, io.Discard); err != nil {
		t.Fatal(err)
	}
	unknown := eventBlobPrefix + strings.Repeat("0", 25)
	if err := send(context.Background(), unknown, io.Discard); !errors.Is(err, errEventBlobChannel) {
		t.Errorf("an unknown event blob: %v", err)
	}
	if !slices.Equal(asked, []string{file}) {
		t.Errorf("the other owner was asked for %v", asked)
	}
}

func TestF14_eventMethodsNeedTheSwitch(t *testing.T) {
	h, id := newEventsHarness(t, func(c *Config) { c.Features = nil })
	h.refused("viewer", "session.events", map[string]any{"session_id": id, "after_seq": 0, "limit": 10}, "unavailable")
	if _, code := h.openBlob(conn.NewGrants(), "viewer", id, 1, "output"); code != "unavailable" {
		t.Errorf("session.event.blob: code %q", code)
	}
}
