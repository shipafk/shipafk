// The session commands (F-41): start, watch, steer and land agent sessions from a terminal on
// the server. The daemon runs them as the server's owner, with the rules a device has. A
// session is the same one on the phone, on the Mac and here.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
)

func init() {
	for _, c := range []Command{
		{Name: "new", Summary: "start an agent session in this folder's project", Run: withIO(sessionNew)},
		{Name: "ls", Summary: "list your sessions, those that need you first", Run: withIO(sessionList)},
		{Name: "attach", Summary: "open a session's own terminal here; Ctrl-] leaves it running", Run: withIO(sessionAttach)},
		{Name: "send", Summary: "send a prompt to a session", Run: withIO(sessionSend)},
		{Name: "allow", Summary: "allow what a session asks for", Run: withIO(sessionAllow)},
		{Name: "deny", Summary: "deny what a session asks for, with an optional message", Run: withIO(sessionDeny)},
		{Name: "diff", Summary: "show what a session changed", Run: withIO(sessionDiff)},
		{Name: "land", Summary: "land a session's work on the default branch", Run: withIO(sessionLand)},
		{Name: "fork", Summary: "copy a session into a new one", Run: withIO(sessionFork)},
		{Name: "rewind", Summary: "take a session back to before its last prompt", Run: withIO(sessionRewind)},
		{Name: "end", Summary: "end a session; its branch stays", Run: withIO(sessionEnd)},
	} {
		Register(c)
	}
}

// console is where a command reads and writes.
type console struct {
	in       io.Reader
	out, err io.Writer
	// color is set when out is a terminal that a person looks at.
	color bool
	// ask is the daemon.
	ask func(method string, params, result any) error
}

func withIO(run func(c *console, args []string) int) func([]string, io.Writer, io.Writer) int {
	return func(args []string, stdout, stderr io.Writer) int {
		c := &console{in: os.Stdin, out: stdout, err: stderr, ask: askLocal}
		if f, ok := stdout.(*os.File); ok {
			_, _, c.color = ttySize(f)
			c.color = c.color && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
		}
		return run(c, args)
	}
}

func askLocal(method string, params, result any) error {
	l, err := statusLayout()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemonTimeout)
	defer cancel()
	return ctl.Call(ctx, l.Ctl, method, params, result)
}

// call runs one method of the protocol as the owner.
func (c *console) call(method string, params, result any) error {
	return c.ask("local.call", map[string]any{"method": method, "params": params}, result)
}

// fail says what went wrong and what to do, and is the exit code.
func (c *console) fail(err error) int {
	var told *ctl.Error
	switch {
	case errors.Is(err, ctl.ErrNotRunning):
		fmt.Fprintf(c.err, "%s is not running. Start it with: %s\nIf it was never set up: %s install\n", brand.Name, statusStartCommand(), brand.CLIBinary)
	case errors.As(err, &told) && told.Code == ctl.CodeUnknownMethod:
		fmt.Fprintf(c.err, "The running server is older than this program. Restart it with: %s install\n", brand.CLIBinary)
	case errors.As(err, &told):
		fmt.Fprintln(c.err, told.Message)
	default:
		fmt.Fprintf(c.err, "%s: %v\n", brand.CLIBinary, err)
	}
	return 1
}

// flags parses args, in which flags and other words may be mixed, and returns the words.
func (c *console) flags(fs *flag.FlagSet, usage string, args []string) (words []string, code int, done bool) {
	fs.SetOutput(io.Discard)
	for {
		err := fs.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(c.out, "Usage: %s %s\n", brand.CLIBinary, usage)
			fs.SetOutput(c.out)
			fs.PrintDefaults()
			return nil, 0, true
		}
		if err != nil {
			fmt.Fprintf(c.err, "%s %s: %v\nUsage: %s %s\n", brand.CLIBinary, fs.Name(), err, brand.CLIBinary, usage)
			return nil, 2, true
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return words, 0, false
		}
		if len(args) > len(rest) && args[len(args)-len(rest)-1] == "--" {
			return append(words, rest...), 0, false
		}
		words, args = append(words, rest[0]), rest[1:]
	}
}

