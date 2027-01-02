package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

// hookInput is the union of the event fields this adapter reads. Everything else in an
// event is ignored, the transcript path included: no transcript is ever read.
type hookInput struct {
	Source         string  `json:"source"`
	Model          *string `json:"model"`
	PermissionMode *string `json:"permission_mode"`

	Prompt *string `json:"prompt"`

	MessageID string  `json:"message_id"`
	Index     *int    `json:"index"`
	Final     *bool   `json:"final"`
	Delta     *string `json:"delta"`

	LastAssistantMessage string `json:"last_assistant_message"`

	// Only counted: the elements have no fields, so no command or description is decoded.
	BackgroundTasks []struct{} `json:"background_tasks"`

	ToolUseID    string          `json:"tool_use_id"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse toolResponse    `json:"tool_response"`
	DurationMS   int64           `json:"duration_ms"`
	Error        string          `json:"error"`

	PermissionSuggestions []json.RawMessage `json:"permission_suggestions"`

	NotificationType string  `json:"notification_type"`
	Message          *string `json:"message"`

	AgentType *string `json:"agent_type"`

	Trigger      string `json:"trigger"` // of a compaction: manual or auto
	Instructions string `json:"custom_instructions"`

	NewCwd string `json:"new_cwd"`
	Cwd    string `json:"cwd"`
}

// toolResponse holds what the cards need of a tool's result. A result that is not an
// object leaves it empty.
type toolResponse struct {
	Type         string  `json:"type"`
	Stdout       string  `json:"stdout"`
	Stderr       string  `json:"stderr"`
	Interrupted  bool    `json:"interrupted"`
	OriginalFile *string `json:"originalFile"`
}

type permissionSuggestion struct {
	Type        string `json:"type"`
	Behavior    string `json:"behavior"`
	Destination string `json:"destination"`
	Mode        string `json:"mode"`
	Rules       []struct {
		ToolName    string `json:"toolName"`
		RuleContent string `json:"ruleContent"`
	} `json:"rules"`
	Directories []string `json:"directories"`
}

// required lists, per known event, the fields it cannot be mapped without. An event that
// is not a key here is unknown and is ignored.
var required = map[string][]string{
	"SessionStart":       {"source"},
	"SessionEnd":         nil,
	"UserPromptSubmit":   {"prompt"},
	"MessageDisplay":     {"message_id", "index", "final", "delta"},
	"PreToolUse":         {"tool_use_id", "tool_name", "tool_input"},
	"PostToolUse":        {"tool_use_id", "tool_name"},
	"PostToolUseFailure": {"tool_use_id", "error"},
	"PermissionRequest":  {"tool_name", "tool_input"},
	"Notification":       {"notification_type"},
	"Stop":               nil,
	"StopFailure":        {"error"},
	"Interrupt":          nil,
	"SubagentStart":      {"agent_type"},
	"SubagentStop":       {"agent_type"},
	"PreCompact":         nil,
	"PostCompact":        nil,
	"CwdChanged":         {"cwd"},
}

func (in *hookInput) has(field string) bool {
	switch field {
	case "source":
		return in.Source != ""
	case "prompt":
		return in.Prompt != nil
	case "message_id":
		return in.MessageID != ""
	case "index":
		return in.Index != nil
	case "final":
		return in.Final != nil
	case "delta":
		return in.Delta != nil
	case "tool_use_id":
		return in.ToolUseID != ""
	case "tool_name":
		return in.ToolName != ""
	case "tool_input":
		return len(in.ToolInput) > 0 && in.ToolInput[0] == '{'
	case "error":
		return in.Error != ""
	case "notification_type":
		return in.NotificationType != ""
	case "message":
		return in.Message != nil
	case "agent_type":
		return in.AgentType != nil // the agent sends it empty for some subagents
	case "cwd":
		return in.NewCwd != "" || in.Cwd != ""
	}
	return false
}

// missing names the field and never its content.
func missing(event, field string) error {
	return fmt.Errorf("claudecode: %s event without a usable %q", event, field)
}

// Normalize turns one hook event into session events (SPEC 6.4). A PermissionRequest
// gives an approval request instead of events. SessionEnd gives nothing: the daemon writes
// session_ended. The agent reports a typed "/compact" with no prompt and no end of a turn, so
// both are made from the compaction events. Unknown events and
// unknown fields are ignored. Outputs are neither cut nor masked here.
func (a *Adapter) Normalize(raw agent.HookEvent) ([]agent.Event, *agent.ApprovalRequest, error) {
	fields, known := required[raw.Name]
	if !known {
		return nil, nil, nil
	}
	// One pass over the event, which may carry megabytes of output. A field of an
	// unexpected type stays empty and the rest still decodes.
	var in hookInput
	var typeErr *json.UnmarshalTypeError
	if err := json.Unmarshal(raw.Raw, &in); err != nil && !errors.As(err, &typeErr) {
		// The decoder's message can quote the event, so it is not passed on.
		return nil, nil, fmt.Errorf("claudecode: %s event is not valid JSON", raw.Name)
	}
	for _, f := range fields {
		if !in.has(f) {
			return nil, nil, missing(raw.Name, f)
		}
	}

	var out events
	switch raw.Name {
	case "SessionStart":
		out.add("session_started", map[string]any{"source": in.Source, "model": in.Model, "permission_mode": in.PermissionMode})
	case "UserPromptSubmit":
		// Attachments, device and queueing are known to the server only; it fills them in.
		text := unwrapPasted(*in.Prompt)
		out.add("user_prompt", map[string]any{"text": text, "attachments": []string{}, "by_device": nil, "queued": false})
		if n := len(pictureMark.FindAllString(text, -1)); n > 0 && out.err == nil {
			ev := &out.list[len(out.list)-1]
			ev.Pictures, ev.Bare = n, pictureMark.ReplaceAllString(text, "")
		}
	case "MessageDisplay":
		out.add("assistant_delta", map[string]any{"message_id": in.MessageID, "index": *in.Index, "final": *in.Final, "text": *in.Delta})
	case "PreToolUse":
		out.add("tool_started", map[string]any{"tool_use_id": in.ToolUseID, "tool": in.ToolName, "input": in.ToolInput})
	case "PostToolUse":
		out.add("tool_finished", toolFinished(&in))
	case "PostToolUseFailure":
		out.add("tool_failed", map[string]any{"tool_use_id": in.ToolUseID, "error": in.Error})
	case "PermissionRequest":
		req := &agent.ApprovalRequest{Tool: in.ToolName, Input: in.ToolInput, Suggestions: suggestions(in.PermissionSuggestions)}
		if in.ToolName == questionTool {
			req.Questions = questions(in.ToolInput)
		}
		return nil, req, nil
	case "Notification":
		switch in.NotificationType {
		case "idle_prompt", "agent_needs_input", "elicitation_dialog":
			if !in.has("message") {
				return nil, nil, missing(raw.Name, "message")
			}
			// A dialog of another program can only be filled in on the agent's own screen;
			// the other two are answered by sending a prompt.
			out.add("needs_input", map[string]any{"reason": in.NotificationType, "message": *in.Message, "terminal_only": in.NotificationType == "elicitation_dialog"})
		}
	case "Stop":
		if in.LastAssistantMessage != "" {
			out.add("assistant_message", map[string]any{"text": in.LastAssistantMessage})
		}
		out.add("turn_finished", struct{}{})
		if in.BackgroundTasks != nil && out.err == nil {
			n := len(in.BackgroundTasks)
			out.list[len(out.list)-1].Background = &n
		}
	case "Interrupt":
		out.add("turn_finished", struct{}{})
	case "StopFailure":
		out.add("turn_failed", map[string]any{"reason": in.Error})
	case "SubagentStart":
		out.add("subagent_started", map[string]any{"agent_type": *in.AgentType})
	case "SubagentStop":
		// Claude Code also ends helpers of its own after a turn, which have no type and were never
		// started for the member's task.
		if *in.AgentType != "" {
			out.add("subagent_finished", map[string]any{"agent_type": *in.AgentType})
		}
	case "PreCompact":
		if in.Trigger == compactByHand {
			text := strings.TrimSpace(compactCommand + " " + in.Instructions)
			out.add("user_prompt", map[string]any{"text": text, "attachments": []string{}, "by_device": nil, "queued": false})
		}
	case "PostCompact":
		out.add("compacted", struct{}{})
		if in.Trigger == compactByHand {
			out.add("turn_finished", struct{}{})
		}
	case "CwdChanged":
		cwd := in.NewCwd
		if cwd == "" {
			cwd = in.Cwd
		}
		out.add("cwd_changed", map[string]any{"cwd": cwd})
	}
	if out.err != nil {
		return nil, nil, fmt.Errorf("claudecode: %s event could not be encoded", raw.Name)
	}
	if in.PermissionMode != nil {
		for i := range out.list {
			out.list[i].PermissionMode = modeInForce(*in.PermissionMode)
		}
	}
	return out.list, nil, nil
}

// modeInForce names the mode that the agent runs in, also one that no session is started in
// from here: the member has to see that it asks less, or nobody. A mode that is not known is left out.
func modeInForce(mode string) string {
	switch mode {
	case "manual":
		return "default" // its newer name
	case "default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions":
		return mode
	}
	return ""
}

// A compaction that a person asked for, and the command that asks for it.
const (
	compactByHand  = "manual"
	compactCommand = "/compact"
)

// events collects the result and keeps the first encoding error.
type events struct {
	list []agent.Event
	err  error
}

func (e *events) add(kind string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		e.err = err
		return
	}
	e.list = append(e.list, agent.Event{Kind: kind, Payload: b})
}

var (
	pasteOpen  = regexp.MustCompile(`[\r\n]*<pasted_content\s+id="[^"<>]*"\s*>[\r\n]*`)
	pasteClose = regexp.MustCompile(`[\r\n]*</pasted_content(?:\s+id="[^"<>]*")?\s*>[\r\n]*`)

	// pictureMark is what the agent puts into a prompt in place of the path of a picture.
	pictureMark = regexp.MustCompile(`\[Image #[0-9]+\]`)
)

