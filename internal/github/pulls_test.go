package github

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

type pullCall struct {
	args  []string
	stdin []byte
}

// pullStub answers with recorded output of gh and keeps what it was asked.
type pullStub struct {
	calls  []pullCall
	answer func(args []string) (string, error)
}

func (f *pullStub) gh() pullGH {
	do := func(stdin []byte, args []string) ([]byte, error) {
		f.calls = append(f.calls, pullCall{args: args, stdin: stdin})
		out, err := f.answer(args)
		return []byte(out), err
	}
	return pullGH{
		run: func(_ context.Context, stdin []byte, args ...string) ([]byte, error) { return do(stdin, args) },
		api: func(_ context.Context, endpoint string) ([]byte, error) { return do(nil, []string{"api", endpoint}) },
	}
}

func pullViewStub(view string) *pullStub {
	return &pullStub{answer: func(args []string) (string, error) {
		if args[0] == "api" {
			return `{"allow_merge_commit":false,"allow_squash_merge":true,"allow_rebase_merge":true}`, nil
		}
		return view, nil
	}}
}

func pullCode(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

const pullPlain = `{"number":42,"title":"Add \"limits\"","state":"OPEN","headRefName":"work/limits",` +
	`"baseRefName":"main","author":{"login":"asha"},"url":"https://github.com/o/r/pull/42",` +
	`"body":"<b>Plain</b> & *text*","headRefOid":"aaa111","statusCheckRollup":[],"reviews":[],"comments":[]}`

func TestF20_PullWithoutChecksMaps(t *testing.T) {
	f := pullViewStub(pullPlain)
	got, head, err := getPull(t.Context(), f.gh(), 42)
	if err != nil {
		t.Fatal(err)
	}
	want := PullDetail{
		Pull: Pull{
			Number: 42, Title: `Add "limits"`, State: "open", Head: "work/limits", Base: "main",
			Author: "asha", URL: "https://github.com/o/r/pull/42",
		},
		Body: "<b>Plain</b> & *text*", Checks: []Check{}, Reviews: []Review{}, Comments: []Comment{},
		MergeMethods: []string{"squash", "rebase"},
	}
	if !reflect.DeepEqual(got, want) || head != "aaa111" {
		t.Errorf("got %+v with head %q", got, head)
	}
	if args := f.calls[0].args; !slices.Equal(args, []string{"pr", "view", "42", "--json", pullViewFields}) {
		t.Errorf("args %q", args)
	}
}

func TestF20_DraftAndForkPullsMap(t *testing.T) {
	for name, view := range map[string]string{
		"draft": `{"number":7,"title":"WIP","state":"OPEN","isDraft":true,"headRefName":"work/wip","baseRefName":"main",` +
			`"author":{"login":"ben"},"url":"u","body":"","headRefOid":"b","statusCheckRollup":null,"reviews":[],"comments":[]}`,
		"fork": `{"number":8,"title":"Fix","state":"MERGED","isCrossRepository":true,"headRefName":"main","baseRefName":"main",` +
			`"author":{"login":"outsider"},"url":"u","body":"","headRefOid":"c","statusCheckRollup":[],` +
			`"reviews":[{"author":{"login":"ben"},"state":"APPROVED","body":"Looks good"}],` +
			`"comments":[{"author":{"login":"asha"},"body":"Thanks","createdAt":"2025-12-06T06:00:03Z"}]}`,
	} {
		got, _, err := getPull(t.Context(), pullViewStub(view).gh(), 7)
		if err != nil {
			t.Fatal(name, err)
		}
		if got.Checks == nil || len(got.Checks) != 0 {
			t.Errorf("%s: checks %v", name, got.Checks)
		}
		switch name {
		case "draft":
			if got.State != "open" || got.Author != "ben" {
				t.Errorf("draft: %+v", got)
			}
		case "fork":
			if got.State != "merged" || got.Head != "main" || got.Author != "outsider" {
				t.Errorf("fork: %+v", got)
			}
			if !slices.Equal(got.Reviews, []Review{{Author: "ben", State: "APPROVED", Body: "Looks good"}}) {
				t.Errorf("fork: reviews %+v", got.Reviews)
			}
			if !slices.Equal(got.Comments, []Comment{{Author: "asha", Body: "Thanks", TS: 1765000803000}}) {
				t.Errorf("fork: comments %+v", got.Comments)
			}
		}
	}
}

func TestF20_3_FailedCheckHasNameAndState(t *testing.T) {
	view := strings.Replace(pullPlain, `"statusCheckRollup":[]`, `"statusCheckRollup":[`+
		`{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"FAILURE"},`+
		`{"__typename":"CheckRun","name":"lint","status":"IN_PROGRESS","conclusion":""},`+
		`{"__typename":"CheckRun","name":"gate","status":"WAITING","conclusion":""},`+
		`{"__typename":"CheckRun","name":"new","status":"COMPLETED","conclusion":"SOMETHING_NEW"},`+
		`{"__typename":"StatusContext","context":"ci/external","state":"ERROR"},`+
		`{"__typename":"StatusContext","context":"ci/odd","state":"SOMETHING_NEW"}]`, 1)
	got, _, err := getPull(t.Context(), pullViewStub(view).gh(), 42)
	if err != nil {
		t.Fatal(err)
	}
	failed := "failure"
	want := []Check{
		{Name: "build", Status: "completed", Conclusion: &failed},
		{Name: "lint", Status: "in_progress"},
		{Name: "gate", Status: "pending"},
		{Name: "new", Status: "pending"},
		{Name: "ci/external", Status: "completed", Conclusion: &failed},
		{Name: "ci/odd", Status: "pending"},
	}
	if !reflect.DeepEqual(got.Checks, want) {
		t.Errorf("checks %+v", got.Checks)
	}
}

func TestF20_ListHasOpenFirstAndAtMost100(t *testing.T) {
	list := func(state string, n int) string {
		all := make([]string, n)
		for i := range all {
			all[i] = `{"number":` + strconv.Itoa(i+1) + `,"title":"t","state":"` + state + `","author":{"login":"a"}}`
		}
		return "[" + strings.Join(all, ",") + "]"
	}
	f := &pullStub{answer: func(args []string) (string, error) {
		if args[3] == "open" {
			return list("OPEN", 2), nil
		}
		return list("CLOSED", 200), nil
	}}
	got, err := listPulls(t.Context(), f.gh())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 100 || got[0].State != "open" || got[1].State != "open" || got[2].State != "closed" {
		t.Fatalf("%d pull requests", len(got))
	}
	want := []string{"pr", "list", "--state", "closed", "--limit", "98", "--json", pullListFields}
	if len(f.calls) != 2 || !slices.Equal(f.calls[1].args, want) {
		t.Errorf("calls %+v", f.calls)
	}
}

func TestF20_LargeBodiesFitOneFrame(t *testing.T) {
	long, _ := json.Marshal(strings.Repeat("é<\n", 40000))
	view := strings.Replace(pullPlain, `"<b>Plain</b> & *text*"`, string(long), 1)
	view = strings.Replace(view, `"comments":[]`,
		`"comments":[{"author":{"login":"a"},"body":`+string(long)+`,"createdAt":"2025-12-06T06:00:03Z"}]`, 1)
	got, _, err := getPull(t.Context(), pullViewStub(view).gh(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if n := pullSize(map[string]PullDetail{"pull_request": got}); n > maxPullResult {
		t.Errorf("%d bytes, over %d", n, maxPullResult)
	}
	if !strings.HasSuffix(got.Body, pullCutMark) || len(got.Comments) != 1 {
		t.Errorf("the description is not marked as cut, or %d comments", len(got.Comments))
	}
}

func TestF20_ReviewBodyArrivesUnchanged(t *testing.T) {
	body := "--approve \"quoted\" 'single'\nsecond line\r\n$(x) `y`\n"
	for event, flag := range map[string]string{"comment": "--comment", "approve": "--approve", "request_changes": "--request-changes"} {
		f := &pullStub{answer: func([]string) (string, error) { return "", nil }}
		if err := reviewPull(t.Context(), f.gh(), 3, event, body); err != nil {
			t.Fatal(event, err)
		}
		if len(f.calls) != 1 || !slices.Equal(f.calls[0].args, []string{"pr", "review", "3", flag, "--body-file", "-"}) {
			t.Fatalf("%s: calls %d", event, len(f.calls))
		}
		if string(f.calls[0].stdin) != body {
			t.Errorf("%s: the body changed", event)
		}
	}
}

func TestF20_ReviewRefusals(t *testing.T) {
	f := &pullStub{answer: func([]string) (string, error) { return "", nil }}
	for _, c := range []struct {
		number      int
		event, body string
	}{
		{3, "comment", ""},
		{3, "request_changes", " \n"},
		{3, "dismiss", "x"},
		{0, "approve", ""},
	} {
		if code := pullCode(reviewPull(t.Context(), f.gh(), c.number, c.event, c.body)); code != "invalid_argument" {
			t.Errorf("%+v: %q", c, code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("gh was run %d times", len(f.calls))
	}
	if err := reviewPull(t.Context(), f.gh(), 3, "approve", ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls[0].args, []string{"pr", "review", "3", "--approve"}) || f.calls[0].stdin != nil {
		t.Errorf("args %q", f.calls[0].args)
	}
}

func TestF20_MergeMatchesTheSeenHead(t *testing.T) {
	f := &pullStub{answer: func(args []string) (string, error) {
		if args[1] == "view" {
			return `{"state":"MERGED","mergeCommit":{"oid":"ddd"}}`, nil
		}
		return "", nil
	}}
	res, err := mergePull(t.Context(), f.gh(), 42, "squash", "aaa111")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Merged || res.SHA == nil || *res.SHA != "ddd" {
		t.Errorf("result %+v", res)
	}
	want := []string{"pr", "merge", "42", "--squash", "--match-head-commit", "aaa111"}
	if !slices.Equal(f.calls[0].args, want) {
		t.Errorf("args %q", f.calls[0].args)
	}
}

func TestF20_MergeOfChangedHeadIsConflict(t *testing.T) {
	for name, words := range map[string]string{
		"GitHub says so": "GraphQL: Head branch was modified. Review and try the merge again.",
		"the head moved": "The merge was refused.",
	} {
		f := &pullStub{answer: func(args []string) (string, error) {
			if args[1] == "merge" {
				return "", pullError("failed_precondition", words)
			}
			return `{"headRefOid":"bbb222"}`, nil
		}}
		_, err := mergePull(t.Context(), f.gh(), 42, "merge", "aaa111")
		if pullCode(err) != "conflict" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestF20_ProtectedBranchGivesGitHubsWords(t *testing.T) {
	refusal := pullError("failed_precondition", "At least 1 approving review is required by reviewers with write access.")
	f := &pullStub{answer: func(args []string) (string, error) {
		if args[1] == "merge" {
			return "", refusal
		}
		return `{"headRefOid":"aaa111"}`, nil
	}}
	_, err := mergePull(t.Context(), f.gh(), 42, "rebase", "aaa111")
	if !errors.Is(err, refusal) {
		t.Errorf("got %v", err)
	}
	for _, c := range f.calls {
		for _, a := range c.args {
			if a == "--admin" || a == "--auto" || a == "--delete-branch" {
				t.Errorf("used %s", a)
			}
		}
	}
}

func TestF20_MergeOfAnUnseenPullIsConflict(t *testing.T) {
	s := &Service{cfg: Config{Projects: func(context.Context, string) (Project, error) { return Project{}, nil }}}
	_, err := s.MergePull(t.Context(), "member", "project", 42, "merge")
	if pullCode(err) != "conflict" {
		t.Errorf("got %v", err)
	}
}
