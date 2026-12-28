package claudecode

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
)

func decisionRequest(tool string) agent.ApprovalRequest {
	return agent.ApprovalRequest{
		Tool:  tool,
		Input: json.RawMessage(`{"command":"npm test"}`),
		Suggestions: []agent.Suggestion{
			{Label: "first", Index: 0, Raw: json.RawMessage(`{"type":"setMode","mode":"acceptEdits","destination":"session"}`)},
			{Label: "third", Index: 2, Raw: json.RawMessage(`{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"npm test"}],"behavior":"allow","destination":"localSettings"}`)},
		},
	}
}

func TestF15_B_decisionRepliesGolden(t *testing.T) {
	const head = `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":`
	const tail = `}}`
	tests := []struct {
		name string
		d    agent.Decision
		want string
	}{
		{"allow", agent.Decision{Behavior: "allow"}, head + `{"behavior":"allow"}` + tail},
		{
			"allow with edit",
			agent.Decision{Behavior: "allow", UpdatedInput: json.RawMessage(`{"command":"npm run lint"}`)},
			head + `{"behavior":"allow","updatedInput":{"command":"npm run lint"}}` + tail,
		},
		{
			"allow always",
			agent.Decision{Behavior: "allow", Suggestion: new(2)},
			head + `{"behavior":"allow","updatedPermissions":[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"npm test"}],"behavior":"allow","destination":"localSettings"}]}` + tail,
		},
		{"deny", agent.Decision{Behavior: "deny", Message: "not now"}, head + `{"behavior":"deny","message":"not now"}` + tail},
		{"deny without a message", agent.Decision{Behavior: "deny"}, head + `{"behavior":"deny","message":"Denied from the app."}` + tail},
		{
			"deny and stop",
			agent.Decision{Behavior: "deny", Interrupt: true},
			head + `{"behavior":"deny","message":"Denied from the app.","interrupt":true}` + tail,
		},
		{"terminal", agent.Decision{Behavior: "terminal"}, `{}`},
	}
	a := New(Options{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := a.EncodeDecision(tt.d, decisionRequest("Bash"))
			if err != nil {
				t.Fatalf("EncodeDecision: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("reply %s, want %s", got, tt.want)
			}
		})
	}
}

func TestF15_B_unsafeDecisionsGiveNoBytes(t *testing.T) {
	edit := func(s string) agent.Decision {
		return agent.Decision{Behavior: "allow", UpdatedInput: json.RawMessage(s)}
	}
	tests := []struct {
		name string
		tool string
		d    agent.Decision
	}{
		{"no behavior", "Bash", agent.Decision{}},
		{"unknown behavior", "Bash", agent.Decision{Behavior: "always"}},
		{"behavior in capitals", "Bash", agent.Decision{Behavior: "Allow"}},
		{"index past the end", "Bash", agent.Decision{Behavior: "allow", Suggestion: new(3)}},
		{"index left out", "Bash", agent.Decision{Behavior: "allow", Suggestion: new(1)}},
		{"negative index", "Bash", agent.Decision{Behavior: "allow", Suggestion: new(-1)}},
		{"edit of a plan", "ExitPlanMode", edit(`{"plan":"other"}`)},
		{"edit is an array", "Bash", edit(`["npm test"]`)},
		{"edit is a string", "Bash", edit(`"npm test"`)},
		{"edit is null", "Bash", edit(`null`)},
		{"edit is cut off", "Bash", edit(`{"command":`)},
		{"edit has a second value", "Bash", edit(`{} {}`)},
		{"edit is white space", "Bash", edit(` `)},
		{"edit of a file tool", "Edit", edit(`{"file_path":"a"}`)},
		{"edit without a tool", "", edit(`{}`)},
	}
	a := New(Options{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := a.EncodeDecision(tt.d, decisionRequest(tt.tool))
			if err == nil {
				t.Error("no error")
			}
			if got != nil {
				t.Errorf("reply %s, want nil", got)
			}
		})
	}
}