func (c *console) misused(name, usage, why string) int {
	fmt.Fprintf(c.err, "%s %s: %s\nUsage: %s %s\n", brand.CLIBinary, name, why, brand.CLIBinary, usage)
	return 2
}

func newFlags(name string) *flag.FlagSet { return flag.NewFlagSet(name, flag.ContinueOnError) }

func here() string {
	dir, _ := os.Getwd()
	return dir
}

type sessionRef struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Isolated  bool   `json:"isolated"`
	Dir       string `json:"dir"`
}

// find names the session that ref means; "" is the one of this folder, or the only one.
func (c *console) find(ref string) (v sessionRef, err error) {
	err = c.ask("local.session", map[string]any{"session": ref, "dir": here()}, &v)
	return v, err
}

type sessionRow struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Project         string  `json:"project"`
	State           string  `json:"state"`
	Branch          *string `json:"branch"`
	Model           *string `json:"model"`
	PermissionMode  *string `json:"permission_mode"`
	PendingApproval *string `json:"pending_approval"`
	LastActivity    *string `json:"last_activity"`
	UpdatedAt       int64   `json:"updated_at"`
}

// sessionStates are the states in the order of the list, with the words a person reads.
var sessionStates = []struct{ state, words, color string }{
	{"awaiting_approval", "needs you", "33;1"},
	{"failed", "failed", "31"},
	{"awaiting_input", "your turn", "33"},
	{"working", "working", "32"},
	{"starting", "starting", "32"},
	{"parked", "parked", "2"},
	{"ended", "ended", "2"},
}

func stateWords(state string) (words, color string, rank int) {
	for i, s := range sessionStates {
		if s.state == state {
			return s.words, s.color, i
		}
	}
	return state, "0", len(sessionStates)
}

func (c *console) paint(color, text string) string {
	if !c.color || text == "" {
		return text
	}
	return "\x1b[" + color + "m" + text + "\x1b[0m"
}

// marks are the Markdown marks that say nothing in a list of one line each.
var marks = regexp.MustCompile("(?m)^\\s*(#{1,6}|>|[-*+])\\s+|\\*\\*|`+")

func unmarked(s string) string { return marks.ReplaceAllString(s, "") }

// plain makes text of an agent safe for a terminal: one line, without control characters.
func plain(s string, limit int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if limit > 0 && utf8.RuneCountInString(s) > limit {
		return string([]rune(s)[:limit-1]) + "…"
	}
	return s
}

func (c *console) list(all bool) ([]sessionRow, error) {
	states := []string{"awaiting_approval", "awaiting_input", "working", "starting", "parked"}
	if all {
		states = append(states, "ended", "failed")
	}
	var rows []sessionRow
	params := map[string]any{"project_id": nil, "states": states}
	for {
		var page struct {
			Sessions   []sessionRow `json:"sessions"`
			NextCursor string       `json:"next_cursor"`
		}
		if err := c.call("session.list", params, &page); err != nil {
			return nil, err
		}
		rows = append(rows, page.Sessions...)
		if page.NextCursor == "" {
			return rows, nil
		}
		params["cursor"] = page.NextCursor
	}
}

