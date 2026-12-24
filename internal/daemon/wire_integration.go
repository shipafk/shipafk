package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/vault"
)

func init() {
	Register(Module{Name: "integration", Order: OrderIntegration, Init: initIntegration})
	// The masker belongs to the session module, which starts after integration.
	Register(Module{Name: "integration-redact", Order: OrderAction, Init: initIntegrationRedact})
	doctor.Register(doctor.Check{Name: "agent", Run: agentCheck})
}

// initIntegration loads the bundled and local manifests, registers the integration methods
// on the router of the core module, provides the member environment to the terminal manager
// (wire_terminal.go looks it up at spawn time, so the module order does not matter) and
// registers the control commands that list and reload the manifests (the CLI's integration
// list and reload). With the connect switch on, the environment also asks the vault and the
// background status checks are started.
func initIntegration(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	n, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the integration module needs the services of the core module")
	}
	// nil when the vault module is not part of this daemon: there are no secret values then.
	secrets, _ := Lookup[*vault.Vault](d)
	clk := clock.Real{}
	manifests := integration.Load(integrations.FS, d.Layout.Data, d.Log)
	st := integration.NewStore(db, clk)
	cfg := integration.ServiceConfig{
		Store: st, Manifests: func() []integration.Manifest { return manifests }, Embedded: integrations.FS,
		DataDir: d.Layout.Data, Notifier: n, Clock: clk, Logger: d.Log,
		Vault: secrets, Features: features,
	}
	// The audit module starts before this one; a daemon without it has no recorder.
	if recorder, ok := Lookup[audit.Recorder](d); ok {
		cfg.Audit = recorder
	}
	if m, ok := Lookup[*terminal.Manager](d); ok {
		cfg.Terminals = m
	}
	// The sign-in service starts after this module, so it is looked up at call time.
	cfg.Agent = func(ctx context.Context, adapterID, memberID string) (integration.AgentMember, bool, error) {
		a, ok := Lookup[*agentauth.Service](d)
		if !ok {
			return integration.AgentMember{}, false, nil
		}
		return a.Lookup(ctx, adapterID, memberID)
	}
	svc := integration.NewService(cfg)
	svc.Register(router)
	d.OnStop(svc.Close)
	if features.On(feature.Connect) {
		ctx, cancel := context.WithCancel(context.Background())
		// Stops run in reverse: the checks are cancelled before Close waits for them.
		d.OnStop(func() error {
			cancel()
			return nil
		})
		if err := svc.StartRechecks(ctx); err != nil {
			d.Log.Warn("integration status checks did not start", "error", err)
		}
	}
	values := &integration.Values{Vault: secrets, State: st, Manifests: svc.Manifests}
	return errors.Join(
		Provide(d, svc),
		Provide(d, values),
		Provide[terminal.EnvProvider](d, integration.NewEnvProvider(integration.EnvConfig{
			DataDir: d.Layout.Data, Manifests: svc.Manifests, State: st,
			Values: func(ctx context.Context, memberID string) (map[string]string, error) {
				if !features.On(feature.Connect) {
					return nil, nil
				}
				return values.For(ctx, memberID)
			},
			Member: func(ctx context.Context, memberID string) ([]string, error) {
				a, ok := Lookup[*agentauth.Service](d)
				if !ok {
					return nil, nil
				}
				return a.ConfigEnv(ctx, memberID)
			},
		})),
		HandleCtl(d, integration.CtlList, func(context.Context, json.RawMessage) (any, error) {
			return svc.Listing(), nil
		}),
		HandleCtl(d, integration.CtlReload, func(ctx context.Context, _ json.RawMessage) (any, error) {
			if err := svc.Reload(ctx); err != nil {
				return nil, err
			}
			return svc.Listing(), nil
		}),
	)
}

// initIntegrationRedact makes the vault values of a member a source of the masker, only
// with the connect switch on and only when there is a masker. The values are looked up at
// each call.
func initIntegrationRedact(d *Deps) error {
	features, ok1 := Lookup[*feature.Set](d)
	masker, ok2 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 || !features.On(feature.Connect) {
		return nil
	}
	masker.SetSource("vault", func(ctx context.Context, _, memberID string) []string {
		values, ok := Lookup[*integration.Values](d)
		if !ok {
			return nil
		}
		vals, err := values.For(ctx, memberID)
		if err != nil {
			return nil // cannot tell: the masker keeps what it was told before
		}
		// Not nil when empty: nil would mean that the source did not answer.
		return slices.AppendSeq(make([]string, 0, len(vals)), maps.Values(vals))
	})
	return nil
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
