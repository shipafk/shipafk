// Package store opens the daemon database (SPEC 5.1) and brings its schema up to date.
//
//   - Open opens or creates the SQLite file with the pure-Go modernc.org/sqlite driver:
//     file mode 0600 (the WAL and shared-memory files inherit it), WAL journal, foreign
//     keys on for every pooled connection.
//   - Migrations are numbered SQL files ("0001_name.sql"), applied in numeric order of
//     their leading integer, each exactly once and in one transaction. Migration 1
//     (embedded from migrations/) creates every table of SPEC 5.1, so no later slice edits
//     this package: feature packages run their own SQL on the *sql.DB they are given.
//   - meta.schema_version holds the number of the last applied migration. Migrations are
//     forward only: a database newer than the newest known migration is refused untouched.
//   - Before each pending migration of an existing database, a standalone copy of it
//     (committed WAL content included) is written to <path>.bak-<schema_version before>;
//     only the three newest copies are kept (SPEC 8.4).
package store

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver; pure Go, no cgo
)

const keepBackups = 3

//go:embed migrations/*.sql
var embedded embed.FS

type migration struct {
	version int
	name    string
}

// Open opens (creating when missing) the database at path and applies the embedded migrations.
func Open(path string) (*sql.DB, error) {
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return nil, err
	}
	return OpenMigrations(path, sub)
}

// OpenMigrations is Open with the migration files read from the root of migrations; it
// exists so the migration machinery can be exercised with more than one migration.
func OpenMigrations(path string, migrations fs.FS) (*sql.DB, error) {
	list, err := listMigrations(migrations)
	if err != nil {
		return nil, err
	}
	// Create the file ourselves so it is 0600 from the first byte; SQLite gives its WAL
	// and shared-memory files the mode of the main file.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: create database: %w", err)
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("store: restrict database mode: %w", err)
	}

	db, err := sql.Open("sqlite", path+"?_busy_timeout=5000&_foreign_keys=1&_journal_mode=WAL")
	if err != nil {
		return nil, fmt.Errorf("store: open database: %w", err)
	}
	if err := migrate(db, path, migrations, list); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func listMigrations(fsys fs.FS) ([]migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	var list []migration
	for _, name := range files {
		num, _, ok := strings.Cut(name, "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || v < 1 {
			return nil, fmt.Errorf("store: migration file %q does not start with a number and an underscore", name)
		}
		list = append(list, migration{v, name})
	}
	slices.SortFunc(list, func(a, b migration) int { return a.version - b.version })
	for i := 1; i < len(list); i++ {
		if list[i].version == list[i-1].version {
			return nil, fmt.Errorf("store: two migrations are numbered %d", list[i].version)
		}
	}
	return list, nil
}

func migrate(db *sql.DB, path string, fsys fs.FS, list []migration) error {
	current, err := schemaVersion(db)
	if err != nil {
		return err
	}
	if len(list) > 0 && current > list[len(list)-1].version {
		return fmt.Errorf("store: database schema version %d is newer than this program knows (%d); migrations are forward only",
			current, list[len(list)-1].version)
	}
	pending := list[pendingFrom(list, current):]
	if len(pending) == 0 {
		return nil
	}
	existing := current > 0 // a new database holds nothing worth copying
	for _, m := range pending {
		if existing {
			if err := backup(db, path, current); err != nil {
				return err
			}
		}
		body, err := fs.ReadFile(fsys, m.name)
		if err != nil {
			return err
		}
		if err := apply(db, m.version, string(body)); err != nil {
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		current = m.version
	}
	return nil
}

// pendingFrom is the index of the first migration newer than current.
func pendingFrom(list []migration, current int) int {
	i, _ := slices.BinarySearchFunc(list, current+1, func(m migration, v int) int { return m.version - v })
	return i
}

// schemaVersion is meta.schema_version, or 0 for a database without a meta table.
func schemaVersion(db *sql.DB) (int, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: read schema: %w", err)
	}
	if n == 0 {
		return 0, nil
	}
	var v string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: read schema version: %w", err)
	}
	cur, err := strconv.Atoi(v)
	if err != nil || cur < 0 {
		return 0, fmt.Errorf("store: meta.schema_version %q is not a version number", v)
	}
	return cur, nil
}

func apply(db *sql.DB, version int, body string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(body); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, strconv.Itoa(version)); err != nil {
		return err
	}
	return tx.Commit()
}

var backupName = regexp.MustCompile(`\.bak-(\d+)$`)

// backup writes <path>.bak-<version> with VACUUM INTO (a consistent, WAL-inclusive copy),
// owner-only from the start, then drops all but the newest keepBackups copies.
func backup(db *sql.DB, path string, version int) error {
	dst := path + ".bak-" + strconv.Itoa(version)
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: replace backup: %w", err)
	}
	// VACUUM INTO accepts an existing file only when it is empty.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("store: create backup: %w", err)
	}
	f.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, dst); err != nil {
		os.Remove(dst)
		return fmt.Errorf("store: back up before migrating: %w", err)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("store: list backups: %w", err)
	}
	prefix := filepath.Base(path)
	found := map[int]string{}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		if m := backupName.FindStringSubmatch(rest); m != nil && m[0] == rest {
			n, _ := strconv.Atoi(m[1])
			found[n] = e.Name()
		}
	}
	versions := make([]int, 0, len(found))
	for n := range found {
		versions = append(versions, n)
	}
	slices.Sort(versions)
	for len(versions) > keepBackups {
		if err := os.Remove(filepath.Join(filepath.Dir(path), found[versions[0]])); err != nil {
			return fmt.Errorf("store: drop old backup: %w", err)
		}
		versions = versions[1:]
	}
	return nil
}
