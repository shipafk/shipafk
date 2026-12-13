package daemon

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/terminal"
)

func init() {
	Register(Module{Name: "integration", Order: OrderIntegration, Init: initIntegration})
	doctor.Register(doctor.Check{Name: "agent", Run: agentCheck})
}

// initIntegration loads the bundled and local manifests, registers integration.list and
// integration.disconnect on the router of the core module and provides the member
// environment to the terminal manager (wire_terminal.go looks it up at spawn time, so the
// module order does not matter). install, connect.start, reload and the control commands
// belong to the install slice; connect.submit is M5.
func initIntegration(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	n, ok3 := Lookup[rpc.Notifier](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the integration module needs the services of the core module")
	}
	clk := clock.Real{}
	manifests := integration.Load(integrations.FS, d.Layout.Data, d.Log)
	byID := func() []integration.Manifest { return manifests }
	st := integration.NewStore(db, clk)
	svc := integration.NewService(integration.ServiceConfig{
		Store: st, Manifests: byID, DataDir: d.Layout.Data, Notifier: n, Clock: clk, Logger: d.Log,
	})
	svc.Register(router)
	return errors.Join(
		Provide(d, svc),
		Provide[terminal.EnvProvider](d, integration.NewEnvProvider(integration.EnvConfig{
			DataDir: d.Layout.Data, Manifests: byID, State: st,
		})),
	)
}

// agentCheck is the doctor check of the agent adapters. A bundled integration of category
// agent names the adapter id it needs; the check asks internal/agent for that adapter and
// has nothing to check while none is registered (none is, until the agent features land).
func agentCheck(ctx context.Context) doctor.Result {
	var missing []string
	checked := 0
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.Category != "agent" {
			continue
		}
		a, ok := agent.Lookup(m.Adapter)
		if !ok {
			continue
		}
		checked++
		if _, err := a.Detect(ctx); err != nil {
			missing = append(missing, m.Name)
		}
	}
	switch {
	case len(missing) > 0:
		return doctor.Result{
			Level: doctor.Warn, Detail: "not found: " + strings.Join(missing, ", "),
			Fix: "Install it from the Integrations screen of the app.",
		}
	case checked == 0:
		return doctor.Result{Level: doctor.OK, Detail: "no agent adapter is registered, nothing to check"}
	}
	return doctor.Result{Level: doctor.OK, Detail: "found"}
}
