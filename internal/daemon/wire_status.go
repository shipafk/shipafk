package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/version"
)

func init() { Register(Module{Name: "status", Order: OrderStatus, Init: initStatus}) }

// statusSources looks each optional source of server.status up per request, because the
// modules that provide them may start after this one.
func statusSources(d *Deps) status.Sources {
	return status.Sources{
		Running: func(ctx context.Context) (status.Running, bool) {
			if src, ok := Lookup[status.RunningSource](d); ok {
				return src.Running(ctx)
			}
			return status.Running{}, false
		},
		Relay: func() (status.RelayUse, bool) {
			if src, ok := Lookup[status.RelaySource](d); ok {
				return src.RelayUse()
			}
			return status.RelayUse{}, false
		},
		Hosted: func() (status.Hosted, bool) {
			if src, ok := Lookup[status.HostedSource](d); ok {
				return src.Hosted()
			}
			return status.Hosted{}, false
		},
	}
}

// initStatus registers server.status on the router of the core module and the "status"
// control command. The agent and the sessions of the report stay empty until the agent
// features exist.
func initStatus(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	srv, ok3 := Lookup[*identity.Server](d)
	reg, ok4 := Lookup[*conn.Registry](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the status module needs the services of the core module")
	}
	// The update module starts after this one, so its source is looked up per request.
	available := func() string {
		if src, ok := Lookup[status.UpdateSource](d); ok {
			return src.Available()
		}
		return ""
	}
	reader := status.NewReader(d.Layout.Data, d.Log)
	router.Register("server.status", status.ServerStatus(time.Now(), available, reader.Read, statusSources(d)))
	notices := status.NoticeConfig{DB: db, Notifier: reg, Clock: clock.Real{}, Logger: d.Log, Read: reader.Read}
	// The push module starts before this one; a daemon without it sends no notification.
	if sender, ok := Lookup[*push.Notifier](d); ok {
		notices.Push = sender
	}
	// The notices stay off without the switches, which the core module provides.
	notices.Features, _ = Lookup[*feature.Set](d)
	notices.Connections = reg
	ctx, cancel := context.WithCancel(context.Background())
	wait := status.StartNotices(ctx, notices)
	d.OnStop(func() error { cancel(); wait(); return nil })
	return HandleCtl(d, "status", func(ctx context.Context, _ json.RawMessage) (any, error) {
		rep := status.Report{
			Version: version.Version, OS: runtime.GOOS, Arch: runtime.GOARCH,
			Server: identity.Fingerprint(srv.ID()), Name: serverName(db),
			Relay: brand.DefaultRelayURL, Online: reg.OnlineDevices(),
		}
		if cfg, err := config.Load(d.Layout.Config); err == nil {
			rep.Relay = cfg.RelayURL
		}
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM devices d JOIN members m ON m.id = d.member_id
			WHERE d.revoked_at IS NULL AND m.removed_at IS NULL`).Scan(&rep.Paired)
		return rep, err
	})
}