// unwrapPasted removes the marks the agent puts around a longer pasted text, and the
// line breaks around them. Text without an opening mark is left as it is.
func unwrapPasted(s string) string {
	if !pasteOpen.MatchString(s) {
		return s
	}
	return pasteClose.ReplaceAllString(pasteOpen.ReplaceAllString(s, ""), "")
}

func toolFinished(in *hookInput) map[string]any {
	r := &in.ToolResponse
	summary := map[string]any{}
	var output *string
	var diff *fileDiff
	switch in.ToolName {
	case "Bash", "PowerShell":
		text := r.Stdout
		if r.Stderr != "" {
			if text != "" && !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			text += r.Stderr
		}
		if text != "" {
			output = &text
		}
	case "Edit", "MultiEdit", "Write":
		if diff = editDiff(in.ToolName, in.ToolInput, r); diff != nil {
			summary["lines_added"], summary["lines_removed"] = diff.count("+"), diff.count("-")
		}
	}
	return map[string]any{
		"tool_use_id": in.ToolUseID,
		"ok":          !r.Interrupted,
		"duration_ms": in.DurationMS,
		"summary":     summary,
		"diff":        diff,
		"output":      output,
		"truncated":   false,
	}
}

type textEdit struct {
	Old        string `json:"old_string"`
	New        string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

type fileDiff struct {
	Path  string `json:"path"`
	Hunks []hunk `json:"hunks"`
}

type hunk struct {
	Header string     `json:"header"`
	Lines  []diffLine `json:"lines"`
}

type diffLine struct {
	T string `json:"t"`
	S string `json:"s"`
}

func (d *fileDiff) count(t string) int {
	n := 0
	for _, h := range d.Hunks {
		for _, l := range h.Lines {
			if l.T == t {
				n++
			}
		}
	}
	return n
}

// editDiff builds the diff of an edit or a write from the texts in the event. It gives
// nil when the event does not carry enough to say what changed.
func editDiff(tool string, input json.RawMessage, r *toolResponse) *fileDiff {
	var in struct {
		textEdit
		Path    string     `json:"file_path"`
		Content *string    `json:"content"`
		Edits   []textEdit `json:"edits"`
	}
	if json.Unmarshal(input, &in) != nil || in.Path == "" {
		return nil
	}
	d := &fileDiff{Path: in.Path}
	switch tool {
	case "Write":
		// An overwrite without the old text would show every line as added.
		if in.Content == nil || (r.OriginalFile == nil && r.Type == "update") {
			return nil
		}
		old := ""
		if r.OriginalFile != nil {
			old = *r.OriginalFile
		}
		d.Hunks = hunks(old, *in.Content)
	default:
		edits := in.Edits
		if tool == "Edit" {
			edits = []textEdit{in.textEdit}
		}
		if after, ok := applyEdits(r.OriginalFile, edits); ok {
			d.Hunks = hunks(*r.OriginalFile, after)
			break
		}
		// Without the whole file, each edit is compared on its own and its line numbers
		// count from the start of the replaced text.
		for _, e := range edits {
			d.Hunks = append(d.Hunks, hunks(e.Old, e.New)...)
		}
	}
	if len(d.Hunks) == 0 {
		return nil
	}
	return d
}

// applyEdits repeats the edits on the file as it was, so that the diff has the real
// context and line numbers.
func applyEdits(original *string, edits []textEdit) (string, bool) {
	if original == nil {
		return "", false
	}
	text := *original
	for _, e := range edits {
		if e.Old == "" || !strings.Contains(text, e.Old) {
			return "", false
		}
		n := 1
		if e.ReplaceAll {
			n = -1
		}
		text = strings.Replace(text, e.Old, e.New, n)
	}
	return text, true
}

const (
	contextLines = 3
	// maxEdits bounds the time and memory of the line comparison. Texts further apart
	// than this are shown as removed and added as a whole.
	maxEdits = 1000
)

// splitLines keeps each line's newline, so that a missing final newline is a change.
func splitLines(s string) []string {
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

// hunks compares two texts line by line and groups the changes as git does.
func hunks(before, after string) []hunk {
	a, b := splitLines(before), splitLines(after)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ops := make([]diffLine, 0, len(a)+len(b)-pre-suf)
	for _, s := range a[:pre] {
		ops = append(ops, diffLine{" ", s})
	}
	ops = append(ops, compare(a[pre:len(a)-suf], b[pre:len(b)-suf])...)
	for _, s := range a[len(a)-suf:] {
		ops = append(ops, diffLine{" ", s})
	}

	var out []hunk
	oldLine, newLine, done := 0, 0, 0 // lines of each text before ops[done]
	for i := 0; i < len(ops); i++ {
		if ops[i].T == " " {
			continue
		}
		start := max(i-contextLines, done)
		last := i
		for j := i + 1; j < len(ops) && j-last <= 2*contextLines+1; j++ {
			if ops[j].T != " " {
				last = j
			}
		}
		end := min(last+contextLines+1, len(ops))
		// Everything skipped between two hunks is context, present in both texts.
		oldLine += start - done
		newLine += start - done
		var h hunk
		oldN, newN := 0, 0
		for _, op := range ops[start:end] {
			if op.T != "+" {
				oldN++
			}
			if op.T != "-" {
				newN++
			}
			h.Lines = append(h.Lines, diffLine{op.T, strings.TrimSuffix(op.S, "\n")})
		}
		h.Header = fmt.Sprintf("@@ -%s +%s @@", span(oldLine, oldN), span(newLine, newN))
		out = append(out, h)
		oldLine += oldN
		newLine += newN
		done, i = end, end-1
	}
	return out
}

// span writes one side of a hunk header. An empty side names the line before it.
func span(before, n int) string {
	switch n {
	case 0:
		return fmt.Sprintf("%d,0", before)
	case 1:
		return fmt.Sprint(before + 1)
	}
	return fmt.Sprintf("%d,%d", before+1, n)
}

// compare is Myers' shortest edit script, with removed lines ahead of added ones in
// each block of changes.
func compare(a, b []string) []diffLine {
	n, m := len(a), len(b)
	limit := min(n+m, maxEdits)
	off := limit + 1
	v := make([]int, 2*limit+3)
	var trace [][]int
	found := -1
search:
	for d := 0; d <= limit; d++ {
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1]
			} else {
				x = v[off+k-1] + 1
			}
			for y := x - k; x < n && y < m && a[x] == b[y]; y++ {
				x++
			}
			v[off+k] = x
			if x >= n && x-k >= m {
				found = d
				break search
			}
		}
		trace = append(trace, slices.Clone(v[off-d:off+d+1]))
	}

	ops := make([]diffLine, 0, n+m)
	if found < 0 {
		for _, s := range a {
			ops = append(ops, diffLine{"-", s})
		}
		for _, s := range b {
			ops = append(ops, diffLine{"+", s})
		}
		return ops
	}
	x, y := n, m
	for d := found; d > 0; d-- {
		prev, k := trace[d-1], x-y // prev[i] belongs to diagonal i-(d-1)
		down := k == -d || (k != d && prev[k-1+d-1] < prev[k+1+d-1])
		pk := k - 1
		if down {
			pk = k + 1
		}
		px := prev[pk+d-1]
		start := px
		if !down {
			start++
		}
		for x > start {
			x, y = x-1, y-1
			ops = append(ops, diffLine{" ", a[x]})
		}
		if down {
			y--
			ops = append(ops, diffLine{"+", b[y]})
		} else {
			x--
			ops = append(ops, diffLine{"-", a[x]})
		}
		x, y = px, px-pk
	}
	for x > 0 {
		x--
		ops = append(ops, diffLine{" ", a[x]})
	}
	slices.Reverse(ops)
	for i := 0; i < len(ops); {
		j := i
		for j < len(ops) && ops[j].T != " " {
			j++
		}
		slices.SortStableFunc(ops[i:j], func(p, q diffLine) int {
			// "-" sorts after "+" as a byte, so the order is reversed.
			return strings.Compare(q.T, p.T)
		})
		i = j + 1
	}
	return ops
}

