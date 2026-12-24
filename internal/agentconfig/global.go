package agentconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxConfig   = 256 * 1024 // the largest file that is read or written
	missingEtag = "m0-0"     // the etag of a file that does not exist
	keepBackups = 20         // versions of one file
	newFile     = 0o600
	newFolder   = 0o700
	keepModes   = iofs.ModePerm | iofs.ModeSetuid | iofs.ModeSetgid | iofs.ModeSticky
)

var (
	errGlobalUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This configuration file is not available on this server."}
	errGlobalConflict    = &rpc.Error{Code: serverError, DataCode: "conflict", Message: "The file changed since you opened it."}
	errGlobalTooLarge    = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Configuration files over 256 KiB cannot be opened or saved here."}
	errGlobalDenied      = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errGlobalNotFound    = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This file does not exist."}
	errKeptFile          = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This file cannot be deleted. You can empty it."}
)

// Layout is what an agent adapter adds when it can say where a member's own files are.
type Layout interface {
	// ConfigFolder is the configuration folder of an agent run with env.
	ConfigFolder(env agent.Env) (string, error)
	// ConfigPath is the file of a kind, relative to that folder and with slashes.
	ConfigPath(kind, name string) (string, bool)
}

// globalStore holds the files of a member's own configuration folder. These are the user's
// real files, so every content it replaces or deletes is kept first. Every path goes through
// a confined root of the folder, and a link below the folder is refused wherever it leads.
type globalStore struct {
	cfg *Config
	// mu orders the changes, so that of two saves with one etag exactly one wins.
	mu sync.Mutex
}

func newGlobalStore(cfg *Config) store { return &globalStore{cfg: cfg} }

// area is one member's configuration folder.
type area struct {
	layout Layout
	folder string
	env    agent.Env // the caller's, which leads to folder
}

