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

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/internal/version"
)

// orderSessionResume starts after the listeners, so that every module has started.
const orderSessionResume = OrderDirect + 10

func init() {
	Register(Module{Name: "update", Order: OrderUpdate, Init: initUpdate})
	Register(Module{Name: "session-resume", Order: orderSessionResume, Init: initSessionResume})
}

// downloadTimeout bounds one request to the release host, archive included.
const downloadTimeout = 10 * time.Minute

// noSessionsParker is the SessionParker while the sessions switch is off: there are no
// sessions to park.
type noSessionsParker struct{}

func (noSessionsParker) Park(context.Context) (int, error) { return 0, nil }

// liveSessions is the session service when the sessions switch is on.
func liveSessions(d *Deps) (*session.Service, bool) {
	features, ok1 := Lookup[*feature.Set](d)
	svc, ok2 := Lookup[*session.Service](d)
	if !ok1 || !ok2 || !features.On(feature.Sessions) {
		return nil, false
	}
	return svc, true
}

// initSessionResume resumes the parked sessions in the background, once everything they
// need has started. With the sessions switch off it does nothing.
func initSessionResume(d *Deps) error {
	if svc, ok := liveSessions(d); ok {
		svc.ResumeParked()
	}
	return nil
}

// initUpdate registers server.update.start on the router of the core module, the "update"
// control command and the daily update check, whose state lives in the meta table and whose
// finding server.status reports. It logs the last update result and sweeps what an
// interrupted update left behind. The daemon file is the running executable. With the
// sessions switch on it also parks the sessions the last run left live, before any listener
// lets a device reach them.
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
	db, _ := Lookup[*sql.DB](d)
	c := newUpdateControl(d, sm, exe, notifier, db, &http.Client{Timeout: downloadTimeout})
	// server.update is recorded only with the audit switch on.
	features, hasFeatures := Lookup[*feature.Set](d)
	recorder, hasRecorder := Lookup[audit.Recorder](d)
	if hasFeatures && hasRecorder && features.On(feature.Audit) {
		c.Audit = recorder
	}
	if err := Provide[status.UpdateSource](d, c); err != nil {
		return err
	}
	now := c.Updater.Clock.Now()
	update.LogLast(d.Layout.Run, now, d.Log)
	update.Sweep(filepath.Dir(exe), d.Layout.Run, now, d.Log)
	router.Register("server.update.start", c.ServerUpdateStart)
	if svc, ok := liveSessions(d); ok {
		// A failure here must not fail the start: the updater would roll the version back.
		if err := svc.Recover(context.Background()); err != nil {
			d.Log.Warn("not every cut-off session was parked", "error", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	d.OnStop(func() error { cancel(); <-done; return nil })
	return HandleCtl(d, update.CtlCommand, c.Ctl)
}

// newUpdateControl builds the daemon's update Control: exe is the daemon file, the CLI sits
// beside it, and a started update is always handed off to the detached supervisor
// (Perform = Updater.Handoff), never applied in this process, which the restart kills. A
// nil db keeps the check state in memory.
func newUpdateControl(d *Deps, sm platform.ServiceManager, exe string, notifier rpc.Notifier, db *sql.DB, httpc *http.Client) *update.Control {
	cliName := brand.CLIBinary
	if runtime.GOOS == "windows" {
		cliName += ".exe"
	}
	u := &update.Updater{
		HTTP:        httpc,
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
		Clock:  clock.Real{},
		RunDir: d.Layout.Run,
		Ctl:    d.Layout.Ctl,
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
		Perform:  u.Handoff,
	}
	if svc, ok := liveSessions(d); ok {
		u.Parker = svc
		c.Sessions = func() int {
			list, err := svc.Active(context.Background(), "")
			if err != nil {
				d.Log.Warn("the sessions were not counted", "error", err)
			}
			n := 0
			for _, v := range list {
				if v.State != session.StateParked {
					n++
				}
			}
			return n
		}
	}
	if db != nil {
		c.State = update.NewMetaState(db)
	}
	return c
}
