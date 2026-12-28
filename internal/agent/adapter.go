// Package agent holds the normalized view of a coding agent (SPEC 3.8): the AgentAdapter
// interface, the types it speaks and the registry the adapters register in. The core
// speaks only these types. The one agent of the product lives in its own subpackage and
// is the only code that knows it by name.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"time"
)

// The two reasons Detect refuses an installation. Both reach a client as agent_missing.
var (
	ErrMissing = errors.New("agent: not installed")
	ErrTooOld  = errors.New("agent: installed version is too old")
)

// Env is an environment as KEY=value entries, the form os/exec takes.
type Env []string

// Installation is where an agent was found.
type Installation struct {
	Path    string
	Version string
}

// AuthState is whether a member is signed in, read from the agent's own status command.
type AuthState struct {
	SignedIn  bool
	Method    string    // how the member signed in, as the agent reports it
	Identity  string    // label for the signed-in account
	ExpiresAt time.Time // zero when the agent reports no expiry
}

// Command is a process to start in a PTY.
type Command struct {
	Argv []string
	Env  Env
	Dir  string
}

// SessionSpec is what an adapter needs to build the command and files of one session.
type SessionSpec struct {
	SessionID      string // the agent's own session id (a UUID)
	Name           string
	Dir            string // the session's working directory
	SettingsPath   string // the generated hook settings file
	Executable     string // absolute path of the command-line program, for the hook command
	PermissionMode string
	Model          string
	Env            Env
	AgentVersion   string // as Detect reported it; empty when unknown
}

// File is a file the adapter wants written before launch.
type File struct {
	Path string
	Data []byte
	Mode fs.FileMode
}

// Scope says whose configuration ConfigFiles describes.
type Scope string

// The scopes of configuration: the member's own, or one project's.
const (
	ScopeGlobal  Scope = "global"
	ScopeProject Scope = "project"
)

// ConfigFile is one piece of agent configuration: instructions, a skill or a setting.
type ConfigFile struct {
	Kind     string
	Root     string // absolute folder that Path is relative to
	Path     string // relative to Root, always with forward slashes
	Pattern  bool   // Path holds one "*" in place of the name; not a file, never listed
	ReadOnly bool   // may be read, never written or deleted
}

// HookEvent is one raw event the agent's hook delivered.
type HookEvent struct {
	Name string
	Raw  json.RawMessage
}

// Event is one normalized session event; Kind is a SPEC 6.4 kind.
type Event struct {
	Kind    string
	Payload json.RawMessage
	// Background is the number of background tasks the agent reported with this event; nil
	// means it reported none of this. It stays inside the daemon.
	Background *int `json:"-"`
	// Question marks an approval_requested event that asks questions instead of a
	// permission. It stays inside the daemon.
	Question bool `json:"-"`
	// Pictures is how many attached pictures the text of a user_prompt event has a mark of
	// the agent for, and Bare is that text without the marks. They stay inside the daemon.
	Pictures int    `json:"-"`
	Bare     string `json:"-"`
}

// Suggestion is a permission rule the member may pick with "always allow".
type Suggestion struct {
	Label string
	Index int
	Raw   json.RawMessage `json:"-"` // the agent's own object, sent back unchanged when picked; never sent to a client
}

// Question is one multiple-choice question that the agent asks the member.
type Question struct {
	Text     string
	Options  []string // the labels, in the order the agent gave them
	Multiple bool     // more than one option may be picked
}

// Answer is the member's answer to the Question at the same position.
type Answer struct {
	Options []int  // positions in Question.Options, ascending
	Other   string // the member's own words, if any
}

// ApprovalRequest is a tool call waiting for a member's decision.
type ApprovalRequest struct {
	Tool        string
	Input       json.RawMessage
	Suggestions []Suggestion
	// Questions is set when the call asks questions. Allowing it then takes Decision.Answers.
	Questions []Question
	ID        string // the approval id, set by the session intake
	Seq       int64  // the number of its approval_requested event
}

// Decision is the member's answer to an ApprovalRequest.
type Decision struct {
	Behavior     string          // allow, deny or terminal (answer in the terminal)
	Message      string          // shown to the agent on deny
	Interrupt    bool            // deny and stop
	Suggestion   *int            // index of the picked Suggestion, if any
	UpdatedInput json.RawMessage // the member's edited input, if any
	Answers      []Answer        // one for each of ApprovalRequest.Questions, in their order
}

// AgentAdapter is the only place that knows about a specific agent (SPEC 3.8).
type AgentAdapter interface {
	// ID is the adapter id an agent manifest names.
	ID() string
	// Detect finds the installation; it fails when the agent is missing or too old.
	Detect(ctx context.Context) (Installation, error)
	// AuthStatus reads the sign-in state under the member's environment.
	AuthStatus(ctx context.Context, memberEnv Env) (AuthState, error)
	// LoginCommand is the interactive sign-in to run in a PTY.
	LoginCommand(memberEnv Env) Command
	LaunchCommand(spec SessionSpec) Command
	ResumeCommand(spec SessionSpec) Command
	// HookConfig lists the files to write before launch.
	HookConfig(spec SessionSpec) []File
	Normalize(raw HookEvent) ([]Event, *ApprovalRequest, error)
	EncodeDecision(d Decision, req ApprovalRequest) ([]byte, error)
	// PromptBytes is what to write to the PTY to submit a prompt.
	PromptBytes(text string) []byte
	InterruptBytes() []byte
	ConfigFiles(scope Scope, projectDir string, memberEnv Env) []ConfigFile
}
