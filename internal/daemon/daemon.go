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

// Run checks the user, opens the log, starts mods in order, waits for ctx to end and stops
// them in reverse. A failing Init stops the modules started so far and returns its error.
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
	defer func() { err = errors.Join(err, closer.Close()) }()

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
	<-ctx.Done()
	log.Info("daemon stopping")
	err = d.stopAll()
	log.Info("daemon stopped")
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
// the error names the offending flag.
func ParseFlags(args []string) (Options, error) {
	var opts Options
	err := newFlags(&opts, io.Discard).Parse(args)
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
	if err := Run(ctx, opts, Registered()); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.DaemonBinary, err)
		return 1
	}
	return 0
}