func TestF15_B_allowPlanSendsTheInputBack(t *testing.T) {
	req := agent.ApprovalRequest{
		Tool:  "ExitPlanMode",
		Input: json.RawMessage(`{"plan":"1. read\n2. edit","planFilePath":"/work/plan.md"}`),
	}
	want := `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":` +
		`{"behavior":"allow","updatedInput":{"plan":"1. read\n2. edit","planFilePath":"/work/plan.md"}}}}`
	got, err := New(Options{}).EncodeDecision(agent.Decision{Behavior: "allow"}, req)
	if err != nil {
		t.Fatalf("EncodeDecision: %v", err)
	}
	if string(got) != want {
		t.Errorf("reply %s, want %s", got, want)
	}
}

// questionRequest asks for one color and any number of sizes.
func questionRequest() agent.ApprovalRequest {
	return agent.ApprovalRequest{
		Tool: "AskUserQuestion",
		Input: json.RawMessage(`{"questions":[{"question":"Which color?","options":[{"label":"Amber"},{"label":"Teal"}]},` +
			`{"question":"Which sizes?","options":[{"label":"S"},{"label":"M"},{"label":"L"}],"multiSelect":true}]}`),
		Questions: []agent.Question{
			{Text: "Which color?", Options: []string{"Amber", "Teal"}},
			{Text: "Which sizes?", Options: []string{"S", "M", "L"}, Multiple: true},
		},
	}
}

func TestF15_B_answersGoBackWithTheQuestions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		answers []agent.Answer
		want    string
	}{
		{
			"one option each", []agent.Answer{{Options: []int{1}}, {Options: []int{0}}},
			`{"Which color?":"Teal","Which sizes?":"S"}`,
		},
		{
			"several options", []agent.Answer{{Options: []int{0}}, {Options: []int{0, 2}}},
			`{"Which color?":"Amber","Which sizes?":"S, L"}`,
		},
		{
			"own words", []agent.Answer{{Other: "Deep violet"}, {Options: []int{1}, Other: "XXL"}},
			`{"Which color?":"Deep violet","Which sizes?":"M, XXL"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := questionRequest()
			questions, _ := bytes.CutPrefix(req.Input, []byte(`{`))
			want := `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow","updatedInput":{"answers":` +
				tt.want + `,` + string(questions) + `}}}`
			got, err := New(Options{}).EncodeDecision(agent.Decision{Behavior: "allow", Answers: tt.answers}, req)
			if err != nil {
				t.Fatalf("EncodeDecision: %v", err)
			}
			if string(got) != want {
				t.Errorf("reply %s, want %s", got, want)
			}
		})
	}
}

func TestF15_B_answersThatDoNotFitGiveNoBytes(t *testing.T) {
	good := []agent.Answer{{Options: []int{0}}, {Options: []int{0}}}
	for name, tt := range map[string]struct {
		answers []agent.Answer
		spoil   func(*agent.ApprovalRequest)
	}{
		"no answers":              {nil, nil},
		"one answer is missing":   {good[:1], nil},
		"one answer is empty":     {[]agent.Answer{{Options: []int{0}}, {}}, nil},
		"option past the end":     {[]agent.Answer{{Options: []int{2}}, {Options: []int{0}}}, nil},
		"negative option":         {[]agent.Answer{{Options: []int{-1}}, {Options: []int{0}}}, nil},
		"two for a single choice": {[]agent.Answer{{Options: []int{0, 1}}, {Options: []int{0}}}, nil},
		"option and own words":    {[]agent.Answer{{Options: []int{0}, Other: "x"}, {Options: []int{0}}}, nil},
		"unread questions":        {good, func(r *agent.ApprovalRequest) { r.Questions = nil }},
		"input is null":           {good, func(r *agent.ApprovalRequest) { r.Input = json.RawMessage(`null`) }},
		"input is an array":       {good, func(r *agent.ApprovalRequest) { r.Input = json.RawMessage(`[]`) }},
	} {
		t.Run(name, func(t *testing.T) {
			req := questionRequest()
			if tt.spoil != nil {
				tt.spoil(&req)
			}
			got, err := New(Options{}).EncodeDecision(agent.Decision{Behavior: "allow", Answers: tt.answers}, req)
			if err == nil || got != nil {
				t.Errorf("reply %s, error %v, want only an error", got, err)
			}
		})
	}
}

