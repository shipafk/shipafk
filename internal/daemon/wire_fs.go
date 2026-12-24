package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "fs", Order: OrderFS, Init: initFS}) }

// initFS registers the F-11 read methods (fs.list, fs.read, fs.search) and write methods
// (fs.write, fs.write.begin, fs.mkdir, fs.rename, fs.delete) on the core router and purges
// the trash at start and daily. A root is projects.path for "main" and sessions.workdir for
// a session of the same project; the data directory of the layout is never a root (D-59).
// fs.write.begin and fs.upload.begin grant an upload channel on the caller's connection; the
// one "upload" channel handler hands the bytes of a session.attach.begin id to the session
// service, its second owner, and all others to the Uploader, which routes an fs.write.begin
// id to the Writer (provided here). Upload stagings are purged at start and daily like the
// trash. fs.download.begin and the blob descriptors of fs.read (the
// Downloader replaces the Service's fs.read) grant a "download" or "blob" channel; their
// handlers stream the file and half-close at its end, or reset on any refusal or change.
func initFS(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	reg, ok3 := Lookup[*conn.Registry](d)
	if !ok1 || !ok2 || !ok3 {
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
	up, err := fs.NewUploader(wr, fs.UploadConfig{Clock: clock.Real{}, Grant: conn.Grant})
	if err != nil {
		return err
	}
	up.Register(router)
	// Every upload's bytes arrive through this handler.
	var receiving atomic.Int64
	registerBusy(d, UploadCheck(&receiving))
	if err := reg.HandleChannel("upload", func(ctx context.Context, ch *conn.ServerChannel) {
		receiving.Add(1)
		defer receiving.Add(-1)
		receive := up.Receive
		// Looked up here, because the session module starts after this one.
		if s, ok := Lookup[*session.Service](d); ok && s.OwnsUpload(ch.Ref()) {
			receive = s.ReceiveAttachment
		}
		if receive(ctx, ch.Ref(), ch) != nil {
			_ = ch.Reset()
			return
		}
		_ = ch.Close()
	}); err != nil {
		return err
	}
	dl, err := fs.NewDownloader(wr, fs.DownloadConfig{Clock: clock.Real{}, Grant: conn.Grant})
	if err != nil {
		return err
	}
	dl.Register(router)
	for kind, send := range map[string]func(context.Context, string, io.Writer) error{"download": dl.Send, "blob": session.BlobRoutes(dl.SendBlob)} {
		if err := reg.HandleChannel(kind, func(ctx context.Context, ch *conn.ServerChannel) {
			if send(ctx, ch.Ref(), ch) != nil {
				_ = ch.Reset()
				return
			}
			_ = ch.Close()
		}); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.OnStop(func() error { cancel(); return nil })
	if err := wr.StartPurge(ctx); err != nil {
		d.Log.Warn("trash not purged", "error_type", fmt.Sprintf("%T", err))
	}
	if err := up.StartPurge(ctx); err != nil {
		d.Log.Warn("upload stagings not purged", "error_type", fmt.Sprintf("%T", err))
	}
	return nil
}

// dbRoots resolves a root from the projects and sessions tables; an unknown project, a
// session of another project or an empty folder column is an error.
func dbRoots(db *sql.DB) fs.RootResolver {
	return func(ctx context.Context, projectID, root string) (string, error) {
		var dir sql.NullString
		var isolated bool
		var err error
		if root == "main" {
			err = db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		} else {
			err = db.QueryRowContext(ctx, `SELECT workdir, isolated FROM sessions WHERE id = ? AND project_id = ?`,
				root, projectID).Scan(&dir, &isolated)
		}
		if err == nil && dir.String == "" {
			err = errors.New("daemon: the root has no folder")
		}
		// The daemon made the worktree of an isolated session as a real folder, so a link
		// in its place is not followed.
		if err == nil && isolated {
			if info, lerr := os.Lstat(dir.String); lerr != nil || !info.IsDir() {
				err = errors.New("daemon: the worktree is not a folder")
			}
		}
		return dir.String, err
	}
}
