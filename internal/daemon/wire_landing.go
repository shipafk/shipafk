package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

func init() { Register(Module{Name: "landing", Order: OrderLanding, Init: initLanding}) }

// initLanding builds the landing service, registers the landing methods behind the landing
// switch and provides the service. Only with the switch on does the queue run.
func initLanding(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the landing module needs the services of the core module")
	}
	recorder, ok1 := Lookup[audit.Recorder](d)
	auth, ok2 := Lookup[*agentauth.Service](d)
	repos, ok3 := Lookup[*gitops.Service](d)
	sessions, ok4 := Lookup[*session.Service](d)
	masker, ok5 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return errors.New("daemon: the landing module needs the audit, agent, gitops and session modules")
	}
	clk := clock.Real{}
	svc, err := landing.New(landing.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Features: features,
		Notifier: landingPushes{next: notifier, db: db, sessions: sessions, log: d.Log},
		Audit:    recorder, Sessions: sessions, Git: repos, Env: auth, Masker: masker, DataDir: d.Layout.Data,
	})
	if err != nil {
		return err
	}
	// Stops run in reverse, so the workers end before the sessions they use.
	d.OnStop(svc.Close)
	svc.Register(router)
	if features.On(feature.Landing) {
		if err := svc.Start(); err != nil {
			return err
		}
	}
	return Provide(d, svc)
}

// landingPushes sends what the landing service tells the clients on, and calls the session's
// member back through the session notices when a landing changes its state.
type landingPushes struct {
	next     rpc.Notifier
	db       *sql.DB
	sessions *session.Service
	log      *slog.Logger
}

func (p landingPushes) Notify(ctx context.Context, event string, params any, to rpc.Audience) {
	p.next.Notify(ctx, event, params, to)
	if event != "landing.updated" {
		return
	}
	var u struct {
		LandingID string `json:"landing_id"`
		State     string `json:"state"`
	}
	raw, err := json.Marshal(params)
	if err == nil {
		err = json.Unmarshal(raw, &u)
	}
	var sessionID string
	if err == nil {
		err = p.db.QueryRowContext(ctx, `SELECT session_id FROM landings WHERE id = ?`, u.LandingID).Scan(&sessionID)
	}
	if err != nil {
		p.log.Warn("a push was not sent", "landing_id", u.LandingID, "error", err)
		return
	}
	p.sessions.NotifyLanding(ctx, sessionID, u.LandingID, u.State)
}
