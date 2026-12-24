package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
)

const runsSecret = "fake-known-value-4711"

type runsNotifier struct{}

func (runsNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// runsStub stands in for gh. It answers by the kind of call and records the arguments.
type runsStub struct {
	calls             [][]string
	list, view, log   string
	viewErr, logErr   error
	rerunErr, listErr error
}

func (g *runsStub) run(_ context.Context, memberID, dir string, args ...string) ([]byte, error) {
	if memberID != "member" || dir != "/project" {
		return nil, errors.New("wrong member or folder")
	}
	g.calls = append(g.calls, args)
	switch {
	case args[1] == "list":
		return []byte(g.list), g.listErr
	case args[1] == "rerun":
		return nil, g.rerunErr
	case slices.Contains(args, "--log-failed"):
		return []byte(g.log), g.logErr
	}
	return []byte(g.view), g.viewErr
}

func newRunsService(t *testing.T) *Service {
	t.Helper()
	masker := redact.New()
	masker.SetSource("test", func(context.Context, string, string) []string { return []string{runsSecret} })
	s, err := New(Config{
		Projects: func(_ context.Context, id string) (Project, error) {
			if id != "project" {
				return Project{}, sql.ErrNoRows
			}
			return Project{ID: id, Dir: "/project"}, nil
		},
		Env:      func(context.Context, string) (map[string]string, error) { return nil, nil },
		Notifier: runsNotifier{},
		Masker:   masker,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runsView(status, conclusion string) string {
	return fmt.Sprintf(`{"databaseId":7,"name":"Add a thing","workflowName":"CI","status":%q,"conclusion":%q,"jobs":[
		{"databaseId":10,"name":"lint","conclusion":"success","steps":[]},
		{"databaseId":11,"name":"test","conclusion":"failure","steps":[
			{"name":"checkout","conclusion":"success"},{"name":"go test","conclusion":"failure"}]},
		{"databaseId":12,"name":"build","conclusion":"failure","steps":[]}]}`, status, conclusion)
}

func runsLine(text string) string {
	return "test\tgo test\t2026-01-02T03:04:05.1234567Z " + text + "\n"
}

func runsCode(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

func TestF20_runsInEveryStateMapToTheSchema(t *testing.T) {
	states := []struct{ status, conclusion string }{
		{"queued", ""}, {"requested", ""}, {"waiting", ""}, {"pending", ""}, {"in_progress", ""},
		{"completed", "success"}, {"completed", "failure"}, {"completed", "cancelled"},
		{"completed", "skipped"}, {"completed", "neutral"}, {"completed", "timed_out"},
		{"completed", "action_required"}, {"completed", "stale"}, {"completed", "startup_failure"},
	}
	var items []string
	for i, st := range states {
		items = append(items, fmt.Sprintf(
			`{"databaseId":%d,"workflowName":"CI","status":%q,"conclusion":%q,"createdAt":"2026-01-01T00:00:%02dZ"}`,
			i+1, st.status, st.conclusion, i))
	}
	gh := &runsStub{list: "[" + strings.Join(items, ",") + "]"}
	runs, err := newRunsService(t).listRuns(t.Context(), gh.run, "member", "project", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != len(states) {
		t.Fatalf("got %d runs, want %d", len(runs), len(states))
	}
	for i, r := range runs {
		st := states[len(states)-1-i] // newest first
		if r.ID != int64(len(states)-i) || r.Name != "CI" || r.Status != st.status {
			t.Errorf("run %d is %+v", i, r)
		}
		if st.conclusion == "" && r.Conclusion != nil || st.conclusion != "" && (r.Conclusion == nil || *r.Conclusion != st.conclusion) {
			t.Errorf("run %d has the wrong conclusion", i)
		}
	}
	raw, err := json.Marshal(runs[len(runs)-1])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"id":1,"name":"CI","status":"queued","conclusion":null}`; string(raw) != want {
		t.Errorf("got %s, want %s", raw, want)
	}
	if slices.Contains(gh.calls[0], "--branch") {
		t.Error("a branch was asked for")
	}
}

func TestF20_runsListFiltersByBranchAndStopsAt50(t *testing.T) {
	items := make([]string, 60)
	for i := range items {
		items[i] = fmt.Sprintf(`{"databaseId":%d,"status":"queued"}`, i+1)
	}
	gh := &runsStub{list: "[" + strings.Join(items, ",") + "]"}
	s := newRunsService(t)
	runs, err := s.listRuns(t.Context(), gh.run, "member", "project", "-odd branch")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 50 || runs[0].ID != 60 {
		t.Errorf("got %d runs", len(runs))
	}
	args := gh.calls[0]
	if i := slices.Index(args, "--branch"); i < 0 || args[i+1] != "-odd branch" {
		t.Errorf("arguments are %q", args)
	}
	if i := slices.Index(args, "--limit"); i < 0 || args[i+1] != "50" {
		t.Errorf("arguments are %q", args)
	}
}

func TestF20_runsFailures(t *testing.T) {
	s := newRunsService(t)
	refused := &rpc.Error{Code: -32000, DataCode: "integration_missing", Message: "Not connected."}

	if _, err := s.listRuns(t.Context(), (&runsStub{listErr: refused}).run, "member", "project", ""); !errors.Is(err, refused) {
		t.Errorf("list: %v", err)
	}
	if _, err := s.listRuns(t.Context(), (&runsStub{list: "no"}).run, "member", "project", ""); err == nil {
		t.Error("list: an unreadable answer is not an error")
	}
	if _, err := s.getRun(t.Context(), (&runsStub{viewErr: refused}).run, "member", "project", 7); !errors.Is(err, refused) {
		t.Errorf("get: %v", err)
	}
	gh := &runsStub{}
	if _, err := s.getRun(t.Context(), gh.run, "member", "other", 7); runsCode(err) != "not_found" {
		t.Errorf("unknown project: %v", err)
	}
	if _, err := s.getRun(t.Context(), gh.run, "member", "project", -1); runsCode(err) != "invalid_argument" {
		t.Errorf("negative run: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Error("gh was started")
	}
	gh = &runsStub{view: runsView("completed", "failure"), logErr: &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "No network."}}
	if _, err := s.getRun(t.Context(), gh.run, "member", "project", 7); runsCode(err) != "unavailable" {
		t.Errorf("log without a network: %v", err)
	}
}

func TestF20_runsLogOf100000LinesGives200(t *testing.T) {
	var log strings.Builder
	for i := range 100_000 {
		log.WriteString(runsLine(fmt.Sprintf("line %d", i)))
	}
	gh := &runsStub{view: runsView("completed", "failure"), log: log.String()}
	run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
	if err != nil {
		t.Fatal(err)
	}
	if run.LogTail == nil {
		t.Fatal("no log")
	}
	lines := strings.Split(*run.LogTail, "\n")
	if len(lines) != 200 || lines[0] != "line 99800" || lines[199] != "line 99999" {
		t.Errorf("got %d lines", len(lines))
	}
	if run.Job != "test" || run.Step != "go test" {
		t.Errorf("job %q, step %q", run.Job, run.Step)
	}
	want := []string{"run", "view", "--job", "11", "--log-failed"}
	if !slices.Equal(gh.calls[len(gh.calls)-1], want) {
		t.Errorf("arguments are %q", gh.calls[len(gh.calls)-1])
	}
}

func TestF20_runsLogTailStaysWithinItsSize(t *testing.T) {
	for name, line := range map[string]string{
		"plain":   strings.Repeat("é", 500),
		"escaped": strings.Repeat("<", 500),
		"oneLine": strings.Repeat("x", 100_000),
	} {
		log := runsLine(line)
		if name != "oneLine" {
			log = strings.Repeat(log, 200)
		}
		gh := &runsStub{view: runsView("completed", "failure"), log: log}
		run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
		if err != nil || run.LogTail == nil {
			t.Fatalf("%s: no log: %v", name, err)
		}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(*run.LogTail) == 0 || len(*run.LogTail) > 32<<10 || len(raw) > 61_000 {
			t.Errorf("%s: %d bytes, %d encoded", name, len(*run.LogTail), len(raw))
		}
		if name != "oneLine" && !strings.HasPrefix(*run.LogTail, line) {
			t.Errorf("%s: the first line is cut", name)
		}
	}
}

func TestF20_runsTailHasNoColourCodesStampsOrSecrets(t *testing.T) {
	log := "test\tgo test\t\ufeff2026-01-02T03:04:05Z first\r\n" +
		runsLine("\x1b[36;1mcoloured\x1b[0m") +
		runsLine("value="+runsSecret) +
		runsLine("split="+runsSecret[:5]+"\x1b[31m"+runsSecret[5:])
	gh := &runsStub{view: runsView("completed", "failure"), log: log}
	run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
	if err != nil || run.LogTail == nil {
		t.Fatalf("no log: %v", err)
	}
	if strings.Contains(*run.LogTail, runsSecret) || strings.Contains(FixPrompt(run), runsSecret) {
		t.Fatal("the known value is still there")
	}
	if want := "first\ncoloured\nvalue=••••\nsplit=••••"; *run.LogTail != want {
		t.Error("the tail is not cleaned as expected")
	}
}

func TestF20_runsTailThatCannotBeMaskedIsDropped(t *testing.T) {
	s := newRunsService(t)
	// A source that never answers leaves the masker unable to say what is secret.
	s.cfg.Masker.SetSource("broken", func(context.Context, string, string) []string { panic("no answer") })
	gh := &runsStub{view: runsView("completed", "failure"), log: runsLine("some output")}
	run, err := s.getRun(t.Context(), gh.run, "member", "project", 7)
	if err != nil {
		t.Fatal(err)
	}
	if run.LogTail != nil {
		t.Error("an unmasked tail was returned")
	}
}

func TestF20_3_runsFixPromptHasTheFailingJobsTail(t *testing.T) {
	gh := &runsStub{view: runsView("completed", "failure"), log: runsLine("--- FAIL: TestThing") + runsLine("exit status 1")}
	run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
	if err != nil {
		t.Fatal(err)
	}
	prompt := FixPrompt(run)
	for _, want := range []string{"Workflow: CI\n", "Job: test\n", "Step: go test\n", "--- FAIL: TestThing\nexit status 1\n"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt does not have %q", want)
		}
	}
}

func TestF20_runsExpiredLogsAreNotAnError(t *testing.T) {
	for _, gone := range []error{
		&rpc.Error{Code: -32000, DataCode: "not_found", Message: "Not found."},
		errors.New("failed to get run log: log not found"),
		errors.New("failed to get run log: HTTP 410: Gone"),
	} {
		gh := &runsStub{view: runsView("completed", "failure"), logErr: gone}
		run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
		if err != nil {
			t.Fatal(err)
		}
		if run.LogTail == nil || *run.LogTail != runLogExpired {
			t.Errorf("%v: the answer does not say that the log is gone", gone)
		}
		if !strings.Contains(FixPrompt(run), runLogExpired) {
			t.Errorf("%v: the prompt does not say that the log is gone", gone)
		}
	}
}

func TestF20_runsOnlyFailedRunsHaveALog(t *testing.T) {
	for _, st := range []struct{ status, conclusion string }{
		{"in_progress", ""}, {"completed", "success"}, {"completed", "cancelled"},
	} {
		gh := &runsStub{view: runsView(st.status, st.conclusion)}
		run, err := newRunsService(t).getRun(t.Context(), gh.run, "member", "project", 7)
		if err != nil {
			t.Fatal(err)
		}
		if run.LogTail != nil || len(gh.calls) != 1 {
			t.Errorf("%s %s: a log was read", st.status, st.conclusion)
		}
	}
}

func TestF20_runsRerun(t *testing.T) {
	s := newRunsService(t)
	for conclusion, want := range map[string][]string{
		"failure":   {"run", "rerun", "7", "--failed"},
		"timed_out": {"run", "rerun", "7", "--failed"},
		"success":   {"run", "rerun", "7"},
		"cancelled": {"run", "rerun", "7"},
	} {
		gh := &runsStub{view: runsView("completed", conclusion)}
		if err := s.rerun(t.Context(), gh.run, "member", "project", 7); err != nil {
			t.Fatal(err)
		}
		if got := gh.calls[len(gh.calls)-1]; !slices.Equal(got, want) {
			t.Errorf("%s: arguments are %q", conclusion, got)
		}
	}
	for _, status := range []string{"queued", "requested", "waiting", "pending", "in_progress"} {
		gh := &runsStub{view: runsView(status, "")}
		if err := s.rerun(t.Context(), gh.run, "member", "project", 7); runsCode(err) != "failed_precondition" {
			t.Errorf("%s: %v", status, err)
		}
		if len(gh.calls) != 1 {
			t.Errorf("%s: the run was started again", status)
		}
	}
	refused := &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "GitHub refused."}
	gh := &runsStub{view: runsView("completed", "success"), rerunErr: refused}
	if err := s.rerun(t.Context(), gh.run, "member", "project", 7); !errors.Is(err, refused) {
		t.Errorf("refused: %v", err)
	}
}
