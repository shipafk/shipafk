package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/preview"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "preview", Order: OrderPreview, Init: initPreview}) }

// initPreview builds the preview service, registers preview.* behind the preview switch,
// serves the tunnel channel with the switch on and provides the service.
func initPreview(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	features, ok3 := Lookup[*feature.Set](d)
	reg, ok4 := Lookup[*conn.Registry](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the preview module needs the services of the core module")
	}
	terminals, ok1 := Lookup[*terminal.Manager](d)
	actions, ok2 := Lookup[*action.Service](d)
	services, ok3 := Lookup[*service.Service](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the preview module needs the terminal and action modules")
	}
	clk := clock.Real{}
	svc, err := preview.New(preview.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Features: features,
		Project: projectDir(db), Terminals: terminals, Actions: actions, Services: services,
		Grant: conn.Grant,
	})
	if err != nil {
		return err
	}
	d.OnStop(svc.Close)
	svc.Register(router)
	if features.On(feature.Preview) {
		if err := reg.HandleChannel("tunnel", func(ctx context.Context, ch *conn.ServerChannel) {
			svc.Tunnel(ctx, ch)
		}); err != nil {
			return err
		}
	}
	return Provide(d, svc)
}
