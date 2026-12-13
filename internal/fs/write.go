// The write side of F-11: fs.write, fs.write.begin, fs.mkdir, fs.rename (here) and
// fs.delete with the trash (trash.go).
//
// Every path goes through internal/fs/confine inside a root Service.open accepted (D-59
// data-directory guard included); a Viewer never gets here because every write method needs
// the member role. A save writes a temporary file in the target's own folder, fsyncs it,
// renames it over the target and fsyncs the folder, so the target is always wholly old or
// wholly new; the temporary file is removed on every failure. The etag check and the rename
// run under a per-path lock, so concurrent saves of one path are ordered and exactly one
// save of a given etag wins. Nothing here logs a path or file content.
package fs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxEditable  = 2 * 1024 * 1024 // fs.write.begin size cap: files up to 2 MiB are editable (F-11)
	uploadPrefix = "u_"            // common.json upload_id
	uploadTTL    = 15 * time.Minute
	// newFileMode is the mode a save asks for when it creates a file; the umask applies, as
	// for any editor (SPEC 6.2 names no default).
	newFileMode = 0o666
	keepModes   = iofs.ModePerm | iofs.ModeSetuid | iofs.ModeSetgid | iofs.ModeSticky
)

var (
	errConflict = &rpc.Error{Code: serverError, DataCode: "conflict", Message: "The file or folder changed or already exists."}
	errTooLarge = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Files over 2 MiB cannot be saved here."}
	errUpload   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The upload is unknown, unfinished or for another file."}
	errProtect  = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "The project root and its .git cannot be changed here."}
	// errUploadBytes is ReceiveUpload's refusal; it never names the upload's file.
	errUploadBytes = errors.New("fs: the upload is unknown, finished or not the announced size")
)

// WriteConfig configures the write side of the files service.
type WriteConfig struct {
	// Clock names trash entries (<unix_ms>) and schedules the trash purge.
	Clock clock.Clock
	// Grant announces a channel kind and ref on the caller's connection (conn.Grant in the
	// daemon); fs.write.begin announces ("upload", <upload id>).
	Grant func(ctx context.Context, kind, ref string) error
}

// Writer serves the F-11 write methods on top of a Service.
type Writer struct {
	s     *Service
	cfg   WriteConfig
	ids   *id.Generator
	locks pathLocks
	// fault is the test-only seam (write_export_test.go); nil in production.
	fault func(step string) error

	mu      sync.Mutex
	uploads map[string]*upload
}

// upload is one fs.write.begin: the save it was checked for and, once received, its bytes.
type upload struct {
	member, project, root, path string
	size                        int64
	begun                       time.Time
	data                        []byte // nil until ReceiveUpload took all size bytes
}

// NewWriter returns the write side of s.
func NewWriter(s *Service, cfg WriteConfig) (*Writer, error) {
	if s == nil || cfg.Clock == nil || cfg.Grant == nil {
		return nil, errors.New("fs: NewWriter needs a Service, a Clock and a Grant")
	}
	return &Writer{s: s, cfg: cfg, ids: id.NewGenerator(cfg.Clock.Now), uploads: map[string]*upload{}}, nil
}

// Register registers fs.write, fs.write.begin, fs.mkdir, fs.rename and fs.delete on r.
func (w *Writer) Register(r *rpc.Router) {
	r.Register("fs.write", w.write)
	r.Register("fs.write.begin", w.writeBegin)
	r.Register("fs.mkdir", w.mkdir)
	r.Register("fs.rename", w.rename)
	r.Register("fs.delete", w.delete)
}

func (w *Writer) step(name string) error {
	if w.fault == nil {
		return nil
	}
	return w.fault(name)
}

type writeParams struct {
	ProjectID string  `json:"project_id"`
	Root      string  `json:"root"`
	Path      string  `json:"path"`
	To        string  `json:"to"`
	Content   *string `json:"content"`
	Upload    *string `json:"upload"`
	IfMatch   *string `json:"if_match"`
	Size      int64   `json:"size"`
}

