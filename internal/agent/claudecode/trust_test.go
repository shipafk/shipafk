package claudecode

import (
	"encoding/json"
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

// The screens of 2.1.332 on a machine where it had never run, 80 columns wide.
var styleScreen = strings.Split(`
 Let's get started.

 Choose the text style that looks best with your terminal
 To change this later, run /theme

 ❯ ✔ Auto (match terminal)
     Dark mode
     Light mode
     Dark mode (colorblind-friendly)

 ╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
  1  function greet() {
  Syntax theme: Monokai Extended (ctrl+t to disable)`, "\n")

var notesScreen = strings.Split(`
 Security notes:

 1. Claude can make mistakes.
    You're responsible for Claude's actions and should always
    review them, especially when running code.

 2. Due to prompt injection risks, only use it with code you trust
    Learn more: https://code.claude.com/docs/en/security

 Press Enter to continue`, "\n")

func TestF13_theScreensOfANewInstallationAreKnown(t *testing.T) {
	a := New(Options{})
	q := a.StartQuestion(styleScreen, "/x")
	if q == nil || !q.Plain || q.Accept == nil {
		t.Fatalf("the style: %+v", q)
	}
	if w, _, done, err := q.Accept.Next(styleScreen); string(w) != "\r" || !done || err != nil {
		t.Errorf("the style gets %q, done %v, %v", w, done, err)
	}
	// On the next screens Enter would give another answer.
	for _, next := range [][]string{notesScreen, trustCheckScreen, {""}} {
		if w, wait, done, _ := q.Accept.Next(next); len(w) > 0 || !wait || done {
			t.Errorf("%q is typed into the screen after the style", w)
		}
	}

	q = a.StartQuestion(notesScreen, "/x")
	if q == nil || q.Plain || q.Tool != NoticeTool || q.Accept == nil || q.Refused == "" {
		t.Fatalf("the notes: %+v", q)
	}
	var in struct{ Question, Note string }
	if err := json.Unmarshal(q.Input, &in); err != nil {
		t.Fatal(err)
	}
	want := "1. Claude can make mistakes. You're responsible for Claude's actions and should always review them, especially when running code.\n" +
		"2. Due to prompt injection risks, only use it with code you trust\nLearn more: https://code.claude.com/docs/en/security"
	if in.Note != want || in.Question == "" {
		t.Errorf("the notes say %q: %q", in.Question, in.Note)
	}
	if w, _, done, _ := q.Accept.Next(notesScreen); string(w) != "\r" || !done {
		t.Errorf("the notes get %q, done %v", w, done)
	}
	if w, wait, _, _ := q.Accept.Next(trustCheckScreen); len(w) > 0 || !wait {
		t.Errorf("%q is typed into the question of trust", w)
	}
}

// A menu is one by its list, also without a line that says what Enter does.
func TestF13_aListWithAPointerIsAMenu(t *testing.T) {
	a := New(Options{})
	for _, menu := range [][]string{
		{"Something new", " ❯ 1. Later", "   2. Now"},
		{"Something new", "   Later", " ❯ Now", ""},
	} {
		if q := a.StartQuestion(menu, "/x"); q == nil || q.Accept != nil {
			t.Errorf("%q: %+v", menu, q)
		}
	}
	for _, other := range [][]string{
		{"──────────", "❯ Try \"fix the tests\"", "──────────", "  ? for shortcuts"},
		{"❯", "  text"}, {"text ❯ more", "  text"}, {"❯ a task", "", "● Done"},
	} {
		if q := a.StartQuestion(other, "/x"); q != nil {
			t.Errorf("%q is taken for a menu: %+v", other, q)
		}
	}
}
