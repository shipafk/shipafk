package env

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	historyPurpose = "env-history" // the associated data of a sealed version
	historyKeep    = 20            // versions per file
	writeMaxBytes  = 1 << 20       // of a file that is changed
	setMaxKey      = 128
	setMaxValue    = 64 * 1024
)

var setKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// The refusals of a change. None of them quotes a value or the content of a file.
var (
	errWriteKey       = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "A key starts with a letter or _, holds letters, digits and _, and has at most 128 characters."}
	errWriteValue     = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "A value is text of at most 64 KiB."}
	errWriteSize      = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "This env file is too large to change here."}
	errWriteNoFile    = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This env file does not exist."}
	errWriteNoKey     = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This key is not in the file."}
	errWriteNoVersion = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This version does not exist."}
	errWriteDenied    = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "This file cannot be changed here."}
	errWriteConflict  = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "The file was changed by something else. Load it again."}
)

// renameEnv moves the new content over the file. Tests replace it to fail this step.
var renameEnv = (*confine.Root).Rename

// Version is one earlier content of an env file, without any value.
type Version struct {
	ID          string
	Time        time.Time
	Member      string // the display name of who made the change
	ChangedKeys []string
}

// Set gives key the value value in the file and returns the id of the version that keeps the
// earlier content. With applyToWorktrees the key is set in the sessions' copies too.
func (s *Service) Set(ctx context.Context, by Caller, projectID, path, key, value string, applyToWorktrees bool) (string, error) {
	if !validSetKey(key) {
		return "", errWriteKey
	}
	if len(value) > setMaxValue || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", errWriteValue
	}
	return s.changeKey(ctx, by, projectID, path, "env.set", key, applyToWorktrees,
		func(d *Document) error { return d.Set(key, value) })
}

// Unset removes key from the file and returns the id of the version that keeps the earlier
// content.
func (s *Service) Unset(ctx context.Context, by Caller, projectID, path, key string, applyToWorktrees bool) (string, error) {
	if !validSetKey(key) {
		return "", errWriteKey
	}
	return s.changeKey(ctx, by, projectID, path, "env.unset", key, applyToWorktrees,
		func(d *Document) error {
			if !slices.ContainsFunc(d.Entries(), func(e Entry) bool { return e.Key == key }) {
				return errWriteNoKey
			}
			return d.Unset(key)
		})
}

// History returns the kept versions of the file, the newest first.
func (s *Service) History(ctx context.Context, projectID, path string) ([]Version, error) {
	if _, err := s.mapped(ctx, projectID, path); err != nil {
		return nil, err
	}
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT h.id, h.created_at, m.display_name, h.changed_keys
		FROM env_history h JOIN members m ON m.id = h.member_id
		WHERE h.project_id = ? AND h.file_path = ? ORDER BY h.rowid DESC LIMIT ?`, projectID, path, historyKeep)
	if err != nil {
		return nil, fmt.Errorf("env: read the history: %w", err)
	}
	defer rows.Close()
	list := []Version{}
	for rows.Next() {
		var v Version
		var ts int64
		var keys string
		if err := rows.Scan(&v.ID, &ts, &v.Member, &keys); err != nil {
			return nil, fmt.Errorf("env: read the history: %w", err)
		}
		if err := json.Unmarshal([]byte(keys), &v.ChangedKeys); err != nil {
			return nil, fmt.Errorf("env: read the history: %w", err)
		}
		v.Time = time.UnixMilli(ts)
		list = append(list, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("env: read the history: %w", err)
	}
	return list, nil
}

// Restore writes the content of an earlier version and returns the id of the new version.
func (s *Service) Restore(ctx context.Context, by Caller, projectID, path, versionID string) (string, error) {
	return s.change(ctx, by, projectID, path, "env.restore", func(old []byte) ([]byte, []string, map[string]string, error) {
		var nonce, sealed []byte
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT nonce, ciphertext FROM env_history
			WHERE id = ? AND project_id = ? AND file_path = ?`, versionID, projectID, path).Scan(&nonce, &sealed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, errWriteNoVersion
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("env: read a version: %w", err)
		}
		next, err := s.cfg.Vault.Open(historyPurpose, nonce, sealed)
		if err != nil {
			return nil, nil, nil, err
		}
		keys := changedKeys(old, next)
		return next, keys, map[string]string{"version": versionID, "changed": strconv.Itoa(len(keys))}, nil
	}, nil)
}

// validSetKey is the rule for a key that is set or unset. It is narrower than validKey, which
// covers every key the parser reads.
func validSetKey(key string) bool { return len(key) <= setMaxKey && setKeyPattern.MatchString(key) }

// mapped returns the env file of the project that path names; no other path is served.
func (s *Service) mapped(ctx context.Context, projectID, name string) (File, error) {
	files, err := s.Mapping(ctx, projectID)
	if err != nil {
		return File{}, err
	}
	i := slices.IndexFunc(files, func(f File) bool { return f.Path == name })
	if i < 0 {
		return File{}, errWriteNoFile
	}
	return files[i], nil
}