// scopes says how far a picked suggestion reaches.
var scopes = map[string]string{
	"session":         "for this session",
	"localSettings":   "in this project, only for you",
	"projectSettings": "in this project, for everyone",
	"userSettings":    "in all your projects",
}

// questions reads the input of the question tool. It gives nothing when a part that an
// answer needs is missing: the answers are named by the text of the question, so two equal
// texts cannot be told apart.
func questions(input json.RawMessage) []agent.Question {
	var in struct {
		Questions []struct {
			Question string `json:"question"`
			Options  []struct {
				Label string `json:"label"`
			} `json:"options"`
			MultiSelect bool `json:"multiSelect"`
		} `json:"questions"`
	}
	if json.Unmarshal(input, &in) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []agent.Question
	for _, q := range in.Questions {
		if q.Question == "" || seen[q.Question] || len(q.Options) == 0 {
			return nil
		}
		seen[q.Question] = true
		labels := make([]string, len(q.Options))
		for i, o := range q.Options {
			if o.Label == "" {
				return nil
			}
			labels[i] = o.Label
		}
		out = append(out, agent.Question{Text: q.Question, Options: labels, Multiple: q.MultiSelect})
	}
	return out
}

// suggestions labels each suggestion by what it does and keeps the agent's own object, which
// goes back when a member picks it. One that cannot be described truthfully is left out, and
// the others keep the agent's index.
func suggestions(in []json.RawMessage) []agent.Suggestion {
	var out []agent.Suggestion
	for i, raw := range in {
		var s permissionSuggestion
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		scope, ok := scopes[s.Destination]
		if !ok {
			continue
		}
		label := ""
		switch {
		case s.Type == "addRules" && s.Behavior == "allow":
			var rules []string
			for _, r := range s.Rules {
				switch {
				case r.ToolName == "": // cannot be named, so the suggestion is left out
				case r.RuleContent == "":
					rules = append(rules, r.ToolName)
				case r.ToolName == "Bash":
					rules = append(rules, r.RuleContent)
				default:
					rules = append(rules, r.ToolName+"("+r.RuleContent+")")
				}
			}
			if len(rules) > 0 && len(rules) == len(s.Rules) {
				label = "Always allow: " + strings.Join(rules, ", ")
			}
		case s.Type == "addDirectories" && len(s.Directories) > 0:
			label = "Allow access to " + strings.Join(s.Directories, ", ")
		case s.Type == "setMode" && s.Mode == "acceptEdits":
			label = "Accept all edits"
		}
		if label != "" {
			out = append(out, agent.Suggestion{Label: label + " " + scope, Index: i, Raw: raw})
		}
	}
	return out
}
