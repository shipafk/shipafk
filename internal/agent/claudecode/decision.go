package claudecode

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
)

// The values of agent.Decision.Behavior.
const (
	behaviorAllow    = "allow"
	behaviorDeny     = "deny"
	behaviorTerminal = "terminal"
)

// editableTool is the only tool whose input a member may edit.
const editableTool = "Bash"

// planTool asks to leave plan mode. Its allow has to carry the input back.
const planTool = "ExitPlanMode"

// questionTool asks the member multiple-choice questions. Its allow has to carry the input
// back with the answers added.
const questionTool = "AskUserQuestion"

// defaultDenyMessage is what the agent reads when a member denies without a message.
const defaultDenyMessage = "Denied from the app."

// The marks of a bracketed paste, and the end mark in its 8-bit form.
const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
	pasteEndC1 = "\u009b201~"
)

var (
	errUnknownBehavior = errors.New("claudecode: unknown decision behavior")
	errNoSuggestion    = errors.New("claudecode: no suggestion with that index")
	errEditedTool      = errors.New("claudecode: the input of this tool cannot be edited")
	errEditedInput     = errors.New("claudecode: edited input is not a JSON object")
	errSuggestionRaw   = errors.New("claudecode: the suggestion is not a JSON object")
	errPlanInput       = errors.New("claudecode: plan input is not a JSON object")
	errPlanMode        = errors.New("claudecode: a plan cannot go on in this mode")
	errQuestionInput   = errors.New("claudecode: question input is not a JSON object")
	errAnswers         = errors.New("claudecode: the answers do not fit the questions")
)

type hookReply struct {
	HookSpecificOutput hookOutput `json:"hookSpecificOutput"`
}

type hookOutput struct {
	HookEventName string             `json:"hookEventName"`
	Decision      permissionDecision `json:"decision"`
}

type permissionDecision struct {
	Behavior           string            `json:"behavior"`
	UpdatedInput       json.RawMessage   `json:"updatedInput,omitempty"`
	UpdatedPermissions []json.RawMessage `json:"updatedPermissions,omitempty"`
	Message            string            `json:"message,omitempty"`
	Interrupt          bool              `json:"interrupt,omitempty"`
}

// EncodeDecision turns a member's decision into the reply to a PermissionRequest hook.
// The terminal behavior gives an empty object, so the agent shows its own prompt. An
// allow sends back the picked suggestion's own object, for a plan approval the input as it
// was asked, and for questions the input with the answers. With an error there are no bytes.
func (a *Adapter) EncodeDecision(d agent.Decision, req agent.ApprovalRequest) ([]byte, error) {
	var out permissionDecision
	switch d.Behavior {
	case behaviorTerminal:
		return []byte("{}"), nil
	case behaviorDeny:
		out = permissionDecision{Behavior: behaviorDeny, Message: d.Message, Interrupt: d.Interrupt}
		if out.Message == "" {
			out.Message = defaultDenyMessage
		}
	case behaviorAllow:
		out = permissionDecision{Behavior: behaviorAllow}
		if d.Suggestion != nil {
			// Match on Index: the list may leave some of the agent's entries out.
			i := slices.IndexFunc(req.Suggestions, func(s agent.Suggestion) bool { return s.Index == *d.Suggestion })
			if i < 0 {
				return nil, errNoSuggestion
			}
			raw := req.Suggestions[i].Raw
			if !isJSONObject(raw) {
				return nil, errSuggestionRaw
			}
			out.UpdatedPermissions = []json.RawMessage{raw}
		}
		if len(d.UpdatedInput) > 0 {
			if req.Tool != editableTool {
				return nil, errEditedTool
			}
			if !isJSONObject(d.UpdatedInput) {
				return nil, errEditedInput
			}
			out.UpdatedInput = d.UpdatedInput
		} else if req.Tool == planTool {
			if !isJSONObject(req.Input) {
				return nil, errPlanInput
			}
			out.UpdatedInput = req.Input
			if d.PermissionMode != "" {
				if !startMode(d.PermissionMode) {
					return nil, errPlanMode
				}
				mode, err := json.Marshal(map[string]string{"type": "setMode", "mode": d.PermissionMode, "destination": "session"})
				if err != nil {
					return nil, errPlanMode
				}
				out.UpdatedPermissions = []json.RawMessage{mode}
			}
		} else if req.Tool == questionTool {
			input, err := answeredInput(d.Answers, req)
			if err != nil {
				return nil, err
			}
			out.UpdatedInput = input
		}
	default:
		return nil, errUnknownBehavior
	}
	return json.Marshal(hookReply{HookSpecificOutput: hookOutput{
		HookEventName: "PermissionRequest",
		Decision:      out,
	}})
}

// answeredInput is the input of the question tool with "answers" added: an object from the
// text of each question to the picked label or the member's own words. Several picks are
// joined with commas, as the agent's documentation asks.
func answeredInput(answers []agent.Answer, req agent.ApprovalRequest) (json.RawMessage, error) {
	if len(req.Questions) == 0 || len(answers) != len(req.Questions) {
		return nil, errAnswers
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(req.Input, &input) != nil || input == nil {
		return nil, errQuestionInput
	}
	texts := make(map[string]string, len(answers))
	for i, q := range req.Questions {
		var picked []string
		for _, n := range answers[i].Options {
			if n < 0 || n >= len(q.Options) {
				return nil, errAnswers
			}
			picked = append(picked, q.Options[n])
		}
		if answers[i].Other != "" {
			picked = append(picked, answers[i].Other)
		}
		if len(picked) == 0 || len(picked) > 1 && !q.Multiple {
			return nil, errAnswers
		}
		texts[q.Text] = strings.Join(picked, ", ")
	}
	encoded, err := json.Marshal(texts)
	if err != nil {
		return nil, errAnswers
	}
	input["answers"] = encoded
	return json.Marshal(input)
}

func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(raw)
}

// PromptBytes is what to write to the PTY to submit a prompt: the text as a bracketed
// paste, then a carriage return. CRLF becomes LF. End-of-paste marks and every control
// character except tab and newline are removed, so the text cannot leave paste mode.
//
// Timing, for the caller: write the result in one write. No pause is needed before the
// carriage return (0, 50 and 250 ms were each reliable in 10 of 10 runs, tried on macOS
// only). A prompt written while the agent is busy is submitted at once.
//
// Without a text it is the carriage return alone, for a prompt that was typed and not
// submitted: the agent takes an empty paste for a picture in the clipboard and drops the
// carriage return after it.
//
// The agent may report the prompt with small changes, so never compare it byte for byte.
func (a *Adapter) PromptBytes(text string) []byte {
	if text == "" {
		return []byte("\r")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, pasteEnd, "")
	text = strings.ReplaceAll(text, pasteEndC1, "")
	text = strings.Map(func(r rune) rune {
		if r != '\t' && r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	return []byte(pasteStart + text + pasteEnd + "\r")
}

// InterruptBytes is what to write to the PTY to interrupt: one ESC.
func (a *Adapter) InterruptBytes() []byte {
	return []byte{0x1b}
}