// lockFile holds the one lock of a file and returns the function that releases it.
func (s *Service) lockFile(key string) func() {
	l, _ := s.locks.LoadOrStore(key, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// changeKey is Set and Unset: apply edits the main checkout's file and, when asked, the
// sessions' copies.
func (s *Service) changeKey(ctx context.Context, by Caller, projectID, name, action, key string,
	applyToWorktrees bool, apply func(*Document) error) (string, error) {
	var copies func()
	if applyToWorktrees {
		copies = func() { s.applyToCopies(context.WithoutCancel(ctx), projectID, name, apply) }
	}
	return s.change(ctx, by, projectID, name, action, func(old []byte) ([]byte, []string, map[string]string, error) {
		next, err := editDocument(old, apply)
		return next, []string{key}, map[string]string{"key": key}, err
	}, copies)
}

// editDocument returns old with apply done to it. A result that could not be read again, over
// a limit of the parser for example, is refused.
func editDocument(old []byte, apply func(*Document) error) ([]byte, error) {
	d, err := Parse(old)
	if err != nil {
		return nil, err
	}
	if err := apply(d); err != nil {
		return nil, err
	}
	next := d.Encode()
	if len(next) > writeMaxBytes {
		return nil, errWriteSize
	}
	if _, err := Parse(next); err != nil {
		return nil, err
	}
	return next, nil
}

// change replaces the content of one file with what edit returns. Under the file's lock it
// reads the file, keeps the old bytes sealed, writes the audit entry and then replaces the
// file; a failure at any step leaves the old file. after runs once the file is replaced,
// still under the lock, so that the copies change in the same order as the file.
func (s *Service) change(ctx context.Context, by Caller, projectID, name, action string,
	edit func(old []byte) (next []byte, keys []string, detail map[string]string, err error), after func()) (string, error) {
	file, err := s.mapped(ctx, projectID, name)
	if err != nil {
		return "", err
	}
	if err := checkValueRole(file, by.Role); err != nil {
		return "", err
	}
	dir, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("env: find the project: %w", err)
	}
	defer s.lockFile(projectID + "\x00" + name)()

	root, err := confine.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("env: open the project folder: %w", err)
	}
	defer root.Close()
	old, info, err := readForWrite(root, name)
	if err != nil {
		return "", err
	}
	next, keys, detail, err := edit(old)
	if err != nil {
		return "", err
	}

	version, err := s.keepVersion(ctx, by, projectID, name, old, keys)
	if err != nil {
		return "", err
	}
	detail["project_id"] = projectID
	err = s.cfg.Audit.Record(ctx, audit.Entry{MemberID: by.MemberID, DeviceID: by.DeviceID, Action: action, Target: name, Detail: detail})
	if err == nil {
		err = s.replaceFile(root, dir, name, old, next, info.Mode())
	}
	if err != nil {
		// The file is as it was, so there is no earlier version of it to keep.
		if _, derr := s.cfg.DB.ExecContext(context.WithoutCancel(ctx), `DELETE FROM env_history WHERE id = ?`, version); derr != nil {
			s.log.Warn("env: the version of a failed change stays in the history", "error_type", fmt.Sprintf("%T", derr))
		}
		return "", err
	}
	// Only now, so that a failed change never costs the oldest version.
	if _, err := s.cfg.DB.ExecContext(context.WithoutCancel(ctx), `DELETE FROM env_history
		WHERE project_id = ?1 AND file_path = ?2 AND id NOT IN (
			SELECT id FROM env_history WHERE project_id = ?1 AND file_path = ?2 ORDER BY rowid DESC LIMIT ?3)`,
		projectID, name, historyKeep); err != nil {
		s.log.Warn("env: old versions not deleted", "error_type", fmt.Sprintf("%T", err))
	}
	if after != nil {
		after()
	}
	return version, nil
}

