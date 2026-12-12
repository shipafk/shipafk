package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/platform"
)

// UninstallOptions are the flags of `uninstall`.
type UninstallOptions struct {
	KeepData bool // --keep-data
}

// removeBinary deletes p; a file that is already gone is fine. Windows refuses to delete a
// program while it runs, and `uninstall` is run by the installed CLI itself (running is true
// then): on Windows that one failure is not an error, the file is left (kept is true) and the
// caller tells the user, so the data directory is still removed. Anywhere else it is an error.
func removeBinary(p, goos string, running bool) (kept bool, err error) {
	err = os.Remove(p)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if goos == "windows" && running {
		return true, nil
	}
	return false, err
}

// Uninstall stops and removes the service and the two binaries; it removes the data
// directory (keys, database, config, logs) unless opts.KeepData is set. It removes nothing
// else: not other files in the binary directory, not the workspace root, not adopted project
// folders. Running it again after a full uninstall succeeds and does nothing.
func Uninstall(ctx context.Context, opts UninstallOptions, env Env) error {
	e, err := env.resolve()
	if err != nil {
		return fmt.Errorf("uninstall: %w", err)
	}
	goos := runtime.GOOS
	name := platform.ServiceName(goos)
	if name == "" {
		return fmt.Errorf("uninstall: %w", platform.ErrUnsupported)
	}
	l := platform.Paths(goos, e.Getenv, e.Home)
	binDir := BinDir(goos, e.Getenv, e.Home)

	if !opts.KeepData {
		// The workspace root is the user's, never part of what uninstall removes. Only a
		// missing settings file proves there is none; a file that cannot be read stops the
		// uninstall before anything is changed, as it stops install.
		cfg, err := config.Load(l.Config)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("uninstall: cannot tell where the workspace root is, fix or remove the settings, or use --keep-data (nothing was changed): %w", err)
		default:
			if rel, err := filepath.Rel(l.Data, cfg.WorkspaceRoot); err == nil && filepath.IsLocal(rel) {
				return fmt.Errorf("uninstall: the workspace root %s is inside the data directory %s; move it away or use --keep-data (nothing was changed)", cfg.WorkspaceRoot, l.Data)
			}
		}
	}

	st, err := e.Service.Status(name)
	if err != nil {
		return fmt.Errorf("uninstall: service state: %w", err)
	}
	if st.Installed {
		if err := e.Service.Uninstall(name); err != nil {
			return fmt.Errorf("uninstall: remove the service %s: %w", name, err)
		}
		fmt.Fprintf(e.Out, "Service %s stopped and removed\n", name)
	}
	self, _ := e.Executable()
	var left []string
	for _, bin := range []string{brand.DaemonBinary, brand.CLIBinary} {
		p := filepath.Join(binDir, exeName(bin))
		kept, err := removeBinary(p, goos, self != "" && same(self, p))
		if err != nil {
			return fmt.Errorf("uninstall: remove %s (delete it by hand if it is still running): %w", p, err)
		}
		if kept {
			left = append(left, p)
		}
	}
	fmt.Fprintf(e.Out, "Binaries removed from %s\n", binDir)
	for _, p := range left {
		fmt.Fprintf(e.Out, "Not removed: %s is the program running now and Windows keeps it locked; delete it once this command has finished\n", p)
	}

	if opts.KeepData {
		fmt.Fprintf(e.Out, "Data kept in %s\n", l.Data)
		return nil
	}
	if err := os.RemoveAll(l.Data); err != nil {
		return fmt.Errorf("uninstall: remove %s: %w", l.Data, err)
	}
	fmt.Fprintf(e.Out, "Data removed from %s\n", l.Data)
	return nil
}