// lockTarget resolves the file a save of p replaces or creates, takes its lock and returns
// it with the function that releases the lock. The lock key is the resolved name, so a save
// through an alias and a direct save share one lock; the resolution is confirmed under the
// lock, where no other save of that file can rename over it. A name that changed between
// the resolution and the lock (another save won the race, or an outside change) resolves
// once more; a second mismatch denies.
func (w *Writer) lockTarget(c *call, p string) (string, func(), error) {
	for try := 0; ; try++ {
		target, err := c.target(p)
		if err == nil {
			unlock := w.locks.lock(c.canon + "\x00" + target)
			if err = c.sameEntry(p, target); err == nil {
				return target, unlock, nil
			}
			unlock()
		}
		if err != errMoved {
			return "", nil, err
		}
		if try > 0 {
			return "", nil, errDenied
		}
	}
}

// errMoved is lockTarget's internal signal that p no longer resolves as it did; it never
// reaches a caller.
var errMoved = errors.New("fs: the name changed while it was resolved")

// sameEntry confirms that p still resolves to target through confine: the same file, or
// both free in the same folder. Any other answer is errMoved.
func (c *call) sameEntry(p, target string) error {
	a, errA := c.root.Stat(p)
	b, errB := c.root.Stat(target)
	for _, err := range []error{errA, errB} {
		if err != nil && !errors.Is(err, iofs.ErrNotExist) {
			return pathErr(err)
		}
	}
	if errA == nil && errB == nil && os.SameFile(a, b) {
		return nil
	}
	if errA == nil || errB == nil {
		return errMoved
	}
	if a, err := c.root.Stat(path.Dir(path.Clean(p))); err == nil {
		if b, err := c.root.Stat(path.Dir(target)); err == nil && os.SameFile(a, b) {
			return nil
		}
	}
	return errMoved
}

// target resolves the file a save of p replaces or creates: the root-relative path with
// every in-root symlink followed (confine refuses the rest), so a save through a link keeps
// the link. lockTarget confirms it under the lock; the checks against if_match run there too.
func (c *call) target(p string) (string, error) {
	_, err := c.root.Stat(p)
	if err == nil {
		rel, ok := c.realRel(p)
		if !ok {
			return "", errMoved
		}
		return rel, nil
	}
	if !errors.Is(err, iofs.ErrNotExist) {
		return "", pathErr(err)
	}
	if _, err := c.root.Lstat(p); err == nil {
		return "", errConflict // a dangling link holds the name
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return "", pathErr(err)
	}
	dir, base := path.Split(path.Clean(p))
	dir = cleanDir(dir)
	if fi, err := c.root.Stat(dir); err != nil {
		return "", pathErr(err)
	} else if !fi.IsDir() {
		return "", errNotDir
	}
	realDir, ok := c.realRel(dir)
	if !ok {
		return "", errMoved
	}
	return path.Join(realDir, base), nil
}

func cleanDir(dir string) string {
	if dir = strings.TrimSuffix(dir, "/"); dir == "" {
		return "."
	}
	return dir
}

// check is the conditional part of a save, run under the target's lock: if_match null means
// the name must be free; otherwise it must be a regular file whose etag is if_match. It
// returns the mode to keep (0 for a new file).
func (c *call) check(target string, ifMatch *string) (iofs.FileMode, error) {
	fi, err := c.root.Lstat(target)
	switch {
	case errors.Is(err, iofs.ErrNotExist):
		if ifMatch != nil {
			return 0, errConflict
		}
		return 0, nil
	case err != nil:
		return 0, pathErr(err)
	case ifMatch == nil:
		return 0, errConflict
	case !fi.Mode().IsRegular():
		return 0, errNotFile
	case etagOf(fi) != *ifMatch:
		return 0, errConflict
	}
	return fi.Mode() & keepModes, nil
}

func etagOf(fi iofs.FileInfo) string {
	return fmt.Sprintf("m%d-%d", fi.ModTime().UnixMilli(), fi.Size())
}

