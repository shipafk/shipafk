package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/update"
)

func init() {
	Register(Command{Name: "update", Summary: "update to the latest release (--check only looks)", Run: runUpdate})
}

// updateTimeout bounds the exchange with the daemon, which asks the release host inside it.
const updateTimeout = 30 * time.Second

func runUpdate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	check := fs.Bool("check", false, "only look for a newer version and change nothing")
	if code, done := statusParse(fs, args, stdout, stderr); done {
		return code
	}
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), updateTimeout)
	defer cancel()
	var rep update.Report
	err = ctl.Call(ctx, l.Ctl, update.CtlCommand, map[string]bool{"check": *check}, &rep)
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
	renderUpdate(stdout, rep)
	return 0
}

// renderUpdate prints the versions only: no release URL, no file path.
func renderUpdate(w io.Writer, r update.Report) {
	switch {
	case r.Started:
		fmt.Fprintf(w, "Updating %s from %s to %s.", brand.Name, r.Current, r.Available)
		if r.SessionsToPark > 0 {
			fmt.Fprintf(w, " %d session(s) will be parked and resumed.", r.SessionsToPark)
		}
		fmt.Fprintf(w, "\nThe daemon restarts once the new version is verified. Follow it with: %s status\n", brand.CLIBinary)
	case r.Available != "":
		fmt.Fprintf(w, "%s %s is installed, %s is available. Install it with: %s update\n", brand.Name, r.Current, r.Available, brand.CLIBinary)
	default:
		fmt.Fprintf(w, "%s %s is up to date.\n", brand.Name, r.Current)
	}
}
