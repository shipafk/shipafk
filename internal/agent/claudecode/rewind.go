package claudecode

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
)

// The agent has no flag and no argument that goes back to an earlier prompt, only the menu
// that "/rewind" opens (tried with 2.1.357):
//
//	Rewind
//	Restore the code and/or conversation to the point before…
//	  Write a file a.txt
//	  No code changes
//	❯ (current)
//	↑/↓ to navigate · enter to continue · esc to cancel
//
// and after Enter on a prompt:
//
//	Rewind
//	Restore to the point before you sent this message:
//	❯ 1. Restore code and conversation
//	  2. Restore conversation
//	…
//	enter to confirm · esc to go back
//
// The first choice is not always there, so the digit is read from the screen. The files are
// the server's own work, so only the conversation is ever chosen.
const (
	rewindTitle    = "Rewind"
	rewindList     = "to navigate"
	rewindDetail   = "enter to confirm"
	rewindPointer  = "❯"
	rewindCurrent  = "(current)"
	rewindMaxSteps = 110 // the agent keeps 100 prompts
	rewindPatience = 12  // looks at the input line, for the old prompt to come or to go
)

var (
	rewindChoice = regexp.MustCompile(`^(?:❯\s*)?([1-9])\. Restore conversation$`)

	errRewindMenu   = errors.New("claudecode: the rewind menu is not as expected")
	errRewindPrompt = errors.New("claudecode: the prompt is not in the rewind menu")
)

type rewindStep int

const (
	rewindFind rewindStep = iota
	rewindChoose
	rewindClear
	rewindCleared
	rewindEnd
)

type rewindDialog struct {
	want  string // the letters and digits of the prompt's first line
	skip  int
	step  rewindStep
	moves int
	looks int
	last  string // the menu at the last move, and then the input line before it was cleared
}

// RewindDialog walks through the agent's rewind menu to the conversation before prompt.
func (a *Adapter) RewindDialog(prompt string, skip int) agent.Dialog {
	first, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	return &rewindDialog{want: rewindText(first), skip: skip}
}

func (d *rewindDialog) Open() []byte { return []byte("/rewind\r") }

// Leave is two ESC: from the choices to the list and from the list to the prompt. In the
// list, the second one finds an empty prompt and one ESC does nothing there.
func (d *rewindDialog) Leave() []byte { return []byte("\x1b\x1b") }

func (d *rewindDialog) Next(screen []string) (write []byte, wait, done bool, err error) {
	menu := rewindMenu(screen)
	switch d.step {
	case rewindFind:
		if menu == nil || !rewindHas(menu, rewindList) {
			return nil, true, false, nil
		}
		row, at := rewindMarked(menu)
		seen := strings.Join(menu, "\n")
		if at < 0 || seen == d.last {
			return nil, true, false, nil // the last move is not drawn yet, or this is the top
		}
		if row != rewindCurrent && rewindSame(row, d.want) {
			if d.skip == 0 {
				d.step = rewindChoose
				return []byte("\r"), false, false, nil
			}
			d.skip--
		}
		if d.moves++; d.moves > rewindMaxSteps {
			return nil, false, false, errRewindPrompt
		}
		d.last = seen
		return []byte("\x1b[A"), false, false, nil
	case rewindChoose:
		if menu == nil || !rewindHas(menu, rewindDetail) {
			return nil, true, false, nil
		}
		for _, row := range menu {
			if m := rewindChoice.FindStringSubmatch(row); m != nil {
				d.step = rewindClear
				return []byte(m[1]), false, false, nil
			}
		}
		return nil, false, false, errRewindMenu
	case rewindClear:
		if menu != nil {
			return nil, true, false, nil
		}
		// The agent puts the old prompt back into its input line. What stays there would become
		// the start of the next prompt. Ctrl+C clears all of it, Ctrl+U only the last row.
		d.last = rewindInput(screen)
		if d.looks++; d.last == "" && d.looks < rewindPatience {
			return nil, true, false, nil
		}
		if d.last == "" {
			d.step = rewindEnd
			return nil, false, true, nil
		}
		d.step, d.looks = rewindCleared, 0
		return []byte("\x03"), false, false, nil
	case rewindCleared:
		// Never a second Ctrl+C: on an empty line it is half of the way out of the agent.
		if d.looks++; rewindInput(screen) == d.last && d.looks < rewindPatience {
			return nil, true, false, nil
		}
		d.step = rewindEnd
	}
	return nil, false, true, nil
}

// rewindInput is the first row of the agent's input line, the last one with the pointer.
func rewindInput(screen []string) string {
	for i := len(screen) - 1; i >= 0; i-- {
		if text, ok := strings.CutPrefix(strings.TrimSpace(screen[i]), rewindPointer); ok {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// rewindMenu is the rows of the menu, trimmed, or nil when it is not on the screen. The
// title is looked for from the end, because the conversation above may hold the same word.
func rewindMenu(screen []string) []string {
	for i := len(screen) - 1; i >= 0; i-- {
		if strings.TrimSpace(screen[i]) != rewindTitle {
			continue
		}
		var rows []string
		for _, row := range screen[i:] {
			if row = strings.TrimSpace(row); row != "" {
				rows = append(rows, row)
			}
		}
		if rewindHas(rows, rewindList) || rewindHas(rows, rewindDetail) {
			return rows
		}
		return nil
	}
	return nil
}

func rewindHas(rows []string, text string) bool {
	return len(rows) > 0 && strings.Contains(rows[len(rows)-1], text)
}

// rewindMarked is the text of the row with the pointer, and its position or -1.
func rewindMarked(rows []string) (string, int) {
	for i, row := range rows {
		if text, ok := strings.CutPrefix(row, rewindPointer); ok {
			return strings.TrimSpace(text), i
		}
	}
	return "", -1
}

// rewindSame says whether a row of the list is of the prompt. The list shows one line, cut
// with "…" when it is long.
func rewindSame(row, want string) bool {
	cut := strings.HasSuffix(row, "…")
	got := rewindText(strings.TrimSuffix(row, "…"))
	if cut {
		return got != "" && strings.HasPrefix(want, got)
	}
	return got == want
}

// rewindText keeps what the agent never changes, the ASCII letters and digits: it redraws
// tabs, quotes and accents. A text without any is compared as it is, without marks above or
// below a letter.
func rewindText(s string) string {
	kept := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if kept == "" {
		s = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.M, r) {
				return -1
			}
			return r
		}, s)
		return strings.Join(strings.Fields(s), " ")
	}
	return kept
}