func sessionList(c *console, args []string) int {
	const usage = "ls [--all] [--json]"
	fs := newFlags("ls")
	all := fs.Bool("all", false, "also show sessions that ended")
	asJSON := fs.Bool("json", false, "print JSON, one session on each line")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	if len(words) > 0 {
		return c.misused("ls", usage, "takes no arguments")
	}
	rows, err := c.list(*all)
	if err != nil {
		return c.fail(err)
	}
	sortRows(rows)
	if *asJSON {
		enc := json.NewEncoder(c.out)
		enc.SetEscapeHTML(false)
		for _, r := range rows {
			_ = enc.Encode(r)
		}
		return 0
	}
	if len(rows) == 0 {
		fmt.Fprintf(c.out, "No session is running. Start one in a project's folder: %s new \"what to do\"\n", brand.CLIBinary)
		return 0
	}
	width := 100
	if f, ok := c.out.(*os.File); ok {
		if cols, _, tty := ttySize(f); tty {
			width = cols
		}
	}
	nameWidth, projectWidth := 4, 7
	for _, r := range rows {
		nameWidth = max(nameWidth, min(utf8.RuneCountInString(plain(r.Name, 0)), 32))
		projectWidth = max(projectWidth, min(utf8.RuneCountInString(r.Project), 20))
	}
	now := time.Now()
	for _, r := range rows {
		words, color, _ := stateWords(r.State)
		last := ""
		if r.LastActivity != nil {
			last = plain(unmarked(*r.LastActivity), max(width-nameWidth-projectWidth-24, 10))
		}
		fmt.Fprintf(c.out, "%s  %s  %s  %4s  %s\n", c.paint(color, pad(words, 9)), pad(plain(r.Name, 32), nameWidth),
			c.paint("2", pad(plain(r.Project, 20), projectWidth)), age(now.Sub(time.UnixMilli(r.UpdatedAt))), c.paint("2", last))
	}
	return 0
}

