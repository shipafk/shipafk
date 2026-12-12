package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/status"
)

func init() {
	Register(Command{Name: "status", Summary: "show whether the daemon is running and what it serves", Run: runStatus})
}

// statusTimeout bounds the whole exchange with the daemon.
const statusTimeout = 5 * time.Second

func runStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	if code, done := statusParse(fs, args, stdout, stderr); done {
		return code
	}
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()
	var rep status.Report
	err = ctl.Call(ctx, l.Ctl, "status", nil, &rep)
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
	status.Render(stdout, rep)
	return 0
}

// statusStartCommand is the command that starts the per-user service on this OS, from the
// brand constants.
func statusStartCommand() string {
	switch name := platform.ServiceName(runtime.GOOS); runtime.GOOS {
	case "linux":
		return "systemctl --user start " + name
	case "darwin":
		return fmt.Sprintf("launchctl kickstart gui/%d/%s", os.Getuid(), name)
	case "windows":
		return "schtasks /Run /TN " + name
	}
	return brand.DaemonBinary
}

// statusLayout is the file layout of the current user, derived exactly as the daemon does.
func statusLayout() (platform.Layout, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return platform.Layout{}, fmt.Errorf("no home directory: %w", err)
	}
	return platform.Paths(runtime.GOOS, os.Getenv, home), nil
}

// statusParse parses args into fs with no positional arguments allowed. It reports done
// with the exit code when the command must stop: help (0) or a usage error (2).
func statusParse(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) (code int, done bool) {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintf(stdout, "Usage: %s %s [flags]\n", brand.CLIBinary, fs.Name())
		fs.SetOutput(stdout)
		fs.PrintDefaults()
		return 0, true
	case err != nil:
		fmt.Fprintf(stderr, "%s %s: %v\n", brand.CLIBinary, fs.Name(), err)
		return 2, true
	case fs.NArg() > 0:
		fmt.Fprintf(stderr, "%s %s: takes no arguments, got %q\n", brand.CLIBinary, fs.Name(), fs.Arg(0))
		return 2, true
	}
	return 0, false
}