// write answers fs.write: inline content, or the bytes of an upload begun by fs.write.begin.
func (w *Writer) write(ctx context.Context, req *rpc.Request) (any, error) {
	var p writeParams
	if json.Unmarshal(req.Params, &p) != nil || (p.Content == nil) == (p.Upload == nil) {
		return nil, errParams
	}
	c, err := w.s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	var content []byte
	if p.Upload != nil {
		if content, err = w.takeUpload(req, p); err != nil {
			return nil, err
		}
	} else {
		content = []byte(*p.Content)
	}
	if len(content) > maxEditable {
		return nil, errTooLarge
	}
	target, unlock, err := w.lockTarget(c, p.Path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	keep, err := c.check(target, p.IfMatch)
	if err != nil {
		return nil, err
	}
	etag, err := w.save(c, target, keep, content)
	if err != nil {
		return nil, err
	}
	return map[string]string{"etag": etag}, nil
}

// save writes content to target atomically and returns the new etag. keep is the mode of
// the file it replaces, 0 for a new file.
func (w *Writer) save(c *call, target string, keep iofs.FileMode, content []byte) (string, error) {
	dir := path.Dir(target)
	tmp := path.Join(dir, "."+w.ids.ULID()+".tmp")
	if err := w.step("temp-create"); err != nil {
		return "", err
	}
	f, err := c.root.Create(tmp, newFileMode)
	if err != nil {
		return "", pathErr(err)
	}
	done := false
	defer func() {
		if !done {
			_ = f.Close()
			_ = c.root.Remove(tmp)
		}
	}()
	if err := w.step("temp-write"); err != nil {
		return "", err
	}
	if _, err := io.Copy(f, bytes.NewReader(content)); err != nil {
		return "", err
	}
	if keep != 0 {
		if err := w.step("temp-chmod"); err != nil {
			return "", err
		}
		if err := f.Chmod(keep); err != nil {
			return "", err
		}
	}
	if err := w.step("temp-sync"); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := w.step("rename"); err != nil {
		return "", err
	}
	if err := c.root.Rename(tmp, target); err != nil {
		return "", pathErr(err)
	}
	done = true
	w.syncDir(c, dir)
	return etagOf(st), nil
}

// syncDir makes a rename in dir durable where the OS allows it (not on Windows). The save
// has already happened, so a failure is only logged.
func (w *Writer) syncDir(c *call, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	err := w.step("dir-sync")
	if err == nil {
		var d interface {
			Sync() error
			Close() error
		}
		if d, err = c.root.OpenDir(dir); err == nil {
			err = errors.Join(d.Sync(), d.Close())
		}
	}
	if err != nil {
		w.s.log.Warn("fs: folder not synced after a save", "error_type", fmt.Sprintf("%T", err))
	}
}

// writeBegin answers fs.write.begin: the same checks as a save, then an upload id that the
// caller's connection may open as an upload channel. The check runs again at commit.
func (w *Writer) writeBegin(ctx context.Context, req *rpc.Request) (any, error) {
	var p writeParams
	if json.Unmarshal(req.Params, &p) != nil || p.Size < 0 {
		return nil, errParams
	}
	if p.Size > maxEditable {
		return nil, errTooLarge
	}
	c, err := w.s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	target, unlock, err := w.lockTarget(c, p.Path)
	if err != nil {
		return nil, err
	}
	_, err = c.check(target, p.IfMatch)
	unlock()
	if err != nil {
		return nil, err
	}
	up := uploadPrefix + w.ids.ULID()
	now := w.cfg.Clock.Now()
	w.mu.Lock()
	// ponytail: uploads live in memory (at most 2 MiB each) and expire 15 min after begin;
	// stage them under the data directory if many large concurrent saves show up.
	maps.DeleteFunc(w.uploads, func(_ string, u *upload) bool { return now.Sub(u.begun) > uploadTTL })
	w.uploads[up] = &upload{member: memberOf(req), project: p.ProjectID, root: p.Root, path: p.Path, size: p.Size, begun: now}
	w.mu.Unlock()
	if err := w.cfg.Grant(ctx, "upload", up); err != nil {
		w.mu.Lock()
		delete(w.uploads, up)
		w.mu.Unlock()
		return nil, err
	}
	return map[string]string{"upload": up}, nil
}

func memberOf(req *rpc.Request) string {
	if c, ok := req.Principal.(rpc.Caller); ok {
		return c.MemberID()
	}
	return ""
}

// takeUpload removes and returns the bytes of the upload fs.write names. It must have been
// begun by the same member for the same project, root and path, and received in full.
func (w *Writer) takeUpload(req *rpc.Request, p writeParams) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	u, ok := w.uploads[*p.Upload]
	if !ok || u.data == nil || u.member != memberOf(req) || u.project != p.ProjectID || u.root != p.Root || u.path != p.Path {
		return nil, errUpload
	}
	delete(w.uploads, *p.Upload)
	return u.data, nil
}

