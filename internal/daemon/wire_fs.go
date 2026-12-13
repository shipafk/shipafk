package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() { Register(Module{Name: "fs", Order: OrderFS, Init: initFS}) }

// initFS registers the F-11 read methods (fs.list, fs.read, fs.search) on the core router.
// A root is projects.path for "main" and sessions.workdir for a session of the same project;
// the data directory of the layout is never readable (D-59).
func initFS(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the fs module needs the services of the core module")
	}
	svc, err := fs.New(fs.Config{Roots: dbRoots(db), DataDir: d.Layout.Data, Logger: d.Log})
	if err != nil {
		return err
	}
	svc.Register(router)
	return nil
}

// dbRoots resolves a root from the projects and sessions tables; an unknown project, a
// session of another project or an empty folder column is an error.
func dbRoots(db *sql.DB) fs.RootResolver {
	return func(ctx context.Context, projectID, root string) (string, error) {
		var dir sql.NullString
		var err error
		if root == "main" {
			err = db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		} else {
			err = db.QueryRowContext(ctx, `SELECT workdir FROM sessions WHERE id = ? AND project_id = ?`, root, projectID).Scan(&dir)
		}
		if err == nil && dir.String == "" {
			err = errors.New("daemon: the root has no folder")
		}
		return dir.String, err
	}
}