// area finds the folder of the caller, and of nobody else.
func (s *globalStore) area(ctx context.Context, t Target) (area, error) {
	layout, ok := t.Agent.(Layout)
	if !ok || s.cfg.Env == nil || s.cfg.DB == nil || !id.Valid(t.MemberID) {
		return area{}, errGlobalUnavailable
	}
	env, err := s.cfg.Env.MemberEnv(ctx, t.MemberID)
	if err != nil {
		return area{}, err
	}
	folder, err := layout.ConfigFolder(env)
	if err != nil {
		return area{}, err
	}
	var role string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ?`, t.MemberID).Scan(&role); err != nil {
		return area{}, fmt.Errorf("agentconfig: reading the member's role: %w", err)
	}
	// Without a folder of their own, a member's environment leads to the owner's folder.
	if role != rpc.RoleOwner.String() {
		home, err := integration.MemberDir(s.cfg.DataDir, t.MemberID)
		if err != nil {
			return area{}, err
		}
		if !inside(home, folder) {
			return area{}, errGlobalUnavailable
		}
	}
	return area{layout: layout, folder: folder, env: env}, nil
}

// inside reports whether folder lies below home, by name and, when it exists, also after its
// links are followed.
func inside(home, folder string) bool {
	below := func(base, p string) bool {
		rel, err := filepath.Rel(base, p)
		return err == nil && rel != "." && filepath.IsLocal(rel)
	}
	if !below(home, folder) {
		return false
	}
	realFolder, err := filepath.EvalSymlinks(folder)
	if errors.Is(err, iofs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	realHome, err := filepath.EvalSymlinks(home)
	return err == nil && below(realHome, realFolder)
}

// locate is area plus the path of one file in it.
func (s *globalStore) locate(ctx context.Context, t Target, file ID) (area, string, error) {
	a, err := s.area(ctx, t)
	if err != nil {
		return area{}, "", err
	}
	rel, ok := a.layout.ConfigPath(string(file.Kind), file.Name)
	if !ok {
		return area{}, "", errGlobalUnavailable
	}
	return a, rel, nil
}

// open returns the confined root of the folder, or nil when there is no folder yet and
// create is false.
func (a area) open(create bool) (*confine.Root, error) {
	if create {
		if err := os.MkdirAll(a.folder, newFolder); err != nil {
			return nil, globalFailed("creating the configuration folder", err)
		}
	}
	root, err := confine.OpenRoot(a.folder)
	if !create && errors.Is(err, iofs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, globalFailed("opening the configuration folder", err)
	}
	return root, nil
}

func closeRoot(root *confine.Root) {
	if root != nil {
		_ = root.Close()
	}
}

// look describes rel. Every element on the way must be a real folder, and the last one a
// regular file, or a folder with wantDir: a link is never followed, so no id can reach
// another file through one. A missing name is iofs.ErrNotExist.
func look(root *confine.Root, rel string, wantDir bool) (iofs.FileInfo, error) {
	parts := strings.Split(rel, "/")
	var fi iofs.FileInfo
	for i := range parts {
		var err error
		fi, err = root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, iofs.ErrNotExist) {
			return nil, iofs.ErrNotExist
		}
		if err != nil {
			return nil, errGlobalDenied
		}
		if i < len(parts)-1 || wantDir {
			if !fi.IsDir() {
				return nil, errGlobalDenied
			}
		} else if !fi.Mode().IsRegular() {
			return nil, errGlobalDenied
		}
	}
	return fi, nil
}

// load reads the file rel of at most limit bytes. A file that does not exist, or a nil
// root, gives a nil FileInfo and no error.
func load(root *confine.Root, rel string, limit int64) ([]byte, iofs.FileInfo, error) {
	if root == nil {
		return nil, nil, nil
	}
	seen, err := look(root, rel, false)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, errGlobalDenied
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, globalFailed("reading the file", err)
	}
	// A link put in the file's place since the check would open another file.
	if !os.SameFile(seen, fi) {
		return nil, nil, errGlobalConflict
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, globalFailed("reading the file", err)
	}
	if int64(len(data)) > limit {
		return nil, nil, errGlobalTooLarge
	}
	return data, fi, nil
}

func (s *globalStore) list(ctx context.Context, t Target) ([]File, error) {
	a, err := s.area(ctx, t)
	if err != nil {
		return nil, err
	}
	root, err := a.open(false)
	if err != nil {
		return nil, err
	}
	defer closeRoot(root)
	out := []File{}
	for _, cf := range t.Agent.ConfigFiles(agent.ScopeGlobal, a.folder, a.env) {
		// An absolute path is a managed file, which is not in the member's folder.
		if path.IsAbs(cf.Path) || filepath.IsAbs(cf.Path) {
			continue
		}
		name := ""
		switch Kind(cf.Kind) {
		case KindSkill:
			name = path.Base(path.Dir(cf.Path))
		case KindRule, KindCommand, KindAgent:
			name = strings.TrimSuffix(path.Base(cf.Path), path.Ext(cf.Path))
		}
		spelled := cf.Kind
		if name != "" {
			spelled += ":" + name
		}
		file, err := ParseID(spelled)
		if err != nil {
			continue
		}
		if p, ok := a.layout.ConfigPath(cf.Kind, name); !ok || p != cf.Path {
			continue
		}
		exists := false
		if root != nil {
			switch _, err := look(root, cf.Path, false); {
			case err == nil:
				exists = true
			case !errors.Is(err, iofs.ErrNotExist):
				continue // a link or a special file is not listed
			}
		}
		out = append(out, File{ID: file.String(), Path: cf.Path, Exists: exists})
	}
	return out, nil
}

func (s *globalStore) read(ctx context.Context, t Target, file ID) (string, string, error) {
	a, rel, err := s.locate(ctx, t, file)
	if err != nil {
		return "", "", err
	}
	root, err := a.open(false)
	if err != nil {
		return "", "", err
	}
	defer closeRoot(root)
	data, fi, err := load(root, rel, maxConfig)
	if err != nil {
		return "", "", err
	}
	if fi == nil {
		return "", missingEtag, nil
	}
	return string(data), Etag(fi), nil
}

func (s *globalStore) write(ctx context.Context, t Target, file ID, content string, ifMatch *string) (Written, error) {
	a, rel, err := s.locate(ctx, t, file)
	if err != nil {
		return Written{}, err
	}
	if len(content) > maxConfig {
		return Written{}, errGlobalTooLarge
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := a.open(false)
	if err != nil {
		return Written{}, err
	}
	defer func() { closeRoot(root) }()
	previous, fi, err := load(root, rel, maxConfig)
	if err != nil {
		return Written{}, err
	}
	if _, err := Validate(file, agent.ScopeGlobal, string(previous), content); err != nil {
		return Written{}, err
	}
	current := missingEtag
	if fi != nil {
		current = Etag(fi)
	}
	if ifMatch != nil && *ifMatch != current {
		return Written{}, errGlobalConflict
	}
	if fi != nil && string(previous) != content {
		if err := s.backup(t.MemberID, file, previous); err != nil {
			return Written{}, err
		}
	}
	if root == nil {
		if root, err = a.open(true); err != nil {
			return Written{}, err
		}
	}
	if err := makeFolders(root, path.Dir(rel)); err != nil {
		return Written{}, err
	}
	etag, err := s.save(root, rel, fi, []byte(content))
	if err != nil {
		return Written{}, err
	}
	return Written{Etag: etag}, nil
}

// makeFolders creates the missing folders of dir, owner-only.
func makeFolders(root *confine.Root, dir string) error {
	if dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		_, err := look(root, p, true)
		if errors.Is(err, iofs.ErrNotExist) {
			if err := root.Mkdir(p, newFolder); err != nil && !errors.Is(err, iofs.ErrExist) {
				return globalFailed("creating a folder", err)
			}
			_, err = look(root, p, true)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// save replaces rel atomically, so that a reader sees the old content or the new one and
// never a part of it, and returns the new etag. old is the file it replaces, nil for a new
// one; its mode is kept.
func (s *globalStore) save(root *confine.Root, rel string, old iofs.FileInfo, content []byte) (string, error) {
	const doing = "saving the file"
	tmp := path.Join(path.Dir(rel), "."+s.cfg.IDs.ULID()+".tmp")
	f, err := root.Create(tmp, newFile)
	if err != nil {
		return "", globalFailed(doing, err)
	}
	done := false
	defer func() {
		if !done {
			_ = f.Close()
			_ = root.Remove(tmp)
		}
	}()
	if _, err := f.Write(content); err != nil {
		return "", globalFailed(doing, err)
	}
	if old != nil {
		if err := f.Chmod(old.Mode() & keepModes); err != nil {
			return "", globalFailed(doing, err)
		}
	}
	if err := f.Sync(); err != nil {
		return "", globalFailed(doing, err)
	}
	st, err := f.Stat()
	if err != nil {
		return "", globalFailed(doing, err)
	}
	if err := f.Close(); err != nil {
		return "", globalFailed(doing, err)
	}
	if err := root.Rename(tmp, rel); err != nil {
		return "", globalFailed(doing, err)
	}
	done = true
	s.syncFolder(root, path.Dir(rel))
	return Etag(st), nil
}

// syncFolder makes a rename durable where the OS allows it (not on Windows). The save has
// already happened, so a failure is only logged.
func (s *globalStore) syncFolder(root *confine.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := root.OpenDir(dir)
	if err == nil {
		err = errors.Join(d.Sync(), d.Close())
	}
	if err != nil {
		s.cfg.Logger.Warn("agentconfig: folder not synced after a save", "error_type", fmt.Sprintf("%T", err))
	}
}

// backup keeps content as the newest version of the member's file, below the data folder,
// and drops all but the newest keepBackups versions.
func (s *globalStore) backup(memberID string, file ID, content []byte) error {
	const doing = "keeping the previous version"
	if s.cfg.DataDir == "" {
		return errGlobalUnavailable
	}
	// A name is its own folder: the id holds a ':', which Windows refuses in a file name.
	dir := filepath.Join(s.cfg.DataDir, "backups", "agent-config", memberID, string(file.Kind), file.Name)
	if err := os.MkdirAll(dir, newFolder); err != nil {
		return globalFailed(doing, err)
	}
	// ULIDs sort by the time they were made.
	f, err := os.OpenFile(filepath.Join(dir, s.cfg.IDs.ULID()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, newFile)
	if err != nil {
		return globalFailed(doing, err)
	}
	_, err = f.Write(content)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return globalFailed(doing, err)
	}
	entries, err := os.ReadDir(dir) // sorted by name
	if err != nil {
		return globalFailed(doing, err)
	}
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return !e.Type().IsRegular() || !id.Valid(e.Name()) })
	for _, e := range entries[:max(len(entries)-keepBackups, 0)] {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			s.cfg.Logger.Warn("agentconfig: an old version was not removed", "error_type", fmt.Sprintf("%T", err))
		}
	}
	return nil
}

func (s *globalStore) remove(ctx context.Context, t Target, file ID) (*string, error) {
	switch file.Kind {
	case KindRule, KindSkill, KindCommand, KindAgent:
	default:
		return nil, errKeptFile
	}
	a, rel, err := s.locate(ctx, t, file)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := a.open(false)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errGlobalNotFound
	}
	defer closeRoot(root)
	if file.Kind == KindSkill {
		dir := path.Dir(rel)
		if path.Base(dir) != file.Name {
			return nil, errGlobalUnavailable // the skill has no folder of its own
		}
		return nil, s.trash(root, a.folder, dir, t.MemberID)
	}
	previous, fi, err := load(root, rel, math.MaxInt64-1)
	if err != nil {
		return nil, err
	}
	if fi == nil {
		return nil, errGlobalNotFound
	}
	if err := s.backup(t.MemberID, file, previous); err != nil {
		return nil, err
	}
	if err := root.Remove(rel); err != nil {
		return nil, globalFailed("deleting the file", err)
	}
	return nil, nil
}

// trash moves the folder dir of the root to <data>/trash/<member id>/<unix_ms>-<name>, where
// the daily purge of the trash finds it. It copies and then removes, because the two folders
// may be on different volumes; a failed copy leaves the source whole.
func (s *globalStore) trash(root *confine.Root, folder, dir, memberID string) error {
	const doing = "moving the folder to the trash"
	if _, err := look(root, dir, true); errors.Is(err, iofs.ErrNotExist) {
		return errGlobalNotFound
	} else if err != nil {
		return err
	}
	if s.cfg.DataDir == "" {
		return errGlobalUnavailable
	}
	tdir := filepath.Join(s.cfg.DataDir, "trash", memberID)
	if err := os.MkdirAll(tdir, newFolder); err != nil {
		return globalFailed(doing, err)
	}
	troot, err := os.OpenRoot(tdir)
	if err != nil {
		return globalFailed(doing, err)
	}
	defer troot.Close()
	ms := s.cfg.Clock.Now().UnixMilli()
	name := ""
	for {
		name = strconv.FormatInt(ms, 10) + "-" + path.Base(dir)
		_, err := troot.Lstat(name)
		if errors.Is(err, iofs.ErrNotExist) {
			break
		}
		if err != nil {
			return globalFailed(doing, err)
		}
		ms++
	}
	if err := copyTree(root, folder, dir, troot, name); err != nil {
		_ = troot.RemoveAll(name)
		return globalFailed(doing, err)
	}
	if err := root.RemoveAll(dir); err != nil {
		return globalFailed(doing, err)
	}
	return nil
}

// copyTree copies src of the root to name in the trash, links as links. A special file is
// refused. folder is the folder of the root, used only to read where a link points.
func copyTree(root *confine.Root, folder, src string, troot *os.Root, name string) error {
	fi, err := root.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case fi.IsDir():
		d, err := root.OpenDir(src)
		if err != nil {
			return err
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return err
		}
		if err := troot.Mkdir(name, newFolder); err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyTree(root, folder, path.Join(src, e.Name()), troot, path.Join(name, e.Name())); err != nil {
				return err
			}
		}
		return nil
	case fi.Mode()&iofs.ModeSymlink != 0:
		target, err := os.Readlink(filepath.Join(folder, filepath.FromSlash(src)))
		if err != nil {
			return err
		}
		return troot.Symlink(target, name)
	case fi.Mode().IsRegular():
		in, err := root.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := troot.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Sync(), out.Close())
	}
	return errGlobalDenied
}

// failed is an error of the file system without the path it names.
func globalFailed(doing string, err error) error {
	if pe, ok := errors.AsType[*iofs.PathError](err); ok {
		err = pe.Err
	} else if le, ok := errors.AsType[*os.LinkError](err); ok {
		err = le.Err
	}
	return fmt.Errorf("agentconfig: %s: %w", doing, err)
}
