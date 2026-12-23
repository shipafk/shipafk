package daemon

import (
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hook"
)

func init() { Register(Module{Name: "hook", Order: OrderHook, Init: initHook}) }

// initHook provides the hook server. It listens only while the agent switch is on.
func initHook(d *Deps) error {
	features, ok := Lookup[*feature.Set](d)
	if !ok {
		return errors.New("daemon: the hook module needs the services of the core module")
	}
	srv := hook.New(hook.Config{Layout: d.Layout, Logger: d.Log, Clock: clock.Real{}})
	if features.On(feature.Agent) {
		if err := srv.Start(); err != nil {
			return err
		}
		d.OnStop(srv.Close)
	}
	return Provide(d, srv)
}
