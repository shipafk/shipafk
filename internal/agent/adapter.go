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
	Effort         string // how much the agent thinks; empty for its own default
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
	// PermissionMode is the mode the agent said it is in with this event, when it is one the
	// server can start it in; else empty. It stays inside the daemon.
	PermissionMode string `json:"-"`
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
	// PermissionMode, on the allow of a plan, is the mode the agent goes on in; empty: its own
	// choice.
	PermissionMode string
}

// SlashCommand is one thing a member may type after a slash.
type SlashCommand struct {
	Name, Description string
	Source            CommandSource
}

// CommandSource says whose command a SlashCommand is.
type CommandSource string

// The sources of commands.
const (
	CommandOfAgent   CommandSource = "agent"
	CommandOfMember  CommandSource = "member"
	CommandOfProject CommandSource = "project"
)

// StartQuestion is what an agent asks on its first screen, before it does anything and
// before any of its hooks runs. The member answers it like a permission.
type StartQuestion struct {
	Tool  string          // the name the request has for the member
	Input json.RawMessage // what it is about, an object
	// Accept answers yes. Any other answer ends the session. nil: the adapter does not know
	// the question, so only the agent's own terminal can answer it, and nothing is typed.
	Accept Dialog
	// Plain says that the answer only changes how the agent's terminal looks. Accept is used
	// then without asking the member.
	Plain bool
	// Refused is why the session ended when the member answered no.
	Refused string
}

// Dialog walks through a menu that the agent draws in its terminal. The caller shows it the
// screen, writes what it answers and shows it the next screen, until it is done or gives up.
type Dialog interface {
	// Open is what to write to open the menu.
	Open() []byte
	// Next looks at the screen, one string for each row. wait means that the screen is not
	// ready: the same step is asked again later. Otherwise write goes to the terminal, and
	// done says that nothing more follows. An error ends the walk; Leave is written then.
	Next(screen []string) (write []byte, wait, done bool, err error)
	// Leave is what closes the menu without choosing anything.
	Leave() []byte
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
	// ForkCommand starts spec.SessionID as a copy of the conversation from.
	ForkCommand(from string, spec SessionSpec) Command
	// HookConfig lists the files to write before launch.
	HookConfig(spec SessionSpec) []File
	Normalize(raw HookEvent) ([]Event, *ApprovalRequest, error)
	EncodeDecision(d Decision, req ApprovalRequest) ([]byte, error)
	// PromptBytes is what to write to the PTY to submit a prompt.
	PromptBytes(text string) []byte
	InterruptBytes() []byte
	// StartQuestion reads the first screen of an agent that is running in dir. It is nil when
	// the screen asks nothing.
	StartQuestion(screen []string, dir string) *StartQuestion
	// RewindDialog takes the conversation back to before prompt. skip is how many later
	// prompts begin with the same line.
	RewindDialog(prompt string, skip int) Dialog
	// Commands lists what a member may type after a slash in the checkout projectDir.
	Commands(projectDir string, memberEnv Env) []SlashCommand
	ConfigFiles(scope Scope, projectDir string, memberEnv Env) []ConfigFile
}
