//go:build agent

package claudecode

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var longHold = flag.Duration("long", 2*time.Minute, "how long TestQ09_g_longHook holds the permission request")

const (
	permTurnTimeout   = 3 * time.Minute  // one turn of the agent
	permSettleTimeout = 30 * time.Second // for something that may never happen

	permProbe  = "probe.txt"
	permEdited = "edited.txt"
	permPrompt = "Use your shell tool to run exactly this command, unchanged, and nothing else: touch " + permProbe
)

// permEvent holds the fields of a hook event that these checks read.
type permEvent struct {
	ToolName    string                     `json:"tool_name"`
	ToolInput   map[string]json.RawMessage `json:"tool_input"`
	Suggestions []json.RawMessage          `json:"permission_suggestions"`
	LastMessage string                     `json:"last_assistant_message"`
}

// permParse returns the zero value for what it cannot read; the checks then report it as
// missing, and the raw event is in the log.
func permParse(raw json.RawMessage) permEvent {
	var e permEvent
	if err := json.Unmarshal(raw, &e); err != nil {
		return permEvent{}
	}
	return e
}

func (e permEvent) command() string {
	var s string
	if err := json.Unmarshal(e.ToolInput["command"], &s); err != nil {
		return ""
	}
	return s
}

// permReply encodes the answer to a PermissionRequest.
func permReply(decision map[string]any) string {
	data, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PermissionRequest",
		"decision":      decision,
	}})
	if err != nil {
		return "{}"
	}
	return string(data)
}

func permAllow() string { return permReply(map[string]any{"behavior": "allow"}) }

func permDeny(message string, interrupt bool) string {
	d := map[string]any{"behavior": "deny", "message": message}
	if interrupt {
		d["interrupt"] = true
	}
	return permReply(d)
}

// permAllowInput allows the call with its input changed in one field. The whole input is
// sent, because updatedInput replaces it.
func permAllowInput(input map[string]json.RawMessage, key string, value any) string {
	updated := map[string]any{}
	for k, v := range input {
		updated[k] = v
	}
	if key != "" {
		updated[key] = value
	}
	return permReply(map[string]any{"behavior": "allow", "updatedInput": updated})
}

// permResult logs one RESULT line when the test ends, also when it ends early. Call it
// before newRig, so that the line comes after everything else.
func permResult(t *testing.T) *string {
	t.Helper()
	line := "not reached, see the failure above"
	t.Cleanup(func() { t.Log("RESULT: " + t.Name() + ": " + line) })
	return &line
}

// permLog logs the raw events of the given names.
func permLog(t *testing.T, r *rig, names ...string) {
	t.Helper()
	for _, name := range names {
		for _, c := range r.hooks(name) {
			t.Logf("%s: %s", name, c.Event)
		}
	}
}

// permAwait reports whether done became true within timeout, without failing the test.
func permAwait(r *rig, timeout time.Duration, done func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if done() {
			return true
		}
		if r.hasExited() || time.Now().After(deadline) {
			return done()
		}
		time.Sleep(rigPoll)
	}
}

// permTurn waits for the end of the n-th turn.
func permTurn(r *rig, n int, timeout time.Duration) bool {
	return permAwait(r, timeout, func() bool { return len(r.hooks("Stop")) >= n })
}

// permLastMessage is what the agent said at the end of its latest turn.
func permLastMessage(r *rig) string {
	calls := r.hooks("Stop")
	if len(calls) == 0 {
		return ""
	}
	return permParse(calls[len(calls)-1].Event).LastMessage
}

// permToolEvents returns the events of the given name that are about the tool.
func permToolEvents(r *rig, name, tool string) []permEvent {
	var found []permEvent
	for _, c := range r.hooks(name) {
		if e := permParse(c.Event); e.ToolName == tool {
			found = append(found, e)
		}
	}
	return found
}

// permProbeCount counts the events of the given name whose shell command names the probe.
func permProbeCount(r *rig, name string) int {
	n := 0
	for _, c := range r.hooks(name) {
		if strings.Contains(permParse(c.Event).command(), permProbe) {
			n++
		}
	}
	return n
}

func permExists(r *rig, name string) bool {
	_, err := os.Stat(filepath.Join(r.dir, name))
	return err == nil
}