// keepVersion stores old sealed, with the names of the keys the change is about to touch.
func (s *Service) keepVersion(ctx context.Context, by Caller, projectID, name string, old []byte, keys []string) (string, error) {
	nonce, sealed, err := s.cfg.Vault.Seal(historyPurpose, old)
	if err != nil {
		return "", err
	}
	names, err := json.Marshal(keys)
	if err != nil {
		return "", fmt.Errorf("env: keep a version: %w", err)
	}
	version := s.cfg.IDs.ULID()
	if _, err := s.cfg.DB.ExecContext(ctx, `INSERT INTO env_history
		(id, project_id, file_path, nonce, ciphertext, changed_keys, member_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		version, projectID, name, nonce, sealed, string(names), by.MemberID, s.cfg.Clock.Now().UnixMilli()); err != nil {
		return "", fmt.Errorf("env: keep a version: %w", err)
	}
	return version, nil
}

// readForWrite returns the content of the regular file name and what it is. A link is refused.
func readForWrite(root *confine.Root, name string) ([]byte, iofs.FileInfo, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, nil, errWriteNoFile
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, errWriteDenied
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, errWriteDenied
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, writeMaxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("env: read the file: %w", err)
	}
	if len(data) > writeMaxBytes {
		return nil, nil, errWriteSize
	}
	return data, info, nil
}

// replaceFile writes next to a temporary file in the folder of name, open to the owner only,
// and renames it over name, unless name no longer holds old: then another program changed it,
// and its change stays.
//
// ponytail: a write of another program between that last read and the rename is lost; no file
// system call closes this gap without a lock that the other program takes too.
func (s *Service) replaceFile(root *confine.Root, dir, name string, old, next []byte, mode iofs.FileMode) error {
	tmp := path.Join(path.Dir(name), "."+s.cfg.IDs.ULID()+".tmp")
	f, err := root.Create(tmp, 0o600)
	if err != nil {
		return fmt.Errorf("env: create a temporary file: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = f.Close()
			_ = root.Remove(tmp)
		}
	}()
	// Before the content, so that no value is ever in a file that others can read.
	if err := ownerOnly(f, filepath.Join(dir, filepath.FromSlash(tmp)), mode); err != nil {
		return fmt.Errorf("env: protect the temporary file: %w", err)
	}
	if _, err := f.Write(next); err != nil {
		return fmt.Errorf("env: write the file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("env: write the file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("env: write the file: %w", err)
	}
	now, _, err := readForWrite(root, name)
	if errors.Is(err, errWriteNoFile) || (err == nil && !bytes.Equal(now, old)) {
		return errWriteConflict
	}
	if err != nil {
		return err
	}
	if err := renameOver(func() error { return renameEnv(root, tmp, name) },
		filepath.Join(dir, filepath.FromSlash(name)), mode); err != nil {
		return fmt.Errorf("env: replace the file: %w", err)
	}
	done = true
	s.syncFolder(root, path.Dir(name))
	return nil
}

// syncFolder makes a rename durable where the OS allows it (not on Windows). The file is
// already replaced, so a failure is only logged.
func (s *Service) syncFolder(root *confine.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := root.OpenDir(dir)
	if err == nil {
		err = errors.Join(d.Sync(), d.Close())
	}
	if err != nil {
		s.log.Warn("env: folder not synced after a change", "error_type", fmt.Sprintf("%T", err))
	}
}

// applyToCopies does apply to the file name in the worktree of every active session of the
// project that has it. A copy is never made and never overwritten with the main checkout's
// file. The change of the main checkout has happened, so a failure here is only counted.
func (s *Service) applyToCopies(ctx context.Context, projectID, name string, apply func(*Document) error) {
	dirs, err := s.worktreeDirs(ctx, projectID)
	if err != nil {
		s.log.Warn("env: worktrees not changed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	changed, failed := 0, 0
	for _, dir := range dirs {
		switch did, err := s.applyToCopy(dir, name, apply); {
		case err != nil:
			failed++
		case did:
			changed++
		}
	}
	s.log.Info("env: change applied to worktrees", "changed", changed, "failed", failed)
}

func (s *Service) worktreeDirs(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT workdir FROM sessions
		WHERE project_id = ? AND isolated = 1 AND state NOT IN ('ended', 'failed')`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dirs []string
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, rows.Err()
}

// applyToCopy reports whether the copy of name in dir was changed. A worktree without the
// file, and an unset of a key the copy does not have, change nothing.
func (s *Service) applyToCopy(dir, name string, apply func(*Document) error) (bool, error) {
	defer s.lockFile(dir + "\x00" + name)()
	// The daemon made the worktree as a real folder, so a link in its place is not followed.
	info, err := os.Lstat(dir)
	if errors.Is(err, iofs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("env: the worktree is not a folder")
	}
	root, err := confine.OpenRoot(dir)
	if errors.Is(err, iofs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	old, info, err := readForWrite(root, name)
	if errors.Is(err, errWriteNoFile) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	next, err := editDocument(old, apply)
	if errors.Is(err, errWriteNoKey) {
		return false, nil
	}
	if err != nil || bytes.Equal(old, next) {
		return false, err
	}
	if err := s.replaceFile(root, dir, name, old, next, info.Mode()); err != nil {
		return false, err
	}
	return true, nil
}

// changedKeys names the keys that are added, removed or different between two contents, in
// order. A content that cannot be read counts as having no key, so that it can be restored
// over.
func changedKeys(old, next []byte) []string {
	values := func(data []byte) map[string]string {
		m := map[string]string{}
		if d, err := Parse(data); err == nil {
			for _, e := range d.Entries() {
				if e.Key != "" {
					m[e.Key] = e.Value // the last one counts
				}
			}
		}
		return m
	}
	a, b := values(old), values(next)
	all := maps.Clone(a)
	maps.Copy(all, b)
	keys := []string{}
	for _, k := range slices.Sorted(maps.Keys(all)) {
		va, inA := a[k]
		vb, inB := b[k]
		if inA != inB || va != vb {
			keys = append(keys, k)
		}
	}
	return keys
}
