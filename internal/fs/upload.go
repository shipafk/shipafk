// The resumable upload side of F-11: fs.upload.begin and its upload channel (FS-RESUME).
//
// An upload is staged in <data>/uploads under one file named by a hash of (member, project,
// root, path, size, id of its first begin), never by the user path, mode 0600 in a 0700 folder,
// opened only through an os.Root of that folder so no name leads out of it. A begin that names
// that id in resume goes on with the staged bytes: it answers their number as the durable
// offset, and a caller offset beyond it is invalid_argument. Any other begin starts empty, so
// two files of the same name and size never end up in one staging. The channel handler reads one bounded chunk, writes it at its offset and
// fsyncs it before it reads again, so the flow-control credit a Read returns never runs more
// than one chunk ahead of durable bytes. A failed write or fsync cuts the staging back to the
// last fsynced size, so a torn chunk never counts. On the last byte the staging is copied into
// a temporary file beside the target and renamed over it under the same per-path lock as a
// save, so the target is always wholly old or wholly new. Cancellation, connection loss and
// size mismatches keep the staging for resume until it is 24 hours old. Nothing here logs a
// path or file content.
package fs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	uploadsDir  = "uploads"
	stagingKeep = 24 * time.Hour
	uploadMax   = 1 << 31 // fs.upload.begin size maximum, 2 GiB (SPEC 6.2)
	readChunk   = 1 << 20 // the most one channel Read takes before it is written and fsynced
)

var (
	errOffset     = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The offset is beyond the bytes already received for this upload."}
	errUploadSize = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The upload size or offset is not valid; uploads are limited to 2 GiB."}
	// errStaging is a refusal of the upload channel; it never names the upload's file.
	errStaging = errors.New("fs: the upload is not the announced size or its staging changed")
	// errTorn marks a chunk that could be neither made durable nor cut away.
	errTorn = errors.New("fs: the staging could not be cut back to its durable size")
)

// UploadConfig configures the resumable upload side (fs.upload.begin).
type UploadConfig struct {
	// Clock ages staging files and schedules their purge.
	Clock clock.Clock
	// Grant announces ("upload", <upload id>) on the caller's connection (conn.Grant).
	Grant func(ctx context.Context, kind, ref string) error
}

// Uploader serves fs.upload.begin and receives its upload channels.
type Uploader struct {
	w     *Writer
	cfg   UploadConfig
	max   int64     // size cap; the test seam SetUploadCap lowers it
	stage pathLocks // one Receive per staging file at a time

	mu  sync.Mutex
	ups map[string]*resumable
}

// resumable is one fs.upload.begin: who began it, for which file, and the offset it answered.
type resumable struct {
	who                 rpc.Principal
	project, root, path string
	name                string // staging file name in <data>/uploads
	size, offset        int64
	begun               time.Time
}

// NewUploader returns the resumable upload side of w.
func NewUploader(w *Writer, cfg UploadConfig) (*Uploader, error) {
	if w == nil || cfg.Clock == nil || cfg.Grant == nil {
		return nil, errors.New("fs: NewUploader needs a Writer, a Clock and a Grant")
	}
	return &Uploader{w: w, cfg: cfg, max: uploadMax, ups: map[string]*resumable{}}, nil
}

// Register registers fs.upload.begin on r.
func (u *Uploader) Register(r *rpc.Router) { r.Register("fs.upload.begin", u.begin) }

