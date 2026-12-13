package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/internal/version"
)

func init() { Register(Module{Name: "update", Order: OrderUpdate, Init: initUpdate}) }

// downloadTimeout bounds one request to the release host, archive included.
const downloadTimeout = 10 * time.Minute

// noSessionsParker is the M3 SessionParker: there are no sessions to park until F-13 (M4)
// replaces it with the real one.
type noSessionsParker struct{}

func (noSessionsParker) Park(context.Context) (int, error) { return 0, nil }

// initUpdate registers server.update.start on the router of the core module, the "update"
// control command and the daily update check, whose state lives in the meta table and whose
// finding server.status reports. The daemon file is the running executable; the CLI sits
// beside it.
func initUpdate(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	notifier, ok2 := Lookup[rpc.Notifier](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the update module needs the services of the core module")
	}
	sm, err := platform.CurrentServiceManager()
	if err != nil {
		return fmt.Errorf("daemon: the update module needs a service manager: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("daemon: the update module cannot find its executable: %w", err)
	}
	cliName := brand.CLIBinary
	if runtime.GOOS == "windows" {
		cliName += ".exe"
	}
	u := &update.Updater{
		HTTP:        &http.Client{Timeout: downloadTimeout},
		PublicKey:   brand.ReleasePublicKey,
		Current:     version.Version,
		CLIPath:     filepath.Join(filepath.Dir(exe), cliName),
		DaemonPath:  exe,
		Service:     sm,
		ServiceName: platform.ServiceName(runtime.GOOS),
		Parker:      noSessionsParker{},
		Health: func(ctx context.Context) (string, error) {
			var rep status.Report
			err := ctl.Call(ctx, d.Layout.Ctl, "status", nil, &rep)
			return rep.Version, err
		},
		Clock: clock.Real{},
	}
	c := &update.Control{
		Updater: u,
		Config: func() (config.Config, error) {
			cfg, err := config.Load(d.Layout.Config)
			if errors.Is(err, fs.ErrNotExist) {
				home, _ := os.UserHomeDir()
				return config.Default(home), nil
			}
			return cfg, err
		},
		Notifier: notifier,
		Sessions: func() int { return 0 },
		Log:      d.Log,
	}
	if db, ok := Lookup[*sql.DB](d); ok {
		c.State = update.NewMetaState(db)
	}
	if err := Provide[status.UpdateSource](d, c); err != nil {
		return err
	}
	router.Register("server.update.start", c.ServerUpdateStart)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	d.OnStop(func() error { cancel(); <-done; return nil })
	return HandleCtl(d, update.CtlCommand, c.Ctl)
}
