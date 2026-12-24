package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() { Register(Module{Name: "audit", Order: OrderAudit, Init: initAudit}) }

// initAudit provides the audit writer on the core module's database and registers
// audit.list and the export control command. Both, and the retention work, are behind the
// audit switch; entries are written whatever the switch says.
func initAudit(d *Deps) error {
	db, ok1 := Lookup[*sql.DB](d)
	router, ok2 := Lookup[*rpc.Router](d)
	features, ok3 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the audit module needs the services of the core module")
	}
	log := audit.New(db, clock.Real{})
	router.Register("audit.list", features.Wrap(feature.Audit, log.ListRPC))
	if features.On(feature.Audit) {
		ctx, cancel := context.WithCancel(context.Background())
		wait := log.StartRetention(ctx, d.Log)
		d.OnStop(func() error { cancel(); wait(); return nil })
	}
	return errors.Join(
		HandleCtl(d, audit.CtlExport, ctlSwitch(features, feature.Audit, log.CtlExportLog)),
		Provide[audit.Recorder](d, log),
	)
}