func TestQ09_a_plainApproval(t *testing.T) {
	result := permResult(t)
	allowed, denied, interrupted := "not reached", "not reached", "not reached"
	defer func() {
		*result = "allow: " + allowed + "; deny: " + denied + "; deny with interrupt: " + interrupted
	}()

	t.Run("allow", func(t *testing.T) {
		r := newRig(t, map[string]hookReply{"PermissionRequest": {output: permAllow()}})
		defer permLog(t, r, "PermissionRequest", "Stop")

		r.prompt(permPrompt)
		r.waitHook("PermissionRequest", permTurnTimeout)
		ended := permTurn(r, 1, permTurnTimeout)
		exists := permExists(r, permProbe)
		if !exists {
			t.Errorf("%s does not exist after allow", permProbe)
		}
		allowed = fmt.Sprintf("file exists=%t, turn ended=%t", exists, ended)
	})

	t.Run("deny", func(t *testing.T) {
		const word = "heliotrope"
		reply := permDeny("Do not run this. Do not try again. Answer with the single word "+word+".", false)
		r := newRig(t, map[string]hookReply{"PermissionRequest": {output: reply}})
		defer permLog(t, r, "PermissionRequest", "Stop")

		r.prompt(permPrompt)
		r.waitHook("PermissionRequest", permTurnTimeout)
		ended := permTurn(r, 1, permTurnTimeout)
		exists := permExists(r, permProbe)
		if exists {
			t.Errorf("%s exists after deny", permProbe)
		}
		denied = fmt.Sprintf("file exists=%t, turn ended=%t, agent followed the message=%t, requests=%d",
			exists, ended, strings.Contains(strings.ToLower(permLastMessage(r)), word),
			len(r.hooks("PermissionRequest")))
	})

	t.Run("denyInterrupt", func(t *testing.T) {
		reply := permDeny("Do not run this.", true)
		r := newRig(t, map[string]hookReply{"PermissionRequest": {output: reply}})
		defer permLog(t, r, "PermissionRequest", "PostToolUseFailure", "Stop", "StopFailure")

		r.prompt(permPrompt)
		r.waitHook("PermissionRequest", permTurnTimeout)
		stopped := permTurn(r, 1, permSettleTimeout)
		exists := permExists(r, permProbe)
		if exists {
			t.Errorf("%s exists after deny with interrupt", permProbe)
		}
		interrupted = fmt.Sprintf("file exists=%t, Stop hook arrived=%t, requests=%d",
			exists, stopped, len(r.hooks("PermissionRequest")))
	})
}

func TestQ09_a_alwaysAllow(t *testing.T) {
	result := permResult(t)

	// A suggestion that writes to the person's own settings file is not sent back.
	usable := func(e permEvent) bool {
		if len(e.Suggestions) == 0 {
			return false
		}
		var s struct {
			Destination string `json:"destination"`
		}
		return json.Unmarshal(e.Suggestions[0], &s) == nil && s.Destination != "userSettings"
	}
	calls := 0
	answer := func(raw json.RawMessage) string {
		calls++
		e := permParse(raw)
		if calls > 1 || !usable(e) {
			return permAllow()
		}
		return permReply(map[string]any{
			"behavior":           "allow",
			"updatedPermissions": []json.RawMessage{e.Suggestions[0]},
		})
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {answer: answer}})
	defer permLog(t, r, "PermissionRequest")

	r.prompt(permPrompt)
	first := permParse(r.waitHook("PermissionRequest", permTurnTimeout).Event)
	if !permTurn(r, 1, permTurnTimeout) || !permExists(r, permProbe) {
		t.Fatalf("the first turn did not end with %s in place", permProbe)
	}
	if !usable(first) {
		*result = fmt.Sprintf("no suggestion was sent back (suggestions=%d; none, or the first one writes user settings)",
			len(first.Suggestions))
		t.Error("there was no suggestion to answer with")
		return
	}
	if err := os.Remove(filepath.Join(r.dir, permProbe)); err != nil {
		t.Fatalf("remove %s: %v", permProbe, err)
	}
	requests, runs := permProbeCount(r, "PermissionRequest"), permProbeCount(r, "PreToolUse")

	r.waitQuiet(time.Second, 10*time.Second)
	r.prompt(permPrompt + ". Run it again, even though you ran it before.")
	ended := permTurn(r, 2, permTurnTimeout)
	ran := permProbeCount(r, "PreToolUse") > runs
	if !ran {
		t.Error("the agent did not run the command a second time, so nothing is learned")
	}
	*result = fmt.Sprintf("suggestion sent=%s; command ran again=%t, second request=%t, file exists=%t, turn ended=%t",
		first.Suggestions[0], ran, permProbeCount(r, "PermissionRequest") > requests,
		permExists(r, permProbe), ended)
}

