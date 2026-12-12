package store_test

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	_ "modernc.org/sqlite"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/store"
)

func dbPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), brand.DatabaseFile)
}

func openAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func openDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := dbPath(t)
	return openAt(t, path), path
}

func tryMigrations(path string, m fs.FS) (*sql.DB, error) { return store.OpenMigrations(path, m) }

func openMigrations(t *testing.T, path string, m fs.FS) *sql.DB {
	t.Helper()
	db, err := tryMigrations(path, m)
	if err != nil {
		t.Fatalf("store.OpenMigrations: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// rawOpen opens the file with the plain driver, bypassing the store, to read what it left.
func rawOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// openCopy reads a backup as a stand-alone file: only the one file is copied, so content
// that lives in a WAL sidecar is not in the copy.
func openCopy(t *testing.T, src string) *sql.DB {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write copy: %v", err)
	}
	return rawOpen(t, dst)
}

// migrationFS has migrations 1..upTo: migration 1 makes meta and notes, migration v adds
// the column c<v> to notes. Migration 1 makes meta because every table, meta included, is
// made by a numbered migration.
func migrationFS(upTo int) fstest.MapFS {
	m := fstest.MapFS{"0001_base.sql": {Data: []byte(
		"CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);\n" +
			"CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);\n")}}
	for v := 2; v <= upTo; v++ {
		m[fmt.Sprintf("%04d_add_c%d.sql", v, v)] = &fstest.MapFile{
			Data: []byte(fmt.Sprintf("ALTER TABLE notes ADD COLUMN c%d TEXT;\n", v))}
	}
	return m
}

func schemaVersion(t *testing.T, db *sql.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v); err != nil {
		t.Fatalf("read meta.schema_version: %v", err)
	}
	return v
}

var bakSuffix = regexp.MustCompile(`^\.bak-(\d+)$`)

// backups lists the <path>.bak-<n> files next to the database, keyed by n.
func backups(t *testing.T, path string) map[int]string {
	t.Helper()
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	out := map[int]string{}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), filepath.Base(path))
		if !ok {
			continue
		}
		if m := bakSuffix.FindStringSubmatch(rest); m != nil {
			n, _ := strconv.Atoi(m[1])
			out[n] = filepath.Join(dir, e.Name())
		}
	}
	return out
}

func versionsOf(m map[int]string) []int {
	out := make([]int, 0, len(m))
	for v := range m {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func columns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, n)
	}
	return out
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// tmpl is a valid minimal row of table. Row n has its own id and its own value in every
// column that is unique; parents are the n=0 rows of members, projects, sessions, devices
// and secrets, which seeded inserts.
func tmpl(table string, n int) map[string]any {
	id := fmt.Sprintf("%s-%d", table, n)
	key := bytes.Repeat([]byte{byte(n)}, 32)
	switch table {
	case "members":
		return map[string]any{"id": id, "display_name": "name", "role": "member", "created_at": 1}
	case "devices":
		return map[string]any{"id": id, "member_id": "members-0", "name": "phone", "platform": "ios",
			"noise_pubkey": key, "sign_pubkey": key, "proof_pubkey": key, "created_at": 1}
	case "invites":
		return map[string]any{"id": id, "token_hash": key, "kind": "member", "expires_at": 1}
	case "projects":
		return map[string]any{"id": id, "slug": fmt.Sprintf("p%d", n), "name": "app",
			"path": fmt.Sprintf("/work/p%d", n), "default_branch": "main", "created_at": 1}
	case "terminals":
		return map[string]any{"id": id, "member_id": "members-0", "kind": "shell", "title": "t",
			"cwd": "/", "cols": 80, "rows": 24, "state": "running", "created_at": 1}
	case "sessions":
		return map[string]any{"id": id, "project_id": "projects-0", "member_id": "members-0", "agent": "a",
			"name": "n", "state": "working", "workdir": "/", "isolated": 1, "created_at": 1, "updated_at": 1}
	case "approvals":
		return map[string]any{"id": id, "session_id": "sessions-0", "seq": 1, "tool_name": "t",
			"tool_input": "{}", "state": "pending", "created_at": 1}
	case "landings":
		return map[string]any{"id": id, "project_id": "projects-0", "session_id": "sessions-0",
			"mode": "queue", "state": "queued", "created_at": 1, "updated_at": 1}
	case "action_runs":
		return map[string]any{"id": id, "project_id": "projects-0", "action_id": "a", "member_id": "members-0",
			"workdir": "/", "state": "running", "started_at": 1}
	case "services":
		return map[string]any{"id": id, "project_id": "projects-0", "action_id": fmt.Sprintf("a%d", n),
			"workdir": "/", "state": "running"}
	case "secrets":
		return map[string]any{"id": id, "scope": "server", "scope_id": "x", "key": fmt.Sprintf("k%d", n),
			"nonce": key, "ciphertext": key, "created_at": 1, "updated_at": 1}
	case "env_history":
		return map[string]any{"id": id, "project_id": "projects-0", "file_path": ".env", "nonce": key,
			"ciphertext": key, "changed_keys": "[]", "member_id": "members-0", "created_at": 1}
	case "integration_state":
		return map[string]any{"integration_id": fmt.Sprintf("i%d", n), "scope": "server", "scope_id": "x",
			"status": "missing", "checked_at": 1}
	case "db_connections":
		return map[string]any{"id": id, "project_id": "projects-0", "name": fmt.Sprintf("n%d", n),
			"engine": "postgres", "kind": "local", "created_at": 1}
	}
	panic("no template for " + table)
}

// with returns a copy of row with the given column, value pairs replaced.
func with(row map[string]any, kv ...any) map[string]any {
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func put(db *sql.DB, table string, row map[string]any) error {
	cols := make([]string, 0, len(row))
	for c := range row {
		cols = append(cols, c)
	}
	sort.Strings(cols)
	args := make([]any, len(cols))
	for i, c := range cols {
		args[i] = row[c]
		cols[i] = `"` + c + `"`
	}
	q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ") + ")"
	_, err := db.Exec(q, args...)
	return err
}

func mustPut(t *testing.T, db *sql.DB, table string, row map[string]any) {
	t.Helper()
	if err := put(db, table, row); err != nil {
		t.Fatalf("insert into %s: %v", table, err)
	}
}

// mustNotPut fails the test when the insert is accepted.
func mustNotPut(t *testing.T, db *sql.DB, what, table string, row map[string]any) {
	t.Helper()
	if err := put(db, table, row); err == nil {
		t.Errorf("%s: insert into %s was accepted", what, table)
	}
}

// seeded opens a fresh database holding the n=0 parent rows other tables point at.
func seeded(t *testing.T) *sql.DB {
	t.Helper()
	db, _ := openDB(t)
	for _, table := range []string{"members", "projects", "terminals", "sessions", "devices", "secrets"} {
		mustPut(t, db, table, tmpl(table, 0))
	}
	return db
}