type uploadParams struct {
	ProjectID string `json:"project_id"`
	Root      string `json:"root"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Offset    int64  `json:"offset"`
	Resume    string `json:"resume"` // the id that the first begin of this upload answered
}

// begin answers fs.upload.begin: the path is confined and must name a regular file or a free
// name, then an upload id the caller's connection may open once, with the durable offset.
func (u *Uploader) begin(ctx context.Context, req *rpc.Request) (any, error) {
	var p uploadParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	if p.Size < 0 || p.Size > u.max || p.Offset < 0 || p.Offset > p.Size {
		return nil, errUploadSize
	}
	c, err := u.w.s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	target, unlock, err := u.w.lockTarget(c, p.Path)
	if err != nil {
		return nil, err
	}
	_, err = keepMode(c, target)
	unlock()
	if err != nil {
		return nil, err
	}
	up := uploadPrefix + u.w.ids.ULID()
	first := p.Resume
	if first == "" {
		first = up
	}
	name := stagingFile(memberOf(req), p.ProjectID, p.Root, p.Path, p.Size, first)
	staged, err := u.staged(name)
	if err != nil {
		return nil, errDenied
	}
	if p.Offset > staged {
		return nil, errOffset
	}
	now := u.cfg.Clock.Now()
	u.mu.Lock()
	maps.DeleteFunc(u.ups, func(_ string, r *resumable) bool { return now.Sub(r.begun) > stagingKeep })
	u.ups[up] = &resumable{who: req.Principal, project: p.ProjectID, root: p.Root, path: p.Path, name: name, size: p.Size, offset: staged, begun: now}
	u.mu.Unlock()
	if err := u.cfg.Grant(ctx, "upload", up); err != nil {
		u.mu.Lock()
		delete(u.ups, up)
		u.mu.Unlock()
		return nil, err
	}
	return map[string]any{"upload": up, "offset": staged}, nil
}

// stagingFile names the staging of one (member, project, root, path, size, first upload id): a
// hash, so neither the user path nor what a caller sends as an id reaches a file name.
func stagingFile(member, project, root, p string, size int64, first string) string {
	key, _ := json.Marshal([]string{member, project, root, path.Clean(p), strconv.FormatInt(size, 10), first})
	h := sha256.Sum256(key)
	return hex.EncodeToString(h[:])
}

// keepMode is the mode an upload over target keeps: that of the regular file it replaces, 0
// for a new file; anything else at the name refuses the upload.
func keepMode(c *call, target string) (iofs.FileMode, error) {
	fi, err := c.root.Lstat(target)
	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, pathErr(err)
	case !fi.Mode().IsRegular():
		return 0, errNotFile
	}
	return fi.Mode() & keepModes, nil
}

// stagingRoot opens <data>/uploads as an os.Root (made 0700 when create); anything but a real
// folder in its place is refused.
func stagingRoot(dataDir string, create bool) (*os.Root, error) {
	dir := filepath.Join(dataDir, uploadsDir)
	if create {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, iofs.ErrExist) {
			return nil, err
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, errStaging
	}
	if create && fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenRoot(dir)
}

// staged is the size of the staging name, 0 when there is none.
func (u *Uploader) staged(name string) (int64, error) {
	r, err := stagingRoot(u.w.s.cfg.DataDir, false)
	if errors.Is(err, iofs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer r.Close()
	fi, err := r.Lstat(name)
	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, err
	case !fi.Mode().IsRegular():
		return 0, errStaging
	}
	return fi.Size(), nil
}

// Receive takes the bytes of an upload channel opened for an fs.upload.begin id, from the
// offset that begin answered; an id fs.write.begin announced goes to the Writer. On the last
// announced byte the upload is committed and its staging removed; any failure keeps the
// staging at its last durable size.
func (u *Uploader) Receive(ctx context.Context, upload string, r io.Reader) error {
	u.mu.Lock()
	up, ok := u.ups[upload]
	delete(u.ups, upload)
	u.mu.Unlock()
	if !ok {
		return u.w.ReceiveUpload(ctx, upload, r)
	}
	defer u.stage.lock(up.name)()
	root, err := stagingRoot(u.w.s.cfg.DataDir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(up.name, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := u.fill(ctx, f, up, r); err != nil {
		if errors.Is(err, errTorn) {
			_ = f.Close()
			_ = root.Remove(up.name)
		}
		return err
	}
	if err := u.commit(ctx, f, up); err != nil {
		return err
	}
	_ = f.Close()
	_ = root.Remove(up.name) // a leftover expires with the purge
	return nil
}

// fill appends the channel's bytes to the staging from up.offset until up.size bytes are
// staged, one Read per chunk, each written and fsynced before the next Read. More bytes than
// announced, or than the cap, are refused before they are written.
func (u *Uploader) fill(ctx context.Context, f *os.File, up *resumable, r io.Reader) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() < up.offset {
		return errStaging
	}
	pos := up.offset
	if fi.Size() > pos {
		if err := f.Truncate(pos); err != nil {
			return err
		}
	}
	limit := min(up.size, u.max)
	buf := make([]byte, readChunk)
	for pos < up.size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			if pos+int64(n) > limit {
				return errStaging
			}
			if err := u.append(f, buf[:n], pos); err != nil {
				return err
			}
			pos += int64(n)
		}
		if rerr != nil && pos < up.size {
			return errors.Join(errStaging, rerr)
		}
	}
	return nil
}

// append writes b at pos and fsyncs it; on failure the staging is cut back to pos.
func (u *Uploader) append(f *os.File, b []byte, pos int64) error {
	err := u.w.step("upload-write")
	if err == nil {
		_, err = f.WriteAt(b, pos)
	}
	if err == nil {
		err = u.w.step("upload-sync")
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil && f.Truncate(pos) != nil {
		return errors.Join(err, errTorn)
	}
	return err
}

// commit copies the complete staging into a temporary file beside the target and renames it
// over the target under the target's lock, as a save does (the staging lies outside the root,
// so it cannot be renamed into it). The root is opened again, so confinement and the D-59
// guard apply at commit as at begin; a replaced file keeps its mode.
func (u *Uploader) commit(ctx context.Context, f *os.File, up *resumable) error {
	c, err := u.w.s.open(ctx, &rpc.Request{Principal: up.who}, up.project, up.root)
	if err != nil {
		return err
	}
	defer c.close()
	target, unlock, err := u.w.lockTarget(c, up.path)
	if err != nil {
		return err
	}
	defer unlock()
	keep, err := keepMode(c, target)
	if err != nil {
		return err
	}
	dir := path.Dir(target)
	tmp := path.Join(dir, "."+u.w.ids.ULID()+".tmp")
	t, err := c.root.Create(tmp, newFileMode)
	if err != nil {
		return pathErr(err)
	}
	done := false
	defer func() {
		if !done {
			_ = t.Close()
			_ = c.root.Remove(tmp)
		}
	}()
	if n, err := io.Copy(t, io.NewSectionReader(f, 0, up.size)); err != nil || n != up.size {
		return errors.Join(errStaging, err)
	}
	if keep != 0 {
		if err := t.Chmod(keep); err != nil {
			return err
		}
	}
	if err := t.Sync(); err != nil {
		return err
	}
	if err := t.Close(); err != nil {
		return err
	}
	if err := c.root.Rename(tmp, target); err != nil {
		return pathErr(err)
	}
	done = true
	u.w.syncDir(c, dir)
	return nil
}

// StartPurge purges expired stagings once before it returns, then every 24 h on the clock
// until ctx ends. It returns the first purge's error; the daily purge goes on either way.
func (u *Uploader) StartPurge(ctx context.Context) error {
	err := PurgeUploads(u.w.s.cfg.DataDir, u.cfg.Clock.Now())
	go func() {
		for {
			t := u.cfg.Clock.NewTimer(24 * time.Hour)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C():
			}
			if err := PurgeUploads(u.w.s.cfg.DataDir, u.cfg.Clock.Now()); err != nil {
				u.w.s.log.Warn("fs: upload staging purge failed", "error_type", fmt.Sprintf("%T", err))
			}
		}
	}()
	return err
}

// PurgeUploads removes stagings under <dataDir>/uploads older than 24 hours at now, by their
// last write. Only regular files directly in that folder are removed; a symlink is never
// followed and nothing outside the folder is touched.
func PurgeUploads(dataDir string, now time.Time) error {
	r, err := stagingRoot(dataDir, false)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) <= stagingKeep {
			continue
		}
		if err := r.Remove(e.Name()); err != nil && !errors.Is(err, iofs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
