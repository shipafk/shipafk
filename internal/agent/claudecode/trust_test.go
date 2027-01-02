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

// The question of 2.1.332, as it stood in a new hosted workspace, 100 columns wide.
var trustCheckScreen = strings.Split(`
 Accessing workspace:

 /data/home/workspaces/demo

 Quick safety check: Is this a project you created or one you trust? (Like your own code, a
 well-known open source project, or work from your team). If not, take a moment to review what's in
 this folder first.

 Claude Code'll be able to read, edit, and execute files here.

 Security guide

 ❯ No, exit
   Yes, I trust this folder

 Enter to confirm · Esc to cancel`, "\n")

func TestF13_theTrustQuestionWithALongTextIsFoundAndAnswered(t *testing.T) {
	a := New(Options{})
	q := a.StartQuestion(trustCheckScreen, "/data/home/workspaces/demo")
	if q == nil || q.Tool != TrustTool || !strings.Contains(string(q.Input), `"question":"Do you trust this folder?"`) {
		t.Fatalf("StartQuestion = %+v", q)
	}
	if w, _, done, err := q.Accept.Next(trustCheckScreen); string(w) != "\x1b[B" || done || err != nil {
		t.Fatalf("first key %q, done %v, %v", w, done, err)
	}
	moved := strings.Split(strings.NewReplacer("❯ No", "  No", "  Yes", "❯ Yes").Replace(strings.Join(trustCheckScreen, "\n")), "\n")
	if w, _, done, err := q.Accept.Next(moved); string(w) != "\r" || !done || err != nil {
		t.Errorf("on yes: %q, done %v, %v", w, done, err)
	}
	// Without its answers it is only text, for example in a file that the agent shows.
	if a.StartQuestion(trustCheckScreen[:13], "/x") != nil {
		t.Error("the text alone is taken for the question")
	}
}

// A menu with other words must never get a prompt, because Enter would choose its first answer.
func TestF13_anUnknownMenuIsAQuestionForTheTerminal(t *testing.T) {
	a := New(Options{})
	menu := []string{" New terms", " ❯ Later", "   Accept", " Enter to confirm · Esc to cancel"}
	if q := a.StartQuestion(menu, "/x"); q == nil || q.Accept != nil {
		t.Errorf("StartQuestion = %+v", q)
	}
	if q := a.StartQuestion([]string{"❯ Try \"fix the tests\"", "  ? for shortcuts"}, "/x"); q != nil {
		t.Errorf("the line for the prompt is taken for a question: %+v", q)
	}
}
