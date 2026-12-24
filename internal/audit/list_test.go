package audit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/rpc"
)

const day = 24 * time.Hour

type principal struct{ role rpc.Role }

func (principal) Pairing() bool    { return false }
func (p principal) Role() rpc.Role { return p.role }
func (principal) Revoked() bool    { return false }

type answer struct {
	Result *struct {
		Entries []audit.Listed `json:"entries"`
	} `json:"result"`
	Error *struct {
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func call(t *testing.T, l *audit.Log, role rpc.Role, params string) answer {
	t.Helper()
	router := rpc.NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)))
	router.Register("audit.list", l.ListRPC)
	out := router.Serve(context.Background(), principal{role},
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"audit.list","params":`+params+`}`))
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}
	return a
}

func record(t *testing.T, l *audit.Log, e audit.Entry) {
	t.Helper()
	if err := l.Record(context.Background(), e); err != nil {
		t.Fatalf("Record: %v", err)
	}
}

func list(t *testing.T, l *audit.Log, f audit.Filter) []audit.Listed {
	t.Helper()
	got, err := l.List(context.Background(), f)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return got
}

func ids(entries []audit.Listed) []int64 {
	out := []int64{}
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return out
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

func insertOld(t *testing.T, db *sql.DB, at time.Time, n int) {
	t.Helper()
	for range n {
		exec(t, db, `INSERT INTO audit_log (ts, action) VALUES (?, 'device.pair')`, at.UnixMilli())
	}
}

func TestF28_3_aMemberAndAViewerGetPermissionDenied(t *testing.T) {
	l, _, _ := newLog(t)
	record(t, l, audit.Entry{Action: "device.pair"})
	for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember} {
		a := call(t, l, role, `{"before_id":null,"limit":50}`)
		if a.Error == nil || a.Error.Data.Code != "permission_denied" || a.Result != nil {
			t.Errorf("role %v: answer %+v, want permission_denied and no result", role, a)
		}
	}
	for _, role := range []rpc.Role{rpc.RoleAdmin, rpc.RoleOwner} {
		a := call(t, l, role, `{"before_id":null,"limit":50}`)
		if a.Error != nil || a.Result == nil || len(a.Result.Entries) != 1 {
			t.Errorf("role %v: answer %+v, want the one entry", role, a)
		}
	}
}

func TestF28_B_pagesHaveNoDoubleAndNoHoleWhileEntriesArrive(t *testing.T) {
	l, _, _ := newLog(t)
	for range 25 {
		record(t, l, audit.Entry{Action: "device.pair"})
	}
	var seen []int64
	var before *int64
	for {
		page := list(t, l, audit.Filter{BeforeID: before, Limit: 10})
		if len(page) == 0 {
			break
		}
		seen = append(seen, ids(page)...)
		last := page[len(page)-1].ID
		before = &last
		record(t, l, audit.Entry{Action: "device.revoke"})
		if len(seen) > 40 {
			t.Fatal("paging does not end")
		}
	}
	want := []int64{}
	for id := int64(25); id >= 1; id-- {
		want = append(want, id)
	}
	if !slices.Equal(seen, want) {
		t.Errorf("paged ids %v, want %v", seen, want)
	}
}

func TestF28_B_limitOutsideTheRangeMeansTheLargestPage(t *testing.T) {
	l, _, _ := newLog(t)
	for range 201 {
		record(t, l, audit.Entry{Action: "device.pair"})
	}
	for limit, want := range map[int]int{-1: 200, 0: 200, 1: 1, 200: 200, 201: 200} {
		if n := len(list(t, l, audit.Filter{Limit: limit})); n != want {
			t.Errorf("limit %d: %d entries, want %d", limit, n, want)
		}
	}
}

func TestF28_B_filtersByMemberActionAndTime(t *testing.T) {
	l, _, clk := newLog(t)
	record(t, l, audit.Entry{MemberID: "m1", Action: "env.set"})         // 1
	record(t, l, audit.Entry{MemberID: "m2", Action: "env.reveal"})      // 2
	record(t, l, audit.Entry{MemberID: "m1", Action: "environment.set"}) // 3
	clk.Advance(time.Hour)
	cut := clk.Now().UnixMilli()
	record(t, l, audit.Entry{MemberID: "m1", Action: "env.set"}) // 4
	cases := []struct {
		name string
		f    audit.Filter
		want []int64
	}{
		{"member", audit.Filter{MemberID: "m1"}, []int64{4, 3, 1}},
		{"exact action", audit.Filter{Action: "env.set"}, []int64{4, 1}},
		{"prefix", audit.Filter{Action: "env."}, []int64{4, 2, 1}},
		{"no dot is not a prefix", audit.Filter{Action: "env"}, []int64{}},
		{"wildcards are plain text", audit.Filter{Action: "%."}, []int64{}},
		{"before a time", audit.Filter{BeforeTS: cut}, []int64{3, 2, 1}},
		{"all together", audit.Filter{MemberID: "m1", Action: "env.", BeforeTS: cut}, []int64{1}},
	}
	for _, c := range cases {
		if got := ids(list(t, l, c.f)); !slices.Equal(got, c.want) {
			t.Errorf("%s: ids %v, want %v", c.name, got, c.want)
		}
	}
}

func TestF28_B_namesAreTheCurrentOnesAndStayAfterARemoval(t *testing.T) {
	l, db, _ := newLog(t)
	exec(t, db, `INSERT INTO members (id, display_name, role, created_at) VALUES ('m1', 'Old name', 'member', 1)`)
	exec(t, db, `INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES ('d1', 'm1', 'Phone', 'ios', zeroblob(32), x'01', x'02', 1)`)
	record(t, l, audit.Entry{MemberID: "m1", DeviceID: "d1", Action: "env.set", Target: "key"})
	record(t, l, audit.Entry{Action: "server.update"})
	exec(t, db, `UPDATE members SET display_name = 'New name', removed_at = 2 WHERE id = 'm1'`)
	exec(t, db, `UPDATE devices SET revoked_at = 2 WHERE id = 'd1'`)

	got := list(t, l, audit.Filter{})
	if len(got) != 2 {
		t.Fatalf("%d entries, want 2", len(got))
	}
	if e := got[1]; e.Member == nil || *e.Member != "New name" || e.Device == nil || *e.Device != "Phone" || e.Target == nil || *e.Target != "key" {
		t.Errorf("entry of the removed member has the wrong names or target: %+v", e)
	}
	if e := got[0]; e.Member != nil || e.Device != nil || e.Target != nil {
		t.Errorf("entry without member, device and target: %+v, want nulls", e)
	}
}

func TestF28_B_aLargePageEndsEarlyAndTheNextOneContinues(t *testing.T) {
	l, _, _ := newLog(t)
	for range 200 {
		record(t, l, audit.Entry{Action: "env.set", Target: strings.Repeat("t", 512)})
	}
	first := call(t, l, rpc.RoleOwner, `{"before_id":null,"limit":200}`)
	if first.Result == nil {
		t.Fatalf("first page: %+v", first)
	}
	n := len(first.Result.Entries)
	if n == 0 || n >= 200 {
		t.Fatalf("first page holds %d entries, want some and fewer than 200", n)
	}
	last := first.Result.Entries[n-1].ID
	next := call(t, l, rpc.RoleOwner, `{"before_id":`+strconv.FormatInt(last, 10)+`,"limit":200}`)
	if next.Result == nil || len(next.Result.Entries) == 0 || next.Result.Entries[0].ID != last-1 {
		t.Errorf("the next page does not start at id %d", last-1)
	}
}

func TestF28_B_pruneRemovesAn366DayOldEntryAndKeepsOneOf364Days(t *testing.T) {
	l, db, clk := newLog(t)
	record(t, l, audit.Entry{Action: "device.pair"})
	clk.Advance(2 * day)
	record(t, l, audit.Entry{Action: "device.revoke"})
	clk.Advance(364 * day)

	n, err := l.Prune(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Prune = %d, %v, want 1 and no error", n, err)
	}
	got := list(t, l, audit.Filter{})
	if len(got) != 1 || got[0].Action != "device.revoke" || rows(t, db) != 1 {
		t.Errorf("left %+v, want only the 364 day old entry", got)
	}
}

func TestF28_B_pruneTakesAsManyStepsAsItNeeds(t *testing.T) {
	l, db, clk := newLog(t)
	insertOld(t, db, clk.Now().Add(-366*day), 1201)
	record(t, l, audit.Entry{Action: "device.pair"})
	n, err := l.Prune(context.Background())
	if err != nil || n != 1201 {
		t.Fatalf("Prune = %d, %v, want 1201 and no error", n, err)
	}
	if left := rows(t, db); left != 1 {
		t.Errorf("%d entries left, want 1", left)
	}
}

func TestF28_B_pruneReportsAFailure(t *testing.T) {
	l, db, _ := newLog(t)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := l.Prune(context.Background()); err == nil {
		t.Error("Prune on a closed database succeeded, want an error")
	}
}

func waitForRows(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for rows(t, db) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d entries, want %d", rows(t, db), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestF28_B_retentionRunsAtStartThenDailyAndStops(t *testing.T) {
	l, db, clk := newLog(t)
	insertOld(t, db, clk.Now().Add(-366*day), 1)
	ctx, cancel := context.WithCancel(context.Background())
	wait := l.StartRetention(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer func() { cancel(); wait() }()
	waitForRows(t, db, 0)

	insertOld(t, db, clk.Now().Add(-366*day), 1)
	clk.Advance(day)
	waitForRows(t, db, 0)
}

func exportLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		var m map[string]any
		if !json.Valid([]byte(line)) || json.Unmarshal([]byte(line), &m) != nil {
			t.Fatalf("line %d is not a JSON object", len(lines)+1)
		}
		lines = append(lines, m)
	}
	return lines
}

func TestF28_B_everyExportedLineIsValidJSONOldestFirst(t *testing.T) {
	l, _, _ := newLog(t)
	record(t, l, audit.Entry{Action: "env.set", Target: "a \"quoted\"\nsecond line <&>\u2028", Detail: map[string]string{"count": "1"}})
	record(t, l, audit.Entry{Action: "server.update"})
	var out strings.Builder
	if err := l.Export(context.Background(), &out, time.Time{}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	lines := exportLines(t, out.String())
	var actions []string
	for _, m := range lines {
		for _, k := range []string{"id", "ts", "member", "device", "action", "target", "detail"} {
			if _, ok := m[k]; !ok {
				t.Errorf("a line has no %q", k)
			}
		}
		action, _ := m["action"].(string)
		actions = append(actions, action)
	}
	if want := []string{"env.set", "server.update", "audit.export"}; !slices.Equal(actions, want) {
		t.Errorf("actions %v, want %v", actions, want)
	}
}

func TestF28_B_exportStartsAtTheDateAndIsItselfRecorded(t *testing.T) {
	l, db, clk := newLog(t)
	insertOld(t, db, clk.Now().Add(-30*day), 1)
	record(t, l, audit.Entry{Action: "server.update"})
	since := clk.Now().UTC().Format(time.DateOnly)
	params, err := json.Marshal(audit.ExportParams{Since: since})
	if err != nil {
		t.Fatalf("encode params: %v", err)
	}
	res, err := l.CtlExportLog(context.Background(), params)
	if err != nil {
		t.Fatalf("CtlExportLog: %v", err)
	}
	result, ok := res.(audit.ExportResult)
	if !ok {
		t.Fatalf("result is %T", res)
	}
	lines := exportLines(t, result.Lines)
	if len(lines) != 2 || lines[0]["action"] != "server.update" || lines[1]["action"] != "audit.export" || lines[1]["target"] != since {
		t.Errorf("exported %v, want server.update and then audit.export", lines)
	}
}

func TestF28_B_exportRefusesABadDateAndRecordsNothing(t *testing.T) {
	l, db, _ := newLog(t)
	for _, since := range []string{"yesterday", "2026-13-01", "01.02.2026"} {
		_, err := l.CtlExportLog(context.Background(), json.RawMessage(`{"since":"`+since+`"}`))
		if err == nil || !strings.Contains(err.Error(), "invalid_argument") {
			t.Errorf("since %q: error %v, want invalid_argument", since, err)
		}
	}
	if n := rows(t, db); n != 0 {
		t.Errorf("%d entries, want none", n)
	}
}

func TestF28_B_exportWritesNothingWhenItCannotRecord(t *testing.T) {
	l, db, _ := newLog(t)
	record(t, l, audit.Entry{Action: "device.pair"})
	exec(t, db, `CREATE TRIGGER no_insert BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'no'); END`)
	var out strings.Builder
	if err := l.Export(context.Background(), &out, time.Time{}); err == nil {
		t.Error("Export succeeded without its entry")
	}
	if out.Len() != 0 {
		t.Errorf("Export wrote %d bytes, want none", out.Len())
	}
}