// ReceiveUpload takes the bytes of an upload begun by fs.write.begin: S63a's upload channel
// handler hands the channel's reader here; fs.write naming the upload commits them. Exactly
// the announced size must arrive; anything else drops the upload.
func (w *Writer) ReceiveUpload(ctx context.Context, upload string, r io.Reader) error {
	w.mu.Lock()
	u, ok := w.uploads[upload]
	if ok && u.data != nil {
		ok = false
	}
	w.mu.Unlock()
	if !ok {
		return errUploadBytes
	}
	b, err := io.ReadAll(io.LimitReader(r, u.size+1))
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.uploads[upload] != u || u.data != nil {
		return errUploadBytes
	}
	if err != nil || ctx.Err() != nil || int64(len(b)) != u.size {
		delete(w.uploads, upload)
		return errors.Join(errUploadBytes, err)
	}
	u.data = b
	return nil
}

// mkdir answers fs.mkdir: one new folder (the umask applies).
func (w *Writer) mkdir(ctx context.Context, req *rpc.Request) (any, error) {
	var p writeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	c, err := w.s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if err := c.root.Mkdir(p.Path, 0o777); err != nil {
		return nil, mutErr(err)
	}
	return struct{}{}, nil
}

// rename answers fs.rename: a file or folder moves to a free name; both paths are confined,
// the root and .git never move, and a symlink or special file is not a rename source.
func (w *Writer) rename(ctx context.Context, req *rpc.Request) (any, error) {
	var p writeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	c, err := w.s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	fi, err := c.mutable(p.Path)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return nil, errNotFile
	}
	if _, err := c.root.Lstat(p.To); err == nil {
		return nil, errConflict
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return nil, pathErr(err)
	}
	unlock := w.locks.lock(c.canon+"\x00"+path.Clean(p.Path), c.canon+"\x00"+path.Clean(p.To))
	defer unlock()
	if _, err := c.root.Lstat(p.To); err == nil {
		return nil, errConflict
	}
	if err := c.root.Rename(p.Path, p.To); err != nil {
		return nil, mutErr(err)
	}
	return struct{}{}, nil
}

// mutable describes the entry p names (a symlink itself) once confine accepts p, and refuses
// the root and .git (MINOR): by name in any folder and by file identity with the root's
// .git, so a case variant on a case-insensitive volume is caught too.
func (c *call) mutable(p string) (iofs.FileInfo, error) {
	fi, err := c.root.Lstat(p)
	if err != nil {
		return nil, pathErr(err)
	}
	clean := path.Clean(p)
	if clean == "." || strings.EqualFold(path.Base(clean), ".git") {
		return nil, errProtect
	}
	for _, protected := range []string{".", ".git"} {
		if pf, err := c.root.Lstat(protected); err == nil && os.SameFile(pf, fi) {
			return nil, errProtect
		}
	}
	return fi, nil
}

// mutErr maps a confine error of a change: a missing name is not_found, an existing one
// conflict, anything else denied.
func mutErr(err error) error {
	if errors.Is(err, iofs.ErrExist) {
		return errConflict
	}
	return pathErr(err)
}

// pathLocks is one mutex per key, held only while a call uses it.
type pathLocks struct {
	mu sync.Mutex
	m  map[string]*pathLock
}

type pathLock struct {
	sync.Mutex
	users int
}

// lock takes the locks of keys in sorted order (so two calls never deadlock) and returns
// the function that releases them.
func (l *pathLocks) lock(keys ...string) func() {
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	held := make([]*pathLock, len(keys))
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*pathLock{}
	}
	for i, k := range keys {
		pl := l.m[k]
		if pl == nil {
			pl = &pathLock{}
			l.m[k] = pl
		}
		pl.users++
		held[i] = pl
	}
	l.mu.Unlock()
	for _, pl := range held {
		pl.Lock()
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for i, pl := range held {
			pl.Unlock()
			if pl.users--; pl.users == 0 {
				delete(l.m, keys[i])
			}
		}
	}
}
