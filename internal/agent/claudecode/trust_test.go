package claudecode

import (
	"strings"
	"testing"
)

var trustScreen = strings.Split(`
 Trust this repository?

 │ /work/repo
 │ Opened from /data/worktrees/p/fix

 Files here can run code without asking. Learn more: https://code.claude.com/docs/en/permissions

 ❯ No, exit
   Yes, I trust this repository

 enter to confirm · esc to cancel`, "\n")

func TestF13_theTrustQuestionIsFoundAndAnswered(t *testing.T) {
	a := New(Options{})
	q := a.StartQuestion(trustScreen, "/data/worktrees/p/fix")
	if q == nil || q.Tool != TrustTool || !strings.Contains(string(q.Input), `"question":"Trust this repository?"`) {
		t.Fatalf("StartQuestion = %+v", q)
	}
	// It starts on "No, exit": Enter must never be the first key.
	w, _, done, err := q.Accept.Next(trustScreen)
	if string(w) != "\x1b[B" || done || err != nil {
		t.Fatalf("first key %q, done %v, %v", w, done, err)
	}
	if _, wait, _, _ := q.Accept.Next(trustScreen); !wait {
		t.Error("the same screen was answered twice")
	}
	moved := strings.Split(strings.NewReplacer("❯ No", "  No", "  Yes", "❯ Yes").Replace(strings.Join(trustScreen, "\n")), "\n")
	if w, _, done, err := q.Accept.Next(moved); string(w) != "\r" || !done || err != nil {
		t.Errorf("on yes: %q, done %v, %v", w, done, err)
	}
	old := []string{"Do you trust the files in this folder?", "❯ 1. Yes, proceed", "  2. No, exit"}
	if q := a.StartQuestion(old, "/x"); q == nil {
		t.Error("the older question is not found")
	} else if w, _, done, _ := q.Accept.Next(old); string(w) != "\r" || !done {
		t.Errorf("the older question: %q", w)
	}
	for _, other := range [][]string{{"❯ Try \"fix typecheck errors\""}, {"I trust this folder."}, {"Trust this repository?"}, {"Yes, I trust this folder", "Trust this folder?"}} {
		if a.StartQuestion(other, "/x") != nil {
			t.Errorf("%q is taken for the question", other)
		}
	}
}
