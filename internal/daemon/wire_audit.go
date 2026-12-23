package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
)

func init() { Register(Module{Name: "audit", Order: OrderAudit, Init: initAudit}) }

// initAudit provides the audit writer on the core module's database.
func initAudit(d *Deps) error {
	db, ok := Lookup[*sql.DB](d)
	if !ok {
		return errors.New("daemon: the audit module needs the services of the core module")
	}
	return Provide[audit.Recorder](d, audit.New(db, clock.Real{}))
}
