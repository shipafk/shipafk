package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "fs", Order: OrderFS, Init: initFS}) }

// initFS registers the F-11 read methods (fs.list, fs.read, fs.search) and write methods
// (fs.write, fs.write.begin, fs.mkdir, fs.rename, fs.delete) on the core router and purges
// the trash at start and daily. A root is projects.path for "main" and sessions.workdir for
// a session of the same project; the data directory of the layout is never a root (D-59).
// fs.write.begin grants an upload channel on the caller's connection; the channel handler
// (S63a) hands the bytes to the Writer, provided here, through ReceiveUpload.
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
	wr, err := fs.NewWriter(svc, fs.WriteConfig{Clock: clock.Real{}, Grant: conn.Grant})
	if err != nil {
		return err
	}
	wr.Register(router)
	if err := Provide(d, wr); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.OnStop(func() error { cancel(); return nil })
	if err := wr.StartPurge(ctx); err != nil {
		d.Log.Warn("trash not purged", "error_type", fmt.Sprintf("%T", err))
	}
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