func sortRows(rows []sessionRow) {
	rank := func(r sessionRow) int { _, _, n := stateWords(r.State); return n }
	// Stable: within one state the last changed stays first.
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rank(rows[j]) < rank(rows[j-1]); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

func pad(s string, n int) string {
	return s + strings.Repeat(" ", max(n-utf8.RuneCountInString(s), 0))
}

func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// readPrompt is the prompt in words; "-" reads it from the standard input.
func (c *console) readPrompt(words []string) (string, error) {
	if len(words) == 1 && words[0] == "-" {
		b, err := io.ReadAll(io.LimitReader(c.in, 1<<20))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(strings.Join(words, " ")), nil
}

// nameOf makes the name of a session from its prompt.
func nameOf(prompt string) string {
	line, _, _ := strings.Cut(prompt, "\n")
	line = plain(line, 0)
	if utf8.RuneCountInString(line) <= 40 {
		return line
	}
	cut := string([]rune(line)[:40])
	if at := strings.LastIndexByte(cut, ' '); at > 15 {
		cut = cut[:at]
	}
	return strings.TrimRight(cut, " .,;:")
}

func (c *console) confirm(question string) bool {
	fmt.Fprintf(c.out, "%s [Y/n] ", question)
	var line string
	_, err := fmt.Fscanln(c.in, &line)
	if err != nil && err.Error() != "unexpected newline" {
		fmt.Fprintln(c.out)
		return false
	}
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "" || line == "y" || line == "yes"
}

// projectHere is the project of the present folder. A folder that is none is added first,
// when the person agrees.
func (c *console) projectHere(yes bool) (id string, err error) {
	var p struct {
		ID string `json:"id"`
	}
	dir := here()
	err = c.ask("local.project", map[string]string{"dir": dir}, &p)
	var told *ctl.Error
	if !errors.As(err, &told) || told.Code != "not_found" {
		return p.ID, err
	}
	if !yes && !c.confirm(fmt.Sprintf("%s is not a project yet. Add it?", dir)) {
		return "", &ctl.Error{Code: "cancelled", Message: "Nothing was started."}
	}
	var made struct {
		Project *struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	if err := c.call("project.create", map[string]string{"source": "adopt", "path": dir}, &made); err != nil {
		return "", err
	}
	if made.Project != nil && made.Project.ID != "" {
		return made.Project.ID, nil
	}
	// Added in the background: it is there in a moment.
	for range 50 {
		if c.ask("local.project", map[string]string{"dir": dir}, &p) == nil && p.ID != "" {
			return p.ID, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "", &ctl.Error{Code: "unavailable", Message: "The folder could not be added as a project."}
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func sessionNew(c *console, args []string) int {
	const usage = "new [PROMPT] [--plan | --accept-edits | --auto] [--model M] [--effort E] [--here] [--name N] [--detach]"
	fs := newFlags("new")
	plan := fs.Bool("plan", false, "plan first and change nothing until the plan is accepted")
	accept := fs.Bool("accept-edits", false, "let the agent edit files without asking")
	auto := fs.Bool("auto", false, "let the agent judge itself what is safe to run; it can be wrong")
	model := fs.String("model", "", "the model, for example opus or sonnet")
	effort := fs.String("effort", "", "how much to think: low, medium, high, xhigh or max")
	inPlace := fs.Bool("here", false, "work in this checkout instead of a new worktree")
	base := fs.String("base", "", "the branch to start from (default: the project's default branch)")
	name := fs.String("name", "", "the name of the session (default: the start of the prompt)")
	detach := fs.Bool("detach", false, "do not open the session here")
	yes := fs.Bool("yes", false, "add this folder as a project without asking")
	asJSON := fs.Bool("json", false, "print the session as JSON and do not open it")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	if *plan && *accept || *plan && *auto || *accept && *auto {
		return c.misused("new", usage, "choose one of --plan, --accept-edits and --auto")
	}
	prompt, err := c.readPrompt(words)
	if err != nil {
		return c.fail(err)
	}
	project, err := c.projectHere(*yes)
	if err != nil {
		return c.fail(err)
	}
	if *name == "" {
		if *name = nameOf(prompt); *name == "" {
			*name = "session"
		}
	}
	mode := ""
	switch {
	case *plan:
		mode = "plan"
	case *accept:
		mode = "acceptEdits"
	case *auto:
		mode = "auto"
	}
	var made struct {
		Session json.RawMessage `json:"session"`
	}
	err = c.call("session.start", map[string]any{
		"project_id": project, "name": *name, "isolated": !*inPlace, "base_branch": orNull(*base),
		"permission_mode": orNull(mode), "model": orNull(*model), "effort": orNull(*effort), "prompt": orNull(prompt),
	}, &made)
	if err != nil {
		return c.fail(err)
	}
	var v sessionRow
	if err := json.Unmarshal(made.Session, &v); err != nil {
		return c.fail(err)
	}
	if *asJSON {
		fmt.Fprintf(c.out, "%s\n", made.Session)
		return 0
	}
	if *detach || !c.interactive() {
		fmt.Fprintf(c.out, "Started %s. Open it here with: %s attach %s\n", v.Name, brand.CLIBinary, quoted(v.Name))
		return 0
	}
	return c.attach(v.ID)
}

// quoted is a name as a shell takes it.
func quoted(name string) string {
	if name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./", r)
	}) {
		return name
	}
	return "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
}

func (c *console) interactive() bool {
	in, ok1 := c.in.(*os.File)
	out, ok2 := c.out.(*os.File)
	if !ok1 || !ok2 {
		return false
	}
	_, _, ok1 = ttySize(in)
	_, _, ok2 = ttySize(out)
	return ok1 && ok2
}

func one(words []string) string {
	if len(words) == 0 {
		return ""
	}
	return words[0]
}

func sessionAttach(c *console, args []string) int {
	const usage = "attach [SESSION]"
	words, code, done := c.flags(newFlags("attach"), usage, args)
	if done {
		return code
	}
	if len(words) > 1 {
		return c.misused("attach", usage, "takes one session; put a name with spaces in quotes")
	}
	if !c.interactive() {
		return c.misused("attach", usage, "needs a terminal")
	}
	return c.attach(one(words))
}

const leaveKey = 0x1d // Ctrl-]

// attach shows the terminal of a session's agent here, until Ctrl-] or the end of the agent.
func (c *console) attach(ref string) int {
	l, err := statusLayout()
	if err != nil {
		return c.fail(err)
	}
	in, out := c.in.(*os.File), c.out.(*os.File)
	cols, rows, _ := ttySize(out)
	ctx, cancel := context.WithTimeout(context.Background(), daemonTimeout)
	defer cancel()
	var opened struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"read_only"`
	}
	// A session that has just been started gets its terminal in a moment.
	var s *ctl.Stream
	for range 150 {
		s, err = ctl.OpenStream(ctx, l.Ctl, "local.attach", map[string]any{"session": ref, "dir": here(), "cols": cols, "rows": rows}, &opened)
		var told *ctl.Error
		if err == nil || !errors.As(err, &told) || told.Code != "failed_precondition" {
			break
		}
		if v, findErr := c.find(ref); findErr != nil || v.State != "starting" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return c.fail(err)
	}
	defer s.Close()
	restore, err := ttyRaw(in, out)
	if err != nil {
		return c.fail(err)
	}
	stop := ttyResized(func() {
		if cols, rows, ok := ttySize(out); ok {
			_ = s.Write(ctl.FrameResize, ctl.Size(cols, rows))
		}
	})
	left := make(chan bool, 2) // true: the person left
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			b := buf[:n]
			for i, k := range b {
				if k == leaveKey {
					_ = s.Write(ctl.FrameData, b[:i])
					left <- true
					return
				}
			}
			if n > 0 && s.Write(ctl.FrameData, b) != nil || err != nil {
				left <- err != nil
				return
			}
		}
	}()
	go func() {
		for {
			kind, b, err := s.Read()
			if err != nil || kind == ctl.FrameEnd {
				left <- false
				return
			}
			if kind == ctl.FrameData {
				_, _ = out.Write(b)
			}
		}
	}()
	person := <-left
	stop()
	// The agent's screen modes end with the visit: mouse, paste, cursor, colours, other screen.
	fmt.Fprint(out, "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l\x1b[?2004l\x1b[?2026l\x1b[<u\x1b[>4m\x1b[?1049l\x1b[?25h\x1b[0m")
	restore()
	if person {
		fmt.Fprintf(out, "\r\nLeft %s. It goes on. Come back with: %s attach %s\n", opened.Name, brand.CLIBinary, quoted(opened.Name))
		return 0
	}
	fmt.Fprintf(out, "\r\n%s has ended.\n", opened.Name)
	return 0
}

func sessionSend(c *console, args []string) int {
	const usage = "send SESSION PROMPT"
	words, code, done := c.flags(newFlags("send"), usage, args)
	if done {
		return code
	}
	if len(words) < 2 {
		return c.misused("send", usage, "takes a session and a prompt; \"-\" reads the prompt from the standard input")
	}
	prompt, err := c.readPrompt(words[1:])
	if err != nil {
		return c.fail(err)
	}
	if prompt == "" {
		return c.misused("send", usage, "the prompt is empty")
	}
	v, err := c.find(words[0])
	if err != nil {
		return c.fail(err)
	}
	if err := c.call("session.prompt", map[string]any{"session_id": v.ID, "text": prompt, "attachments": []string{}}, nil); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.out, "Sent to %s.\n", v.Name)
	return 0
}

type pendingApproval struct {
	ApprovalID string          `json:"approval_id"`
	Session    string          `json:"session"`
	Tool       string          `json:"tool"`
	Input      json.RawMessage `json:"input"`
}

// asks is one line that says what the agent wants to do.
func (p pendingApproval) asks() string {
	var in struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		URL      string `json:"url"`
	}
	_ = json.Unmarshal(p.Input, &in)
	for _, s := range []string{in.Command, in.FilePath, in.URL} {
		if s != "" {
			return p.Tool + ": " + plain(s, 200)
		}
	}
	return p.Tool
}

func (c *console) decide(name, usage string, args []string, decide func(message string) map[string]any, done string) int {
	words, code, over := c.flags(newFlags(name), usage, args)
	if over {
		return code
	}
	if os.Getenv(brand.EnvPrefix+"HOOK_TOKEN") != "" {
		fmt.Fprintln(c.err, "An agent cannot answer its own questions.")
		return 1
	}
	var p pendingApproval
	if err := c.ask("local.pending", map[string]any{"session": one(words), "dir": here()}, &p); err != nil {
		return c.fail(err)
	}
	message := ""
	if len(words) > 1 {
		message = strings.Join(words[1:], " ")
	}
	params := decide(message)
	params["approval_id"] = p.ApprovalID
	if err := c.call("approval.decide", params, nil); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.out, "%s in %s: %s\n", done, p.Session, p.asks())
	return 0
}

func sessionAllow(c *console, args []string) int {
	return c.decide("allow", "allow [SESSION]", args, func(string) map[string]any {
		return map[string]any{"decision": "allow"}
	}, "Allowed")
}

func sessionDeny(c *console, args []string) int {
	return c.decide("deny", "deny [SESSION] [MESSAGE]", args, func(message string) map[string]any {
		out := map[string]any{"decision": "deny", "stop": false}
		if message != "" {
			out["message"] = message
		}
		return out
	}, "Denied")
}

type localPrompt struct {
	Seq  int64  `json:"seq"`
	Text string `json:"text"`
}

func (c *console) prompts(id string, n int) ([]localPrompt, error) {
	var out struct {
		Prompts []localPrompt `json:"prompts"`
	}
	err := c.ask("local.prompts", map[string]any{"session": id, "n": n}, &out)
	return out.Prompts, err
}

func sessionDiff(c *console, args []string) int {
	const usage = "diff [SESSION] [--last] [--stat]"
	fs := newFlags("diff")
	last := fs.Bool("last", false, "only what changed since the last prompt")
	stat := fs.Bool("stat", false, "only the files and their counts")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	if len(words) > 1 {
		return c.misused("diff", usage, "takes one session")
	}
	v, err := c.find(one(words))
	if err != nil {
		return c.fail(err)
	}
	params := map[string]any{"project_id": v.ProjectID, "root": v.ID, "since_seq": nil}
	if *last {
		p, err := c.prompts(v.ID, 1)
		if err != nil {
			return c.fail(err)
		}
		if len(p) == 0 {
			return c.fail(&ctl.Error{Code: "failed_precondition", Message: "This session has no prompt yet."})
		}
		params["since_seq"] = p[0].Seq
	}
	var changes struct {
		Files []struct {
			Path    string  `json:"path"`
			OldPath *string `json:"old_path"`
			Status  string  `json:"status"`
			Added   int     `json:"added"`
			Removed int     `json:"removed"`
			Binary  bool    `json:"binary"`
		} `json:"files"`
		Added     int  `json:"added"`
		Removed   int  `json:"removed"`
		Truncated bool `json:"truncated"`
	}
	if err := c.call("git.changes", params, &changes); err != nil {
		return c.fail(err)
	}
	if len(changes.Files) == 0 {
		fmt.Fprintln(c.out, "No changes.")
		return 0
	}
	for i, f := range changes.Files {
		name := plain(f.Path, 0)
		if f.OldPath != nil {
			name = plain(*f.OldPath, 0) + " → " + name
		}
		if !*stat && i > 0 {
			fmt.Fprintln(c.out)
		}
		counts := c.paint("32", fmt.Sprintf("+%d", f.Added)) + " " + c.paint("31", fmt.Sprintf("-%d", f.Removed))
		if f.Binary {
			counts = "binary"
		}
		fmt.Fprintf(c.out, "%s %s  %s\n", f.Status, c.paint("1", name), counts)
		if *stat || f.Binary {
			continue
		}
		if err := c.printDiff(params, f.Path); err != nil {
			return c.fail(err)
		}
	}
	if changes.Truncated {
		fmt.Fprintln(c.out, "More files changed than are shown here.")
	}
	fmt.Fprintf(c.out, "\n%d files, %s %s\n", len(changes.Files), c.paint("32", fmt.Sprintf("+%d", changes.Added)), c.paint("31", fmt.Sprintf("-%d", changes.Removed)))
	return 0
}

func (c *console) printDiff(params map[string]any, path string) error {
	ask := map[string]any{"path": path}
	for k, v := range params {
		ask[k] = v
	}
	for {
		var d struct {
			Hunks []struct {
				Header string `json:"header"`
				Lines  []struct {
					T string `json:"t"`
					S string `json:"s"`
				} `json:"lines"`
			} `json:"hunks"`
			Truncated bool `json:"truncated"`
			NextSkip  int  `json:"next_skip"`
		}
		if err := c.call("git.changes.diff", ask, &d); err != nil {
			return err
		}
		for _, h := range d.Hunks {
			if h.Header != "" {
				fmt.Fprintln(c.out, c.paint("36", visible(h.Header)))
			}
			for _, l := range h.Lines {
				color := map[string]string{"+": "32", "-": "31"}[l.T]
				if color == "" {
					fmt.Fprintf(c.out, " %s\n", visible(l.S))
					continue
				}
				fmt.Fprintln(c.out, c.paint(color, l.T+visible(l.S)))
			}
		}
		if d.Truncated {
			fmt.Fprintln(c.out, "The rest of this file is not shown.")
		}
		if d.NextSkip == 0 {
			return nil
		}
		ask["skip"] = d.NextSkip
	}
}

// visible takes the control characters out of a line of a file: they could change the
// terminal, or hide what the line says.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return '�'
		}
		return r
	}, s)
}

type landingRow struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Position *int   `json:"position"`
	PRNumber *int   `json:"pr_number"`
	Detail   struct {
		Files   []string `json:"files"`
		Reason  string   `json:"reason"`
		LogTail string   `json:"log_tail"`
	} `json:"detail"`
}

// landingWords says a landing's state; ends is set when nothing more happens by itself.
func landingWords(l landingRow) (words string, ends bool, code int) {
	switch l.State {
	case "queued":
		return "Waiting for its turn", false, 0
	case "rebasing":
		return "Bringing it up to date with the default branch", false, 0
	case "conflict", "resolving":
		return "Conflict in " + strings.Join(l.Detail.Files, ", ") + ". The agent is resolving it", false, 0
	case "checking":
		return "Running the checks", false, 0
	case "pushing":
		return "Moving the default branch", false, 0
	case "landed":
		return "Landed.", true, 0
	case "pr_open":
		if l.PRNumber != nil {
			return fmt.Sprintf("Pull request #%d is open.", *l.PRNumber), true, 0
		}
		return "A pull request is open.", true, 0
	case "awaiting_review":
		return "The agent resolved the conflict. Review it in the app.", true, 1
	case "checks_failed":
		return "The checks failed.", true, 1
	case "cancelled":
		return "The landing was cancelled.", true, 1
	}
	reason := l.Detail.Reason
	if reason == "" {
		reason = "The landing needs you. Open it in the app."
	}
	return reason, true, 1
}

func sessionLand(c *console, args []string) int {
	const usage = "land [SESSION] [--no-wait]"
	fs := newFlags("land")
	noWait := fs.Bool("no-wait", false, "return at once")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	if len(words) > 1 {
		return c.misused("land", usage, "takes one session")
	}
	v, err := c.find(one(words))
	if err != nil {
		return c.fail(err)
	}
	var made struct {
		Landing landingRow `json:"landing"`
	}
	if err := c.call("landing.enqueue", map[string]string{"session_id": v.ID}, &made); err != nil {
		code := c.fail(err)
		if strings.Contains(err.Error(), "uncommitted") {
			fmt.Fprintf(c.err, "Commit them, or ask the agent: %s send %q \"Commit your work.\"\n", brand.CLIBinary, v.Name)
		}
		return code
	}
	if *noWait {
		fmt.Fprintf(c.out, "%s is in the queue.\n", v.Name)
		return 0
	}
	l, said := made.Landing, ""
	for {
		words, ends, code := landingWords(l)
		if words != said {
			said = words
			if !ends {
				words += "…"
			}
			fmt.Fprintln(c.out, words)
		}
		if ends {
			if l.Detail.LogTail != "" && code != 0 {
				for line := range strings.SplitSeq(strings.TrimRight(l.Detail.LogTail, "\n"), "\n") {
					fmt.Fprintln(c.out, "  "+visible(line))
				}
			}
			return code
		}
		time.Sleep(400 * time.Millisecond)
		var now struct {
			Landing *landingRow `json:"landing"`
		}
		if err := c.call("session.get", map[string]string{"session_id": v.ID}, &now); err != nil {
			return c.fail(err)
		}
		if now.Landing == nil {
			return 0
		}
		l = *now.Landing
	}
}

func sessionFork(c *console, args []string) int {
	const usage = "fork [SESSION] [PROMPT] [--before N] [--name N] [--detach]"
	fs := newFlags("fork")
	before := fs.Int("before", 0, "copy only what came before the Nth last prompt")
	name := fs.String("name", "", "the name of the copy")
	detach := fs.Bool("detach", false, "do not open the copy here")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	v, err := c.find(one(words))
	if err != nil {
		return c.fail(err)
	}
	prompt := ""
	if len(words) > 1 {
		if prompt, err = c.readPrompt(words[1:]); err != nil {
			return c.fail(err)
		}
	}
	var seq any
	if *before > 0 {
		list, err := c.prompts(v.ID, *before)
		if err != nil {
			return c.fail(err)
		}
		if len(list) < *before {
			return c.fail(&ctl.Error{Code: "not_found", Message: fmt.Sprintf("This session has only %d prompts.", len(list))})
		}
		seq = list[*before-1].Seq
	}
	if *name == "" {
		if *name = nameOf(prompt); *name == "" {
			*name = v.Name + " copy"
		}
	}
	var made struct {
		Session sessionRow `json:"session"`
	}
	if err := c.call("session.fork", map[string]any{"session_id": v.ID, "seq": seq, "name": *name, "prompt": orNull(prompt)}, &made); err != nil {
		return c.fail(err)
	}
	if *detach || !c.interactive() {
		fmt.Fprintf(c.out, "Copied %s into %s. Open it here with: %s attach %s\n", v.Name, made.Session.Name, brand.CLIBinary, quoted(made.Session.Name))
		return 0
	}
	return c.attach(made.Session.ID)
}

func sessionRewind(c *console, args []string) int {
	const usage = "rewind [SESSION] [--prompts N] [--only files|conversation] [--yes]"
	fs := newFlags("rewind")
	n := fs.Int("prompts", 1, "how many prompts to go back")
	only := fs.String("only", "", "take back only the files or only the conversation")
	yes := fs.Bool("yes", false, "do not ask")
	words, code, done := c.flags(fs, usage, args)
	if done {
		return code
	}
	if len(words) > 1 || *n < 1 || *only != "" && *only != "files" && *only != "conversation" {
		return c.misused("rewind", usage, "takes one session")
	}
	v, err := c.find(one(words))
	if err != nil {
		return c.fail(err)
	}
	list, err := c.prompts(v.ID, *n)
	if err != nil {
		return c.fail(err)
	}
	if len(list) < *n {
		return c.fail(&ctl.Error{Code: "not_found", Message: fmt.Sprintf("This session has only %d prompts.", len(list))})
	}
	target := list[*n-1]
	what := "the conversation and the files"
	if *only != "" {
		what = "the " + *only
	}
	if !*yes && !c.confirm(fmt.Sprintf("Take %s of %s back to before “%s”?", what, v.Name, plain(target.Text, 60))) {
		fmt.Fprintln(c.out, "Nothing was changed.")
		return 1
	}
	var out struct {
		FilesChanged int `json:"files_changed"`
	}
	if err := c.call("session.rewind", map[string]any{"session_id": v.ID, "seq": target.Seq, "conversation": *only != "files", "files": *only != "conversation"}, &out); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.out, "%s is back before “%s”. %d files changed.\n", v.Name, plain(target.Text, 60), out.FilesChanged)
	return 0
}

func sessionEnd(c *console, args []string) int {
	const usage = "end SESSION"
	words, code, done := c.flags(newFlags("end"), usage, args)
	if done {
		return code
	}
	if len(words) != 1 {
		return c.misused("end", usage, "takes one session")
	}
	v, err := c.find(words[0])
	if err != nil {
		return c.fail(err)
	}
	if err := c.call("session.end", map[string]string{"session_id": v.ID}, nil); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.out, "Ended %s. Its branch and its folder stay.\n", v.Name)
	return 0
}