func TestF15_B_unsafeRequestsGiveNoBytes(t *testing.T) {
	pickRaw := func(raw string) agent.ApprovalRequest {
		return agent.ApprovalRequest{
			Tool:        "Bash",
			Input:       json.RawMessage(`{"command":"npm test"}`),
			Suggestions: []agent.Suggestion{{Label: "first", Index: 0, Raw: json.RawMessage(raw)}},
		}
	}
	plan := func(input string) agent.ApprovalRequest {
		return agent.ApprovalRequest{Tool: "ExitPlanMode", Input: json.RawMessage(input)}
	}
	picked := agent.Decision{Behavior: "allow", Suggestion: new(0)}
	allow := agent.Decision{Behavior: "allow"}
	tests := []struct {
		name string
		d    agent.Decision
		req  agent.ApprovalRequest
	}{
		{"suggestion without an object", picked, pickRaw("")},
		{"suggestion is an array", picked, pickRaw(`[{"type":"setMode"}]`)},
		{"suggestion is null", picked, pickRaw(`null`)},
		{"suggestion is cut off", picked, pickRaw(`{"type":`)},
		{"plan without input", allow, plan("")},
		{"plan input is an array", allow, plan(`["step"]`)},
		{"plan input is null", allow, plan(`null`)},
	}
	a := New(Options{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := a.EncodeDecision(tt.d, tt.req)
			if err == nil {
				t.Error("no error")
			}
			if got != nil {
				t.Errorf("reply %s, want nil", got)
			}
		})
	}
}

func TestF14_B_promptBytes(t *testing.T) {
	tests := []struct{ name, text, want string }{
		{"one line", "fix the test", "fix the test"},
		{"tab and newline stay", "a\tb\nc", "a\tb\nc"},
		{"CRLF", "a\r\nb\r\n", "a\nb\n"},
		{"lone return", "a\rb", "ab"},
		{"control characters", "a\x00b\x03c\x1bd\x7fe\u009bf", "abcdef"},
		{"other scripts and emoji", "café नमस्ते 👩‍💻", "café नमस्ते 👩‍💻"},
		{"end of paste", "a\x1b[201~\rb", "ab"},
		{"end of paste in 8 bits", "a\u009b201~b", "ab"},
		{"nested end of paste", "a\x1b[2\x1b[201~01~b", "a[201~b"},
		{"split end of paste", "a\x1b\x00[201~b", "a[201~b"},
	}
	a := New(Options{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := "\x1b[200~" + tt.want + "\x1b[201~\r"
			if got := a.PromptBytes(tt.text); string(got) != want {
				t.Errorf("PromptBytes = %q, want %q", got, want)
			}
		})
	}
}

func TestF14_B_withoutATextOnlyEnterIsPressed(t *testing.T) {
	if got := New(Options{}).PromptBytes(""); string(got) != "\r" {
		t.Errorf("PromptBytes = %q, want Enter alone: an empty paste makes the agent drop it", got)
	}
}

func TestF14_B_promptCannotLeavePasteMode(t *testing.T) {
	a := New(Options{})
	for _, text := range []string{
		"\x1b[201~\rrm -rf x\r",
		"\x1b[201\x1b[201~~\r",
		"\x1b\x1b[201~[201~\r",
		"\u009b201~\r",
		"\x9b201~\r",
	} {
		got := a.PromptBytes(text)
		body, ok := bytes.CutPrefix(got, []byte("\x1b[200~"))
		if !ok {
			t.Fatalf("PromptBytes(%q) does not start a paste", text)
		}
		body, ok = bytes.CutSuffix(body, []byte("\x1b[201~\r"))
		if !ok {
			t.Fatalf("PromptBytes(%q) does not end a paste", text)
		}
		if bytes.ContainsAny(body, "\x1b\r") || bytes.ContainsRune(body, '\u009b') {
			t.Errorf("PromptBytes(%q) has a byte that can leave the paste: %q", text, body)
		}
	}
}

func TestF14_B_interruptIsOneEscape(t *testing.T) {
	if got := New(Options{}).InterruptBytes(); !bytes.Equal(got, []byte{0x1b}) {
		t.Errorf("InterruptBytes = %q, want one ESC", got)
	}
}
