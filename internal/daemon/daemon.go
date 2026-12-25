// Package daemon is the server process skeleton: modules registered from wire_<name>.go
// files start in a fixed order and stop in reverse, sharing a typed service registry and
// one rotating JSON log. cmd/daemon only calls Main.
package daemon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/internal/version"
)

// Options configures one daemon run.
type Options struct {
	Layout    platform.Layout
	ForceRoot bool
	// ShowVersion is set by --version; Main prints the version and exits.
	ShowVersion bool
	// Geteuid is the effective-user lookup; nil means os.Geteuid.
	Geteuid func() int
}

// ExitError is what Run returns when a module asked with Deps.Exit for a code other than 0
// and everything stopped cleanly.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("daemon: exit with code %d", e.Code) }

// Run checks the user, opens the log, starts mods in order, waits for ctx to end or for
// Deps.Exit and stops them in reverse. A failing Init stops the modules started so far and
// returns its error.
func Run(ctx context.Context, opts Options, mods []Module) (err error) {
	geteuid := opts.Geteuid
	if geteuid == nil {
		geteuid = os.Geteuid
	}
	if err := platform.CheckNotRoot(geteuid(), opts.ForceRoot); err != nil {
		return err
	}
	if err := platform.CheckNotElevated(opts.ForceRoot); err != nil {
		return err
	}
	ordered, err := Sorted(mods)
	if err != nil {
		return err
	}
	log, closer, err := OpenLog(opts.Layout.Log)
	if err != nil {
		return fmt.Errorf("daemon: open log: %w", err)
	}
	defer func() {
		cerr := closer.Close()
		// A failure wins over the code a module asked for.
		if ex := (*ExitError)(nil); cerr != nil && errors.As(err, &ex) {
			err = nil
		}
		err = errors.Join(err, cerr)
	}()

	d := NewDeps()
	d.Log, d.Layout = log, opts.Layout
	log.Info("daemon starting", "version", version.Version, "modules", len(ordered))
	for _, m := range ordered {
		if err := m.Init(d); err != nil {
			log.Error("module failed", "module", m.Name, "err", err)
			return errors.Join(fmt.Errorf("daemon: module %s: %w", m.Name, err), d.stopAll())
		}
		log.Info("module started", "module", m.Name)
	}
	select {
	case <-ctx.Done():
	case <-d.exiting:
	}
	// Only an Exit from before the shutdown counts: a stop from outside stays 0.
	code := 0
	select {
	case <-d.exiting:
		code = d.exitCode
	default:
	}
	log.Info("daemon stopping")
	err = d.stopAll()
	log.Info("daemon stopped")
	if err == nil && code != 0 {
		return &ExitError{Code: code}
	}
	return err
}

func newFlags(opts *Options, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(brand.DaemonBinary, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.BoolVar(&opts.ForceRoot, "force-root", false, "run although the effective user is root")
	fs.BoolVar(&opts.ShowVersion, "version", false, "print the version and exit")
	return fs
}

// ParseFlags reads the daemon command line (--force-root, --version). It prints nothing;
// the error names the offending flag or argument. An argument is refused so that a command
// meant for the command-line program never starts a second daemon.
func ParseFlags(args []string) (Options, error) {
	var opts Options
	fs := newFlags(&opts, io.Discard)
	err := fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return opts, err
}

// Main is the body of cmd/daemon; it returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == update.SuperviseArg {
		return superviseMain(args[1:], stderr)
	}
	opts, err := ParseFlags(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintf(stdout, "Usage: %s [flags]\n", brand.DaemonBinary)
		newFlags(&Options{}, stdout).PrintDefaults()
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "%s: %v\n", brand.DaemonBinary, err)
		return 2
	case opts.ShowVersion:
		fmt.Fprintf(stdout, "%s %s\n", brand.DaemonBinary, version.Version)
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "%s: no home directory: %v\n", brand.DaemonBinary, err)
		return 1
	}
	opts.Layout = platform.Paths(runtime.GOOS, os.Getenv, home)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = Run(ctx, opts, Registered())
	var exit *ExitError
	switch {
	case errors.As(err, &exit):
		return exit.Code
	case err != nil:
		fmt.Fprintf(stderr, "%s: %v\n", brand.DaemonBinary, err)
		return 1
	}
	return 0
}
