package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/internal/version"
)

// updateLogFile is the supervisor's step log in the logs directory (SPEC 5.3).
const updateLogFile = "update.log"

// superviseMain is the hidden mode `<daemon> update-supervise <job>`: the installed daemon
// binary, started detached by the daemon's Handoff, finishes the update with
// update.Supervise. It starts no module and opens no database; it logs to logs/update.log
// and prints at most one line on failure.
func superviseMain(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintf(stderr, "%s: usage: %s %s <job file>\n", brand.DaemonBinary, brand.DaemonBinary, update.SuperviseArg)
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "%s: no home directory: %v\n", brand.DaemonBinary, err)
		return 1
	}
	layout := platform.Paths(runtime.GOOS, os.Getenv, home)
	log, closeLog := openUpdateLog(layout.Logs)
	defer closeLog()
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "%s: cannot find its executable: %v\n", brand.DaemonBinary, err)
		return 1
	}
	sm, _ := platform.CurrentServiceManager() // nil when unsupported: Supervise then fails the update
	code := update.Supervise(context.Background(), args[0], update.SuperviseDeps{
		Exe:         exe,
		Current:     version.Version,
		ServiceName: platform.ServiceName(runtime.GOOS),
		DBPath:      layout.DB,
		Service:     sm,
		Health: func(ctx context.Context, endpoint string) (string, error) {
			var rep struct {
				Version string `json:"version"`
			}
			err := ctl.Call(ctx, endpoint, "status", nil, &rep)
			return rep.Version, err
		},
		Clock: clock.Real{},
		Log:   log,
	})
	if code != 0 {
		fmt.Fprintf(stderr, "%s: the update did not complete; see %s\n", brand.DaemonBinary, filepath.Join(layout.Logs, updateLogFile))
	}
	return code
}

// openUpdateLog opens logs/update.log for appending (0600, directory 0700). It is not
// rotated: one update writes a few lines. Without it the steps go nowhere.
func openUpdateLog(dir string) (*slog.Logger, func()) {
	if err := os.MkdirAll(dir, 0o700); err == nil {
		if f, err := os.OpenFile(filepath.Join(dir, updateLogFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			return slog.New(slog.NewJSONHandler(f, nil)), func() { f.Close() }
		}
	}
	return slog.New(slog.DiscardHandler), func() {}
}
