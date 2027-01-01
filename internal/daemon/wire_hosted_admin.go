package daemon

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/update"
)

func init() { Register(HostedAdminModule(HostedAdmin{})) }

// How a restart lets its answer out before the daemon stops: the router gets
// restartQueueWait to queue it, and the caller's connections restartFlush to write it.
const (
	restartQueueWait = 500 * time.Millisecond
	restartFlush     = 1500 * time.Millisecond
)

var errRestarting = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "The server is already restarting."}

// HostedAdmin is what the module of the hosted methods can be given; the zero value is what
// a server image uses.
type HostedAdmin struct {
	Clock   clock.Clock         // nil: the real clock
	Files   hosted.PackageFiles // an empty path: the image's
	RootCAs *x509.CertPool      // of the control plane; nil: the system roots
}

// HostedAdminModule registers the methods for the packages and the restart of a hosted
// server and starts its report to the control plane. On a server that is not hosted each
// method answers unavailable, no file of the packages is read and no request is made.
func HostedAdminModule(o HostedAdmin) Module {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.Files.List == "" {
		o.Files.List = hosted.PackageListFile
	}
	if o.Files.State == "" {
		o.Files.State = hosted.PackageStateFile
	}
	return Module{Name: "hosted-admin", Order: OrderHostedAdmin, Init: func(d *Deps) error {
		router, ok := Lookup[*rpc.Router](d)
		if !ok {
			return errors.New("daemon: the hosted admin module needs the services of the core module")
		}
		cfg, err := config.Load(d.Layout.Config)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !cfg.Hosted {
			for _, method := range []string{"server.packages.get", "server.packages.set", "server.restart"} {
				router.Register(method, hosted.Unavailable())
			}
			return nil
		}
		db, ok1 := Lookup[*sql.DB](d)
		srv, ok2 := Lookup[*identity.Server](d)
		reg, ok3 := Lookup[*conn.Registry](d)
		if !ok1 || !ok2 || !ok3 {
			return errors.New("daemon: the hosted admin module needs the services of the core module")
		}

		reporter := &hosted.Reporter{DB: db, Server: srv, Clock: o.Clock, Log: d.Log, RootCAs: o.RootCAs}
		if err := Provide[status.HostedSource](d, reporter); err != nil {
			return err
		}
		if err := Provide[project.LimitSource](d, reporter); err != nil {
			return err
		}
		stopReports := reporter.Start()
		d.OnStop(func() error { stopReports(); return nil })

		var parker update.SessionParker = noSessionsParker{}
		if sessions, ok := liveSessions(d); ok {
			parker = sessions
		}
		ctx, cancel := context.WithCancel(context.Background())
		restart := &restarter{ctx: ctx, clk: o.Clock, parker: parker, reg: reg, exit: d.Exit}
		d.OnStop(func() error {
			restart.mu.Lock()
			restart.stopped = true
			cancel()
			restart.mu.Unlock()
			restart.wg.Wait()
			return nil
		})

		router.Register("server.packages.get", func(context.Context, *rpc.Request) (any, error) {
			return o.Files.Get()
		})
		router.Register("server.packages.set", func(_ context.Context, req *rpc.Request) (any, error) {
			var p hosted.SetPackages
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			return o.Files.Set(p.Packages)
		})
		router.Register("server.restart", restart.serve)
		return nil
	}}
}

// restarter serves server.restart.
type restarter struct {
	ctx    context.Context // of the module: canceled when the daemon stops
	clk    clock.Clock
	parker update.SessionParker
	reg    *conn.Registry
	exit   func(code int)

	mu      sync.Mutex
	running bool // from the start of a restart that did not fail
	stopped bool // the daemon is stopping: no goroutine starts any more
	wg      sync.WaitGroup
}

func (r *restarter) serve(ctx context.Context, req *rpc.Request) (any, error) {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return nil, errRestarting
	}
	r.running = true
	r.mu.Unlock()

	// A caller that goes away does not call the restart off.
	parked, err := r.parker.Park(context.WithoutCancel(ctx))

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.running = false // the parker has resumed the sessions
		return nil, err
	}
	var deviceID string
	if caller, ok := req.Principal.(rpc.Caller); ok {
		deviceID = caller.DeviceID()
	}
	if !r.stopped {
		// Armed here, so that the time counts from the answer.
		timer := r.clk.NewTimer(restartQueueWait)
		r.wg.Go(func() { r.leave(timer, deviceID) })
	}
	return struct {
		SessionsToPark int `json:"sessions_to_park"`
	}{parked}, nil
}

// leave waits until the answer is queued, lets the caller's connections write it and asks
// for the exit. The handler cannot do this itself: its answer is queued after it returns.
func (r *restarter) leave(timer clock.Timer, deviceID string) {
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return
	case <-timer.C():
	}
	r.reg.CloseDeviceAfterFlush(r.ctx, deviceID, restartFlush)
	if r.ctx.Err() == nil {
		r.exit(hosted.ExitRestart)
	}
}
