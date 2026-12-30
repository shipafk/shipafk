package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const reviewFiles = `[
 {"filename":"src/a.go","status":"modified","additions":2,"deletions":1,"patch":"@@ -1,2 +1,3 @@\n ctx\n-old\n+new\n+more\n\\ No newline at end of file"},
 {"filename":"b.go","previous_filename":"a/b.go","status":"renamed","additions":0,"deletions":0},
 {"filename":"logo.png","status":"added","additions":0,"deletions":0},
 {"filename":"gen.go","status":"added","additions":90000,"deletions":0}]`

func reviewStub(files string) *pullStub {
	return &pullStub{answer: func(args []string) (string, error) {
		switch {
		case args[0] == "pr":
			return `{"headRefOid":"aaa111"}`, nil
		case strings.Contains(args[1], "/files"):
			return files, nil
		}
		return "", errors.New("unexpected call: " + strings.Join(args, " "))
	}}
}

func TestF40_pullFilesHoldTheirDiffs(t *testing.T) {
	f := reviewStub(reviewFiles)
	got, err := pullFiles(t.Context(), f.gh(), 42, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	want := `{"head_sha":"aaa111","files":[` +
		`{"path":"src/a.go","old_path":null,"status":"M","added":2,"removed":1,"binary":false,"hunks":[{"header":"@@ -1,2 +1,3 @@","lines":[{"t":" ","s":"ctx"},{"t":"-","s":"old"},{"t":"+","s":"new"},{"t":"+","s":"more"}]}],"truncated":false},` +
		`{"path":"b.go","old_path":"a/b.go","status":"R","added":0,"removed":0,"binary":false,"hunks":[],"truncated":false},` +
		`{"path":"logo.png","old_path":null,"status":"A","added":0,"removed":0,"binary":true,"hunks":[],"truncated":false},` +
		`{"path":"gen.go","old_path":null,"status":"A","added":90000,"removed":0,"binary":false,"hunks":[],"truncated":true}]}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	if _, err := pullFiles(t.Context(), f.gh(), 42, "x"); pullCode(err) != "invalid_argument" {
		t.Errorf("a bad cursor: %v", err)
	}
}

func TestF40_pullFilesComeInPagesThatFit(t *testing.T) {
	var files []string
	for i := range pullFilesPage {
		patch, _ := json.Marshal("@@ -0,0 +1,100 @@\n" + strings.Repeat("+a line of text here\n", 100))
		files = append(files, fmt.Sprintf(`{"filename":"f%03d","status":"added","additions":100,"patch":%s}`, i, patch))
	}
	f := reviewStub("[" + strings.Join(files, ",") + "]")
	seen, cursor := []string{}, ""
	for range 100 {
		page, err := pullFiles(t.Context(), f.gh(), 1, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if n := pullSize(page); n > maxPullResult {
			t.Fatalf("a page has %d bytes", n)
		}
		for _, x := range page.Files {
			seen = append(seen, x.Path)
		}
		if cursor = page.NextCursor; cursor == "" || cursor == "100" {
			break
		}
	}
	if len(seen) != pullFilesPage || !slices.IsSorted(seen) || len(slices.Compact(seen)) != pullFilesPage {
		t.Errorf("%d files over all pages", len(seen))
	}
	hunks, cut := cutHunks("@@ -0,0 +1,9999 @@\n" + strings.Repeat("+a line of text here\n", 9999))
	if !cut || len(hunks) != 1 || pullSize(hunks) > maxFileHunks+64 {
		t.Errorf("a large file: cut %v, %d bytes", cut, pullSize(hunks))
	}
}

func TestF40_threadsAreMapped(t *testing.T) {
	f := &pullStub{answer: func([]string) (string, error) {
		return `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[
		 {"id":"T1","isResolved":false,"isOutdated":false,"path":"a.go","line":12,"diffSide":"RIGHT","comments":{"pageInfo":{"hasNextPage":false},"nodes":[{"author":{"login":"asha"},"body":"Why?","createdAt":"2025-12-06T06:00:03Z"}]}},
		 {"id":"T2","isResolved":true,"isOutdated":true,"path":"b.go","line":null,"diffSide":"LEFT","comments":{"nodes":[{"author":null,"body":"x","createdAt":"2025-12-06T06:00:03Z"}]}}]}}}}}`, nil
	}}
	got, cut, err := pullThreads(t.Context(), f.gh(), 42)
	b, _ := json.Marshal(got)
	want := `[{"id":"T1","path":"a.go","line":12,"side":"new","resolved":false,"outdated":false,"comments":[{"author":"asha","body":"Why?","ts":1765000803000}]},` +
		`{"id":"T2","path":"b.go","line":null,"side":"old","resolved":true,"outdated":true,"comments":[{"author":"ghost","body":"x","ts":1765000803000}]}]`
	if err != nil || cut || string(b) != want {
		t.Errorf("got %s, cut %v, %v\nwant %s", b, cut, err, want)
	}
}

func TestF40_3_aReviewCarriesItsLines(t *testing.T) {
	f := &pullStub{answer: func([]string) (string, error) { return `{}`, nil }}
	err := reviewLines(t.Context(), f.gh(), 42, "request_changes", "Two things", "aaa111", []LineComment{
		{Path: "a.go", Side: "new", Line: 3, EndLine: 5, Text: "Name these"}, {Path: "b.go", Side: "old", Line: 7, EndLine: 7, Text: "Why?"},
	})
	if err != nil || len(f.calls) != 1 {
		t.Fatalf("%d calls, %v", len(f.calls), err)
	}
	if got := strings.Join(f.calls[0].args, " "); got != "api --method POST repos/{owner}/{repo}/pulls/42/reviews --input -" {
		t.Errorf("args %q", got)
	}
	want := `{"commit_id":"aaa111","body":"Two things","event":"REQUEST_CHANGES","comments":[` +
		`{"path":"a.go","body":"Name these","side":"RIGHT","line":5,"start_side":"RIGHT","start_line":3},` +
		`{"path":"b.go","body":"Why?","side":"LEFT","line":7}]}`
	if got := string(f.calls[0].stdin); got != want {
		t.Errorf("sent %s\nwant %s", got, want)
	}
	for name, c := range map[string]struct {
		event, sha string
		line       LineComment
		code       string
	}{
		"no commit":      {"comment", "", LineComment{Path: "a", Line: 1, EndLine: 1, Text: "x"}, "conflict"},
		"unknown event":  {"close", "a", LineComment{Path: "a", Line: 1, EndLine: 1, Text: "x"}, "invalid_argument"},
		"no text":        {"comment", "a", LineComment{Path: "a", Line: 1, EndLine: 1, Text: " "}, "invalid_argument"},
		"lines reversed": {"comment", "a", LineComment{Path: "a", Line: 3, EndLine: 1, Text: "x"}, "invalid_argument"},
	} {
		if err := reviewLines(t.Context(), f.gh(), 42, c.event, "", c.sha, []LineComment{c.line}); pullCode(err) != c.code {
			t.Errorf("%s: %v, want %s", name, err, c.code)
		}
	}
	if len(f.calls) != 1 {
		t.Errorf("a refused review was sent: %d calls", len(f.calls))
	}

	f.answer = func([]string) (string, error) { return "", refused("Line could not be resolved.") }
	err = reviewLines(t.Context(), f.gh(), 42, "comment", "", "aaa111", []LineComment{{Path: "a", Line: 900, EndLine: 900, Text: "x"}})
	if !errors.Is(err, errLineGone) {
		t.Errorf("a line that is gone: %v", err)
	}
}

func TestF40_4_onlyThreadsOfThePullRequestAreChanged(t *testing.T) {
	owner := `{"data":{"repository":{"id":"R1"},"node":{"pullRequest":{"number":%d,"repository":{"id":"%s"}}}}}`
	for name, c := range map[string]struct {
		answer string
		ok     bool
	}{
		"its own":            {fmt.Sprintf(owner, 42, "R1"), true},
		"another number":     {fmt.Sprintf(owner, 41, "R1"), false},
		"another repository": {fmt.Sprintf(owner, 42, "R2"), false},
		"not a thread":       {`{"data":{"repository":{"id":"R1"},"node":{}}}`, false},
		"unknown":            {`{"data":{"repository":{"id":"R1"},"node":null}}`, false},
	} {
		f := &pullStub{answer: func([]string) (string, error) { return c.answer, nil }}
		err := replyThread(t.Context(), f.gh(), 42, "T1", "done")
		err2 := resolveThread(t.Context(), f.gh(), 42, "T1", false)
		mutations := 0
		for _, call := range f.calls {
			if strings.Contains(strings.Join(call.args, " "), "mutation") {
				mutations++
			}
		}
		if (err == nil) != c.ok || (err2 == nil) != c.ok || (mutations == 2) != c.ok || !c.ok && mutations != 0 {
			t.Errorf("%s: %v, %v, %d changes", name, err, err2, mutations)
		}
	}
}
