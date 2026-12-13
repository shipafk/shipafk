// Package fs serves the read paths of F-11: fs.list, fs.read and fs.search.
//
// Every path is resolved through internal/fs/confine inside the root the RootResolver names
// ("main" or a session id; the router has already checked project access and that a session
// belongs to the project). The daemon's data directory is never a readable root, nor is any
// root that contains it; only session worktrees below <data>/worktrees are (D-59). Since a
// root never contains the data directory and confine refuses every escape, no path target
// can reach it either. A Viewer never gets .env, .env.* or .git/config (FS-SECRETS): fs.read
// denies them with permission_denied, fs.list and fs.search leave them out of the result, so
// a listing or a search never reveals their content and the rest of the answer stays usable.
// Answers never carry a path outside the root, and nothing here logs a path or file content.
package fs

import (
	"context"
	"encoding/json"
	"errors"
	iofs "io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

// RootResolver returns the absolute directory of root ("main" or a session id) of the
// project projectID. Any error denies.
type RootResolver func(ctx context.Context, projectID, root string) (string, error)

// Config configures the files service.
type Config struct {
	Roots   RootResolver
	DataDir string // the daemon's data directory: never readable as a root or a path target
	Logger  *slog.Logger
}

// Service serves the fs read methods.
type Service struct {
	cfg Config
	log *slog.Logger
	ids *id.Generator
}

const (
	serverError = -32000
	frameMax    = 65514 // one control-frame payload (SPEC 6.1)
	envelope    = 64    // {"jsonrpc":"2.0","id":<int64>,"result":...} around a result
	// worktreesDir holds the session worktrees inside the data directory (SPEC 5.3).
	worktreesDir = "worktrees"
)

var (
	errDenied   = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errNotFound = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This file or folder does not exist."}
	errNotFile  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This is not a regular file."}
	errNotDir   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This is not a folder."}
	errParams   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
	errCursor   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The cursor is not valid; start again without it."}
)

// New returns the files service.
func New(cfg Config) (*Service, error) {
	if cfg.Roots == nil || !filepath.IsAbs(cfg.DataDir) {
		return nil, errors.New("fs: Roots and an absolute DataDir are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: log, ids: id.NewGenerator(time.Now)}, nil
}

// Register registers fs.list, fs.read and fs.search on r.
func (s *Service) Register(r *rpc.Router) {
	r.Register("fs.list", s.list)
	r.Register("fs.read", s.read)
	r.Register("fs.search", s.search)
}

// call is one request's opened root.
type call struct {
	root   *confine.Root
	canon  string // canonical absolute path of the root
	viewer bool   // FS-SECRETS applies
}

// open resolves and opens the root of one request. Every failure is permission_denied.
func (s *Service) open(ctx context.Context, req *rpc.Request, projectID, root string) (*call, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errDenied
	}
	dir, err := s.cfg.Roots(ctx, projectID, root)
	if err != nil || !filepath.IsAbs(dir) {
		return nil, errDenied
	}
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil || s.dataOverlap(canon) {
		return nil, errDenied
	}
	r, err := confine.OpenRoot(canon)
	if err != nil {
		return nil, errDenied
	}
	// The opened handle must be the folder the data guard checked.
	got, err1 := r.Stat(".")
	want, err2 := os.Stat(canon)
	if err1 != nil || err2 != nil || !os.SameFile(got, want) {
		_ = r.Close()
		return nil, errDenied
	}
	return &call{root: r, canon: canon, viewer: c.Role() <= rpc.RoleViewer}, nil
}

func (c *call) close() { _ = c.root.Close() }

// dataOverlap reports whether the canonical root may not be read under D-59: it is the data
// directory, contains it, or lies inside it anywhere but strictly below <data>/worktrees. An
// unresolvable data directory refuses every root.
func (s *Service) dataOverlap(canon string) bool {
	data, err := filepath.EvalSymlinks(s.cfg.DataDir)
	if err != nil {
		return true
	}
	if Within(data, canon) {
		return true
	}
	wt := filepath.Join(data, worktreesDir)
	return Within(canon, data) && !(canon != filepath.Dir(canon) && Within(filepath.Dir(canon), wt))
}

// Within reports whether dir is base or lies inside it. It compares the file identity of dir
// and of each of its parents with base, so a case variant on a case-insensitive volume is the
// same folder. Both must be canonical absolute paths (filepath.EvalSymlinks); a base that
// does not exist contains nothing.
func Within(dir, base string) bool {
	b, err := os.Stat(base)
	if err != nil {
		return false
	}
	for d := dir; ; d = filepath.Dir(d) {
		if fi, err := os.Stat(d); err == nil && os.SameFile(fi, b) {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// secretName reports whether the slash path p names a file FS-SECRETS keeps from a Viewer:
// .env or .env.* in any folder, or config in a .git folder. The match ignores case, so a
// case variant on a case-insensitive volume is caught too.
func secretName(p string) bool {
	parts := strings.Split(strings.ToLower(path.Clean(p)), "/")
	base := parts[len(parts)-1]
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	return base == "config" && len(parts) > 1 && parts[len(parts)-2] == ".git"
}

// realRel is the root-relative slash path p resolves to, every symlink followed. It is only
// called for a path confine has already opened, so every link on the way stays inside the
// root; ok is false when the result cannot be named inside the root.
func (c *call) realRel(p string) (string, bool) {
	real, err := filepath.EvalSymlinks(filepath.Join(c.canon, filepath.FromSlash(p)))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(c.canon, real)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// secret reports whether the opened file, reached by p, is one a Viewer may not read: by the
// name asked for and by the file it resolves to (a symlink alias of .env is .env). The
// resolved name is confirmed through confine to be the opened file; any doubt denies.
func (c *call) secret(p string, opened iofs.FileInfo) bool {
	if secretName(p) {
		return true
	}
	rel, ok := c.realRel(p)
	if !ok || secretName(rel) {
		return true
	}
	fi, err := c.root.Stat(rel)
	return err != nil || !os.SameFile(fi, opened)
}

// pathErr maps a confine error: a missing name is not_found, anything else is denied.
func pathErr(err error) error {
	if errors.Is(err, iofs.ErrNotExist) {
		return errNotFound
	}
	return errDenied
}

// cursorOffset reads an fs.list or fs.search cursor: the decimal offset of the next item.
func cursorOffset(cur *string, max int) (int, error) {
	if cur == nil {
		return 0, nil
	}
	n, err := strconv.Atoi(*cur)
	if err != nil || n < 1 || n > max {
		return 0, errCursor
	}
	return n, nil
}

// page returns the items from off whose JSON fits budget bytes, and the cursor of the next
// page ("" when the rest fit).
func page[T any](items []T, off, budget int) ([]T, string) {
	out := []T{}
	for i := off; i < len(items); i++ {
		b, _ := json.Marshal(items[i])
		if budget -= len(b) + 1; budget < 0 {
			return out, strconv.Itoa(i)
		}
		out = append(out, items[i])
	}
	return out, ""
}

// fits reports whether v, as the result of one answer, fits one frame.
func fits(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && len(b)+envelope <= frameMax
}
