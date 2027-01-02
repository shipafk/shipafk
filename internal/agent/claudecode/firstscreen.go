package claudecode

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
)

// NoticeTool is the name of the request that stands for a text that the agent shows once, on
// a machine where it has never run. The member reads it and goes on:
//
//	Security notes:
//	1. Claude can make mistakes.
//	   You're responsible for Claude's actions and should always
//	   review them, especially when running code.
//	2. Due to prompt injection risks, only use it with code you trust
//	Learn more: https://code.claude.com/docs/en/security
//	Press Enter to continue
//
// Before it, the agent asks for the colors of its terminal:
//
//	Choose the text style that looks best with your terminal
//	To change this later, run /theme
//	❯ ✔ Auto (match terminal)
//	    Dark mode
const NoticeTool = "Notice"

var (
	styleTitle = regexp.MustCompile(`(?i)^choose the text style\b`)
	notesTitle = regexp.MustCompile(`(?i)^security notes:?$`)
	notesPoint = regexp.MustCompile(`^([0-9]+\.|[-•]|Learn more:)\s`)
	// A menu has this line below it, whatever it asks.
	menuHint  = regexp.MustCompile(`(?i)^(press )?enter to (confirm|select|continue)\b`)
	notesHint = regexp.MustCompile(`(?i)^(press )?enter to continue\b`)
)

// firstScreen finds what the agent asks on a machine where it has never run, or any other menu.
func firstScreen(screen []string) *agent.StartQuestion {
	if styleAsked(screen) {
		return &agent.StartQuestion{Tool: "Text style", Accept: enterDialog{styleAsked}, Plain: true}
	}
	if text := securityNotes(screen); text != "" {
		input, err := json.Marshal(map[string]string{"question": "Security notes of Claude Code", "note": text})
		if err != nil {
			return nil
		}
		shown := func(screen []string) bool { return securityNotes(screen) != "" }
		return &agent.StartQuestion{Tool: NoticeTool, Input: input, Accept: enterDialog{shown},
			Refused: "You did not continue after the security notes, so the agent did not start."}
	}
	if isMenu(screen) {
		return &agent.StartQuestion{}
	}
	return nil
}

// styleAsked reports whether the screen asks for the colors and has an answer selected.
func styleAsked(screen []string) bool {
	asked := false
	for _, row := range screen {
		row = strings.TrimSpace(row)
		asked = asked || styleTitle.MatchString(row)
		if asked && strings.HasPrefix(row, rewindPointer) {
			return true
		}
	}
	return false
}

// securityNotes is the text between its title and the line that says how to go on, one line
// for each of its points. It is empty when the screen shows something else.
func securityNotes(screen []string) string {
	var text strings.Builder
	found := false
	for _, row := range screen {
		row = strings.TrimSpace(row)
		switch {
		case notesTitle.MatchString(row):
			found = true
			text.Reset()
		case !found || row == "":
		case notesHint.MatchString(row):
			return text.String()
		default:
			if text.Len() > 0 {
				if notesPoint.MatchString(row) {
					text.WriteByte('\n')
				} else {
					text.WriteByte(' ')
				}
			}
			text.WriteString(row)
		}
	}
	return ""
}

// isMenu reports whether the screen has a list with a selected answer, or a line that says
// what Enter does. The line for the prompt has the same pointer, but no answer below or
// above it.
func isMenu(screen []string) bool {
	for i, row := range screen {
		if menuHint.MatchString(strings.TrimSpace(row)) {
			return true
		}
		at := strings.Index(row, rewindPointer)
		if at < 0 || strings.TrimSpace(row[:at]) != "" || strings.TrimSpace(row[at+len(rewindPointer):]) == "" {
			continue
		}
		if i > 0 && isAnswer(screen[i-1], at) || i+1 < len(screen) && isAnswer(screen[i+1], at) {
			return true
		}
	}
	return false
}

// isAnswer reports whether a row is an answer that is not selected: it begins a little to the
// right of the pointer, with a word or its number.
func isAnswer(row string, pointer int) bool {
	text := strings.TrimLeft(row, " ")
	if in := len(row) - len(text) - pointer; in < 2 || in > 4 {
		return false
	}
	for _, r := range text {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	return false
}

// enterDialog presses Enter while the screen still shows what it is for, and nothing otherwise:
// on the next screen, Enter would give another answer.
type enterDialog struct {
	shown func(screen []string) bool
}

func (enterDialog) Open() []byte  { return nil }
func (enterDialog) Leave() []byte { return nil }

func (d enterDialog) Next(screen []string) (write []byte, wait, done bool, err error) {
	if !d.shown(screen) {
		return nil, true, false, nil // not drawn yet, or answered in the terminal
	}
	return []byte("\r"), false, true, nil
}
