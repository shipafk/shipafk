package claudecode

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
)

// The time limits of the hooks, in seconds. A permission request waits a day for a
// member; no other hook may hold the agent up.
const (
	permissionHookTimeout = 86400
	otherHookTimeout      = 5
)

const permissionEvent = "PermissionRequest"

// launchHookEvents are the hook events every session registers.
var launchHookEvents = []string{
	"SessionStart", "SessionEnd", "UserPromptSubmit", "MessageDisplay", "PreToolUse",
	"PostToolUse", "PostToolUseFailure", permissionEvent, "Notification", "Stop",
	"StopFailure", "SubagentStart", "SubagentStop", "PreCompact", "PostCompact", "CwdChanged",
}

// interruptEvent reports a stopped turn. It is registered only from interruptSince on.
const interruptEvent = "Interrupt"

var interruptSince = []int{2, 1, 335}

var (
	sessionUUID   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	leadingSemver = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)
)

// The shape of the settings file.
type (
	settingsDoc struct {
		Hooks map[string][]settingsGroup `json:"hooks"`
	}
	settingsGroup struct {
		Hooks []settingsHook `json:"hooks"`
	}
	settingsHook struct {
		Type          string   `json:"type"`
		Command       string   `json:"command"`
		Args          []string `json:"args"`
		Timeout       int      `json:"timeout"`
		StatusMessage string   `json:"statusMessage,omitempty"`
		OnFailure     string   `json:"onFailure"`
	}
)

// LaunchCommand starts a new session in spec.Dir with spec.Env.
//
// It refuses bad input by returning a command without Argv, which the caller must check
// for: a session id that is not a UUID, a name with a control character, a permission mode
// other than empty, default, acceptEdits or plan, or a Dir or SettingsPath that is not
// absolute. bypassPermissions is refused on purpose.
func (a *Adapter) LaunchCommand(spec agent.SessionSpec) agent.Command {
	if strings.ContainsFunc(spec.Name, unicode.IsControl) {
		return agent.Command{}
	}
	return sessionCommand(spec, "--session-id", spec.SessionID, "--name", spec.Name)
}

// ForkCommand starts spec.SessionID as a copy of the conversation from, which goes on
// unchanged. It refuses bad input as LaunchCommand does.
func (a *Adapter) ForkCommand(from string, spec agent.SessionSpec) agent.Command {
	if !sessionUUID.MatchString(from) || from == spec.SessionID || strings.ContainsFunc(spec.Name, unicode.IsControl) {
		return agent.Command{}
	}
	return sessionCommand(spec, "--resume", from, "--fork-session", "--session-id", spec.SessionID, "--name", spec.Name)
}

// ResumeCommand resumes the session spec.SessionID. The permission mode and the model are
// passed again because the agent does not restore them.
//
// It refuses bad input as LaunchCommand does, by returning a command without Argv. The
// name is not used and so not checked.
func (a *Adapter) ResumeCommand(spec agent.SessionSpec) agent.Command {
	return sessionCommand(spec, "--resume", spec.SessionID)
}

// sessionCommand appends the settings file and the optional flags to the flags that name
// the session, or returns no command when the input is refused.
func sessionCommand(spec agent.SessionSpec, session ...string) agent.Command {
	if !sessionUUID.MatchString(spec.SessionID) ||
		!filepath.IsAbs(spec.Dir) || !filepath.IsAbs(spec.SettingsPath) {
		return agent.Command{}
	}
	if spec.PermissionMode != "" && !startMode(spec.PermissionMode) {
		return agent.Command{}
	}
	switch spec.Effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return agent.Command{}
	}
	argv := append([]string{program}, session...)
	argv = append(argv, "--settings", spec.SettingsPath)
	if spec.PermissionMode != "" {
		argv = append(argv, "--permission-mode", spec.PermissionMode)
	}
	if spec.Model != "" {
		argv = append(argv, "--model", spec.Model)
	}
	if spec.Effort != "" {
		argv = append(argv, "--effort", spec.Effort)
	}
	return agent.Command{Argv: argv, Env: spec.Env, Dir: spec.Dir}
}

// startMode says whether an agent may be started in mode. In "auto" the agent judges itself
// what is safe to run, and it falls back to asking where that mode is not available. The modes
// that check nothing are left out on purpose.
func startMode(mode string) bool {
	return mode == "default" || mode == "acceptEdits" || mode == "plan" || mode == "auto"
}

// HookConfig lists the one settings file to write before launch, which registers the
// hooks. The hook token is not in it: the hook command reads it from the environment.
//
// It lists nothing when the session id is not a UUID or when SettingsPath or Executable is
// not absolute.
func (a *Adapter) HookConfig(spec agent.SessionSpec) []agent.File {
	if !sessionUUID.MatchString(spec.SessionID) ||
		!filepath.IsAbs(spec.SettingsPath) || !filepath.IsAbs(spec.Executable) {
		return nil
	}
	data, err := hookSettings(spec.Executable, spec.SessionID, spec.AgentVersion)
	if err != nil {
		return nil
	}
	return []agent.File{{Path: spec.SettingsPath, Data: data, Mode: 0o600}}
}

// hookSettings encodes the settings file. Each hook runs executable directly, without a
// shell, so a path needs no quoting.
func hookSettings(executable, sessionID, version string) ([]byte, error) {
	events := launchHookEvents
	if reportsInterrupt(version) {
		events = append(slices.Clone(events), interruptEvent)
	}
	doc := settingsDoc{Hooks: make(map[string][]settingsGroup, len(events))}
	for _, event := range events {
		hook := settingsHook{
			Type:      "command",
			Command:   executable,
			Args:      []string{"hook", "claude", sessionID},
			Timeout:   otherHookTimeout,
			OnFailure: "continue",
		}
		if event == permissionEvent {
			hook.Timeout = permissionHookTimeout
			hook.StatusMessage = brand.ApprovalStatus
		}
		doc.Hooks[event] = []settingsGroup{{Hooks: []settingsHook{hook}}}
	}
	return json.Marshal(doc)
}

// reportsInterrupt says whether this version has the Interrupt hook. An empty or
// unreadable version does not.
func reportsInterrupt(version string) bool {
	m := leadingSemver.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	parts := make([]int, 0, len(m)-1)
	for _, digits := range m[1:] {
		n, err := strconv.Atoi(digits)
		if err != nil {
			return false
		}
		parts = append(parts, n)
	}
	return slices.Compare(parts, interruptSince) >= 0
}
