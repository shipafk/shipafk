// Package cli is the command-line client: flag-based subcommands registered from
// cmd_<name>.go files and dispatched by App. It uses only the standard flag package;
// each command parses its own flags. cmd/cli only calls Main.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/version"
)

// Command is one flag-based subcommand: Run gets the arguments after the command name
// and returns the process exit code.
type Command struct {
	Name    string
	Summary string
	Run     func(args []string, stdout, stderr io.Writer) int
	Hidden  bool // left out of the usage text; it still runs
}

// App is a subcommand dispatcher with no third-party parser.
type App struct {
	name string
	cmds []Command
}

// NewApp returns an empty App whose usage text names the program name.
func NewApp(name string) *App { return &App{name: name} }

// Register adds a subcommand; an empty or duplicate name, or a nil Run, panics.
func (a *App) Register(c Command) {
	if c.Name == "" || c.Run == nil {
		panic("cli: command needs a name and a Run function")
	}
	if slices.ContainsFunc(a.cmds, func(o Command) bool { return o.Name == c.Name }) {
		panic("cli: command " + c.Name + " registered twice")
	}
	a.cmds = append(a.cmds, c)
}

// Run dispatches args (without the program name) and returns the exit code.
func (a *App) Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		a.usage(stderr)
		return 2
	}
	switch args[0] {
	case "--help", "-h", "help":
		a.usage(stdout)
		return 0
	case "--version":
		fmt.Fprintf(stdout, "%s %s\n", a.name, version.Version)
		return 0
	}
	for _, c := range a.cmds {
		if c.Name == args[0] {
			return c.Run(args[1:], stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n", a.name, args[0])
	a.usage(stderr)
	return 2
}

func (a *App) usage(w io.Writer) {
	cmds := slices.SortedFunc(slices.Values(a.cmds), func(x, y Command) int { return strings.Compare(x.Name, y.Name) })
	cmds = slices.DeleteFunc(cmds, func(c Command) bool { return c.Hidden })
	width := 0
	for _, c := range cmds {
		width = max(width, len(c.Name))
	}
	fmt.Fprintf(w, "Usage: %s <command> [flags]\n\nCommands:\n", a.name)
	for _, c := range cmds {
		fmt.Fprintf(w, "  %-*s  %s\n", width, c.Name, c.Summary)
	}
	fmt.Fprintf(w, "\nRun '%s <command> --help' for the flags of a command, '%s --version' for the version.\n", a.name, a.name)
}

var std = NewApp(brand.CLIBinary)

// Register adds a subcommand to the default App, called from init in cmd_<name>.go files.
func Register(c Command) { std.Register(c) }

// Main runs the default App, named after the CLI binary brand constant.
func Main(args []string, stdout, stderr io.Writer) int { return std.Run(args, stdout, stderr) }

// daemonTimeout bounds one exchange of askDaemon.
const daemonTimeout = 30 * time.Second

// askDaemon sends one control command to the running daemon and decodes its answer into
// result. It prints why it failed to stderr and returns the exit code, 0 on success.
func askDaemon(method string, params, result any, stderr io.Writer) int {
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemonTimeout)
	defer cancel()
	err = ctl.Call(ctx, l.Ctl, method, params, result)
	var ce *ctl.Error
	switch {
	case errors.Is(err, ctl.ErrNotRunning):
		fmt.Fprintf(stderr, "%s: %s is not running. Start it with: %s\n", brand.CLIBinary, brand.Name, statusStartCommand())
		return 1
	case errors.As(err, &ce):
		fmt.Fprintf(stderr, "%s: the daemon answered: %s\n", brand.CLIBinary, ce.Message)
		return 1
	case err != nil:
		fmt.Fprintf(stderr, "%s: cannot reach the daemon: %v\n", brand.CLIBinary, err)
		return 1
	}
	return 0
}
