package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	adapter "github.com/shipafk/shipafk/internal/agent/claudecode"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// orderAgentExpiry starts the expiry check after OrderPush, so that the first notice is not
// lost for want of a sender.
const orderAgentExpiry = OrderPush + 10

const (
	// The push of a sign-in that expires. The category and the collapse key are sent in
	// clear, so neither names the agent, the account or the date.
	expiryCategory = "agent_auth"
	expiryCollapse = "agent_auth"
	expiryTTL      = 24 * time.Hour // the longest the gateway accepts
)

func init() {
	Register(Module{Name: "agent", Order: OrderAgent, Init: initAgent})
	Register(Module{Name: "agent-expiry", Order: orderAgentExpiry, Init: initAgentExpiry})
}

// initAgentExpiry starts the daily expiry check, which does nothing with the agent switch
// off.
func initAgentExpiry(d *Deps) error {
	svc, ok := Lookup[*agentauth.Service](d)
	if !ok {
		return errors.New("daemon: the agent expiry module needs the service of the agent module")
	}
	svc.StartExpiry()
	// Stops run in reverse, so the check ends before the sender closes.
	d.OnStop(svc.Close)
	return nil
}

// expiryNotify tells every device of the member, and nobody else's, that the sign-in of the
// adapter adapterID expires. The sender applies the device's settings and quiet hours.
func expiryNotify(d *Deps, db *sql.DB, adapterID string) func(context.Context, string, time.Time) error {
	return func(ctx context.Context, memberID string, expires time.Time) error {
		n, ok := Lookup[*push.Notifier](d)
		if !ok {
			return errors.New("daemon: there is no push sender")
		}
		devices, err := memberDevices(ctx, db, memberID)
		if err != nil {
			return err
		}
		name := "agent"
		if svc, ok := Lookup[*integration.Service](d); ok {
			for _, m := range svc.Manifests() {
				if m.Adapter == adapterID {
					name = m.Name
					break
				}
			}
		}
		return n.Notify(ctx, devices, expiryCategory, push.Content{
			Title: "Sign-in expires soon",
			Body: "Your " + name + " sign-in expires on " + expires.UTC().Format("2 January 2006") +
				". Sign in again to keep your sessions running.",
			Collapse: expiryCollapse,
			TTL:      expiryTTL,
		})
	}
}

// memberDevices lists the devices of one member that are not revoked.
func memberDevices(ctx context.Context, db *sql.DB, memberID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM devices WHERE member_id = ? AND revoked_at IS NULL`, memberID)
	if err != nil {
		return nil, fmt.Errorf("daemon: listing the member's devices: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("daemon: listing the member's devices: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// initAgent registers the agent adapter when the agent switch is on, registers
// agent.auth.* on the core router (behind the same switch) and provides the sign-in
// service. The integration module (before this one) looks the service up at call time.
func initAgent(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	features, ok2 := Lookup[*feature.Set](d)
	db, ok3 := Lookup[*sql.DB](d)
	if !ok1 || !ok2 || !ok3 {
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
	cfg := agentauth.Config{
		Adapter: a, Features: features, Logger: d.Log, Clock: clock.Real{}, DB: db, DataDir: d.Layout.Data,
		Required: adapter.MinVersion, ConfigVar: adapter.ConfigDirVar, ConfigFolder: adapter.ConfigDirName,
		// The environment of an agent terminal of the member.
		Env: func(ctx context.Context, memberID string) ([]string, error) {
			return lazyEnv{d}.Env(ctx, memberID, terminal.KindAgent)
		},
		// The sender starts later, so it is looked up when a notice is due.
		Notify: expiryNotify(d, db, a.ID()),
	}
	// Each is set only when its module runs: a nil pointer is not a nil interface.
	if m, ok := Lookup[*terminal.Manager](d); ok {
		cfg.Terminals = m
	}
	if svc, ok := Lookup[*integration.Service](d); ok {
		cfg.Integrations = svc
	}
	if recorder, ok := Lookup[audit.Recorder](d); ok {
		cfg.Audit = recorder
	}
	svc := agentauth.New(cfg)
	d.OnStop(svc.Close)
	svc.Register(router)
	return Provide(d, svc)
}
