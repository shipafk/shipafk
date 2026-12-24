// The db.* methods. The router has already checked the role, the access to the project and
// the proof of db.unlock. No handler logs its params.

package db

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the db.* methods on r, each behind the db switch, and the
// connection_id scope resolver. The project_id resolver is the one the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("connection_id", s.target)
	for _, name := range []string{
		"db.connections.list", "db.connections.create", "db.connections.update",
		"db.connections.delete", "db.connections.test",
		"db.local.start", "db.local.stop", "db.local.status",
		"db.schema", "db.table.rows", "db.query", "db.query.cancel", "db.unlock",
		"db.export", "db.import",
	} {
		r.Register(name, s.cfg.Features.Wrap(feature.DB, s.stub))
	}
}

// stub answers a method that is not built.
func (s *Service) stub(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
