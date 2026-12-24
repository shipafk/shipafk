package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/approval"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() { Register(Module{Name: "approval", Order: OrderApproval, Init: initApproval}) }

// initApproval builds the approval service, registers approval.decide behind the sessions
// switch and provides the service, which the session module looks up when it needs it.
func initApproval(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the approval module needs the services of the core module")
	}
	recorder, ok1 := Lookup[audit.Recorder](d)
	masker, ok2 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the approval module needs the audit and session modules")
	}
	clk := clock.Real{}
	svc, err := approval.New(approval.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Notifier: notifier, Features: features,
		Audit: recorder, Masker: masker,
	})
	if err != nil {
		return err
	}
	// Stops run in reverse, so the waiting requests are released before the sessions end.
	d.OnStop(svc.Close)
	svc.Register(router)
	return Provide(d, svc)
}