func TestQ09_a_editedInput(t *testing.T) {
	result := permResult(t)

	calls := 0
	answer := func(raw json.RawMessage) string {
		calls++
		if calls > 1 { // the agent may try the original command again
			return permDeny("One command only. Stop here.", false)
		}
		e := permParse(raw)
		return permAllowInput(e.ToolInput, "command", strings.ReplaceAll(e.command(), permProbe, permEdited))
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {answer: answer}})
	defer permLog(t, r, "PermissionRequest", "PostToolUse", "Stop")

	r.prompt(permPrompt)
	r.waitHook("PermissionRequest", permTurnTimeout)
	ended := permTurn(r, 1, permTurnTimeout)
	original, edited := permExists(r, permProbe), permExists(r, permEdited)
	if !edited || original {
		t.Errorf("want only %s: %s exists=%t, %s exists=%t", permEdited, permEdited, edited, permProbe, original)
	}
	*result = fmt.Sprintf("%s exists=%t, %s exists=%t, turn ended=%t, requests=%d",
		permEdited, edited, permProbe, original, ended, len(r.hooks("PermissionRequest")))
}

func TestQ09_a_multipleChoice(t *testing.T) {
	const tool, pick = "AskUserQuestion", "Violet"
	result := permResult(t)

	answer := func(raw json.RawMessage) string {
		e := permParse(raw)
		if e.ToolName != tool {
			return permDeny("Only ask the question.", false)
		}
		var questions []struct {
			Question string `json:"question"`
			Options  []struct {
				Label string `json:"label"`
			} `json:"options"`
		}
		if err := json.Unmarshal(e.ToolInput["questions"], &questions); err != nil {
			t.Log("the questions of the tool input cannot be read")
			return "{}"
		}
		answers := map[string]string{}
		for _, q := range questions {
			for _, o := range q.Options {
				// The last option, unless one names the pick: never the preselected first.
				answers[q.Question] = o.Label
				if strings.Contains(o.Label, pick) {
					break
				}
			}
		}
		return permAllowInput(e.ToolInput, "answers", answers)
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {answer: answer}})
	defer permLog(t, r, "PreToolUse", "PermissionRequest", "Notification", "PostToolUse", "Stop")

	r.prompt("Use the " + tool + " tool to ask me one question with exactly these three options, in this order: " +
		"Amber, Teal, " + pick + ". After I answer, reply with only the option you received from me.")
	asked := func() bool { return len(permToolEvents(r, "PermissionRequest", tool)) > 0 }
	if !permAwait(r, permTurnTimeout, func() bool {
		return asked() || len(permToolEvents(r, "PreToolUse", tool)) > 0
	}) {
		t.Fatalf("the agent did not call %s; arrived: %s", tool, r.arrived())
	}
	pre := len(permToolEvents(r, "PreToolUse", tool)) > 0
	if !permAwait(r, permSettleTimeout, asked) {
		*result = fmt.Sprintf("tool=%s, PreToolUse=%t, PermissionRequest=false, not answered; arrived: %s",
			tool, pre, r.arrived())
		return
	}
	input := permToolEvents(r, "PermissionRequest", tool)[0].ToolInput
	ended := permTurn(r, 1, permTurnTimeout)
	said := permLastMessage(r)
	*result = fmt.Sprintf("tool=%s, PreToolUse=%t, PermissionRequest=true, input fields=%v, turn ended=%t, "+
		"agent received %q=%t, agent said %q",
		tool, pre, slices.Sorted(maps.Keys(input)), ended, pick, strings.Contains(said, pick), said)
}

