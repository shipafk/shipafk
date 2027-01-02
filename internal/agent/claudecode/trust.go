package claudecode

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

// TrustTool is the name of the request that stands for the agent's question whether a
// repository is trusted. The agent asks it once for each repository, before it starts:
//
//	Trust this repository?
//	Files here can run code without asking.
//	❯ No, exit
//	  Yes, I trust this repository
//	enter to confirm · esc to cancel
//
// Older versions ask "Do you trust the files in this folder?" and number the answers. Others
// have a heading and a longer text, which is wrapped to the width of the terminal:
//
//	Accessing workspace:
//	/work/repo
//	Quick safety check: Is this a project you created or one you trust? (Like your own code, a
//	❯ No, exit
//	  Yes, I trust this folder
const TrustTool = "Trust"

// trustQuestion stands for the longer text, of which a row holds only a part.
const trustQuestion = "Do you trust this folder?"

var (
	trustTitle = regexp.MustCompile(`(?i)\btrust (this|the files in this) (folder|repository|workspace)\?$`)
	trustCheck = regexp.MustCompile(`(?i)^quick safety check\b`)
	trustYes   = regexp.MustCompile(`(?i)^(❯\s*)?([0-9]\.\s*)?yes, (i trust|proceed)`)
	// A menu has this line below it, whatever it asks.
	menuHint = regexp.MustCompile(`(?i)^enter to (confirm|select|continue)\b`)

	errTrustMenu = errors.New("claudecode: the trust question is not as expected")
)

// StartQuestion finds the question whether the repository is trusted. Another menu is a
// question without an answer from here: a prompt typed into it would choose something.
func (a *Adapter) StartQuestion(screen []string, dir string) *agent.StartQuestion {
	title, yes, menu := "", false, false
	for _, row := range screen {
		row = strings.TrimSpace(row)
		switch {
		case trustTitle.MatchString(row):
			title = row
		case trustCheck.MatchString(row):
			title = trustQuestion
		}
		yes = yes || title != "" && trustYes.MatchString(row)
		menu = menu || menuHint.MatchString(row)
	}
	if !yes {
		if menu {
			return &agent.StartQuestion{}
		}
		return nil
	}
	input, err := json.Marshal(map[string]string{"question": title, "path": dir,
		"note": "The agent reads this folder's own settings, and they can run programs. Trust it only if you know where it comes from."})
	if err != nil {
		return nil
	}
	return &agent.StartQuestion{Tool: TrustTool, Input: input, Accept: &trustDialog{}}
}

// trustDialog moves to the yes and confirms it.
type trustDialog struct {
	moves int
	last  string
}

func (d *trustDialog) Open() []byte  { return nil }
func (d *trustDialog) Leave() []byte { return nil }

func (d *trustDialog) Next(screen []string) (write []byte, wait, done bool, err error) {
	marked := ""
	for _, row := range screen {
		if row = strings.TrimSpace(row); strings.HasPrefix(row, rewindPointer) {
			marked = row
		}
	}
	switch {
	case marked == "" || marked == d.last:
		return nil, true, false, nil // not drawn yet
	case trustYes.MatchString(marked):
		return []byte("\r"), false, true, nil
	case d.moves >= 5:
		return nil, false, false, errTrustMenu
	}
	d.moves++
	d.last = marked
	return []byte("\x1b[B"), false, false, nil
}
