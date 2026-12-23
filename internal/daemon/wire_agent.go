package daemon

import (
	"errors"

	"github.com/shipafk/shipafk/internal/agent"
	adapter "github.com/shipafk/shipafk/internal/agent/claudecode"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() { Register(Module{Name: "agent", Order: OrderAgent, Init: initAgent}) }

// initAgent registers the agent adapter when the agent switch is on, registers
// agent.auth.* on the core router (behind the same switch) and provides the sign-in
// service.
func initAgent(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	features, ok2 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the agent module needs the services of the core module")
	}
	a := adapter.New(adapter.Options{Clock: clock.Real{}, Logger: d.Log})
	// The registry is process-wide and refuses a second adapter of one id, so a second
	// daemon in the same process keeps the first one.
	if features.On(feature.Agent) {
		if _, ok := agent.Lookup(a.ID()); !ok {
			if err := agent.Register(a); err != nil {
				return err
			}
		}
	}
	svc := agentauth.New(agentauth.Config{Adapter: a, Features: features, Logger: d.Log})
	svc.Register(router)
	return Provide(d, svc)
}