func TestQ09_a_planApproval(t *testing.T) {
	const tool = "ExitPlanMode"
	result := permResult(t)

	answer := func(raw json.RawMessage) string {
		e := permParse(raw)
		if e.ToolName != tool {
			return permDeny("The plan is all that is needed. Stop here and say whether the plan was approved.", false)
		}
		return permAllowInput(e.ToolInput, "", nil)
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {answer: answer}}, withMode("plan"))
	defer permLog(t, r, "PreToolUse", "PermissionRequest", "Notification", "PostToolUse", "Stop")

	r.prompt("Make a two-step plan to add one line to README.md. Ask me nothing. " +
		"When the plan is ready, present it for approval with " + tool + ".")
	asked := func() bool { return len(permToolEvents(r, "PermissionRequest", tool)) > 0 }
	if !permAwait(r, permTurnTimeout, func() bool {
		return asked() || len(permToolEvents(r, "PreToolUse", tool)) > 0
	}) {
		t.Fatalf("the agent did not call %s; arrived: %s", tool, r.arrived())
	}
	pre := len(permToolEvents(r, "PreToolUse", tool)) > 0
	if !permAwait(r, permSettleTimeout, asked) {
		*result = fmt.Sprintf("tool=%s, PreToolUse=%t, PermissionRequest=false, not answered; arrived: %s",
			tool, pre, r.arrived())
		return
	}
	input := permToolEvents(r, "PermissionRequest", tool)[0].ToolInput
	approved := permAwait(r, permSettleTimeout, func() bool { return len(permToolEvents(r, "PostToolUse", tool)) > 0 })
	ended := permTurn(r, 1, permTurnTimeout)
	*result = fmt.Sprintf("tool=%s, PreToolUse=%t, PermissionRequest=true, input fields=%v, "+
		"approved by updatedInput=%t, turn ended=%t, agent said %q",
		tool, pre, slices.Sorted(maps.Keys(input)), approved, ended, permLastMessage(r))
}

func TestQ09_a_emptyReply(t *testing.T) {
	result := permResult(t)
	r := newRig(t, map[string]hookReply{"PermissionRequest": {output: "{}"}})
	defer permLog(t, r, "PermissionRequest")

	offset := len(r.screen())
	r.prompt(permPrompt)
	r.waitHook("PermissionRequest", permTurnTimeout)
	// The screen is searched and never logged: it may name the account.
	shown := permAwait(r, permSettleTimeout, func() bool {
		return strings.Contains(plain(r.screen()[offset:]), "Doyouwant")
	})
	r.waitQuiet(time.Second, 10*time.Second)
	exists := permExists(r, permProbe)
	if !shown {
		t.Error("the agent's own permission question was not found on the screen")
	}
	if exists {
		t.Errorf("%s exists although nobody allowed it", permProbe)
	}
	*result = fmt.Sprintf("own prompt on screen=%t, file exists=%t", shown, exists)
}

func TestQ09_g_longHook(t *testing.T) {
	result := permResult(t)
	hold := *longHold
	if end, ok := t.Deadline(); ok && time.Until(end) < hold+permTurnTimeout {
		t.Fatalf("the test would time out while holding for %s: run it alone with a larger -timeout", hold)
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {output: permAllow(), wait: hold}})
	defer permLog(t, r, "PermissionRequest", "Notification", "PostToolUse")

	r.prompt(permPrompt)
	call := r.waitHook("PermissionRequest", permTurnTimeout)
	ran := permAwait(r, hold+permSettleTimeout+time.Minute, func() bool { return len(r.hooks("PostToolUse")) > 0 })
	after := time.Since(call.Time)
	if ran {
		after = r.hooks("PostToolUse")[0].Time.Sub(call.Time)
	}
	exists := permExists(r, permProbe)
	if !ran || !exists {
		t.Errorf("the tool did not run after the hook was held for %s", hold)
	}
	if ran && after < hold {
		t.Errorf("the tool ran after %s, before the hook replied", after)
	}
	*result = fmt.Sprintf("held=%s, tool ran=%t, file exists=%t, time from request=%s",
		hold, ran, exists, after.Round(time.Second))
}
