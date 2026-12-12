package store_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strconv"
	"testing"
	"testing/fstest"
)

// F-05 and SPEC 8.4: migrations are forward-only, run at start, and a copy of the database
// is kept before each of them (name and retention: CONFIG-KEYS, <db>.bak-<schema_version>,
// three kept; the number is the schema version the copy holds).
func TestF05_B_migrationForwardOnlyWithBackupBeforeEach(t *testing.T) {
	t.Run("the copy holds the state from before the migration", func(t *testing.T) {
		path := dbPath(t)
		db := openMigrations(t, path, migrationFS(1))
		mustExec(t, db, `INSERT INTO notes(body) VALUES ('before')`)
		db.Close()

		db = openMigrations(t, path, migrationFS(2))
		if got := schemaVersion(t, db); got != "2" {
			t.Fatalf("schema_version = %q, want 2", got)
		}
		if got := columns(t, db, "notes"); !slices.Equal(got, []string{"id", "body", "c2"}) {
			t.Fatalf("notes columns after migration = %v", got)
		}
		if n := count(t, db, `SELECT count(*) FROM notes WHERE body = 'before'`); n != 1 {
			t.Fatalf("row lost by the migration, %d left", n)
		}

		bak := backups(t, path)
		if !slices.Equal(versionsOf(bak), []int{1}) {
			t.Fatalf("backup files = %v, want exactly <db>.bak-1", versionsOf(bak))
		}
		cp := openCopy(t, bak[1])
		if got := schemaVersion(t, cp); got != "1" {
			t.Errorf("backup schema_version = %q, want 1", got)
		}
		if got := columns(t, cp, "notes"); !slices.Equal(got, []string{"id", "body"}) {
			t.Errorf("backup notes columns = %v, want the pre-migration shape", got)
		}
		if n := count(t, cp, `SELECT count(*) FROM notes WHERE body = 'before'`); n != 1 {
			t.Errorf("backup lost the row written before the migration")
		}
	})

	t.Run("one copy per migration and the three newest are kept", func(t *testing.T) {
		path := dbPath(t)
		openMigrations(t, path, migrationFS(1)).Close()
		// Creating a database is not an upgrade; count copies from the upgrade on.
		for _, p := range backups(t, path) {
			os.Remove(p)
		}

		openMigrations(t, path, migrationFS(5)).Close()
		bak := backups(t, path)
		if !slices.Equal(versionsOf(bak), []int{2, 3, 4}) {
			t.Fatalf("backups after migrating 1 to 5 = %v, want [2 3 4]", versionsOf(bak))
		}
		for v := 2; v <= 4; v++ {
			cp := openCopy(t, bak[v])
			if got := schemaVersion(t, cp); got != strconv.Itoa(v) {
				t.Errorf("bak-%d holds schema_version %q", v, got)
			}
			if got := len(columns(t, cp, "notes")); got != 2+(v-1) {
				t.Errorf("bak-%d notes has %d columns, want %d", v, got, 2+(v-1))
			}
		}

		// Nothing pending: no further copy, nothing rotated out.
		openMigrations(t, path, migrationFS(5)).Close()
		if got := versionsOf(backups(t, path)); !slices.Equal(got, []int{2, 3, 4}) {
			t.Errorf("backups after a start with no pending migration = %v, want [2 3 4]", got)
		}
	})

	t.Run("the copy includes committed content that is still in the WAL", func(t *testing.T) {
		path := dbPath(t)
		first := openMigrations(t, path, migrationFS(1))
		mustExec(t, first, `INSERT INTO notes(body) VALUES ('in the wal')`)
		// first stays open, so the row has not been checkpointed into the main file.
		openMigrations(t, path, migrationFS(2))
		cp := openCopy(t, backups(t, path)[1])
		if n := count(t, cp, `SELECT count(*) FROM notes WHERE body = 'in the wal'`); n != 1 {
			t.Errorf("backup lacks a row that was committed before the migration")
		}
	})

	t.Run("a failing migration leaves its copy and the old schema, and a fixed one then applies", func(t *testing.T) {
		path := dbPath(t)
		db := openMigrations(t, path, migrationFS(1))
		mustExec(t, db, `INSERT INTO notes(body) VALUES ('before')`)
		db.Close()

		broken := migrationFS(1)
		broken["0002_broken.sql"] = &fstest.MapFile{Data: []byte(
			"ALTER TABLE notes ADD COLUMN c2 TEXT;\nINSERT INTO no_such_table VALUES (1);\n")}
		if db, err := tryMigrations(path, broken); err == nil {
			db.Close()
			t.Fatal("a migration with invalid SQL was accepted")
		}
		if _, ok := backups(t, path)[1]; !ok {
			t.Errorf("no copy of the database before the failing migration")
		}
		raw := rawOpen(t, path)
		if got := schemaVersion(t, raw); got != "1" {
			t.Errorf("schema_version after a failed migration = %q, want 1", got)
		}
		if got := columns(t, raw, "notes"); !slices.Equal(got, []string{"id", "body"}) {
			t.Errorf("a failed migration left a partial change: notes columns %v", got)
		}
		raw.Close()

		db = openMigrations(t, path, migrationFS(2))
		if got := schemaVersion(t, db); got != "2" {
			t.Errorf("schema_version after the fixed migration = %q, want 2", got)
		}
	})

	t.Run("a database newer than the program is refused and left alone", func(t *testing.T) {
		path := dbPath(t)
		openMigrations(t, path, migrationFS(3)).Close()
		before := versionsOf(backups(t, path))

		if db, err := tryMigrations(path, migrationFS(1)); err == nil {
			db.Close()
			t.Fatal("a downgrade was accepted: there is no downgrade path")
		}
		raw := rawOpen(t, path)
		if got := schemaVersion(t, raw); got != "3" {
			t.Errorf("schema_version after a refused open = %q, want 3", got)
		}
		if got := columns(t, raw, "notes"); len(got) != 4 {
			t.Errorf("a refused open changed the schema: notes columns %v", got)
		}
		if got := versionsOf(backups(t, path)); !slices.Equal(got, before) {
			t.Errorf("a refused open changed the copies: %v -> %v", before, got)
		}
	})
}

// F-05: a new database gets the whole of SPEC 5.1 in migration 1, and reopening it applies
// nothing, loses nothing and makes no copy.
func TestF05_B_freshCreateAndReopenWalMode0600(t *testing.T) {
	path := dbPath(t)
	db := openAt(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created: %v", err)
	}
	assertOwnerOnly(t, path)
	if got := journalMode(t, db); got != "wal" {
		t.Errorf("journal_mode = %q, want wal", got)
	}
	if got := schemaVersion(t, db); got != "1" {
		t.Errorf("schema_version of a new database = %q, want 1 (one migration holds all of 5.1)", got)
	}

	mustPut(t, db, "members", with(tmpl("members", 1), "role", "owner"))
	assertOwnerOnly(t, path) // now the -wal and -shm files exist too
	db.Close()

	db = openAt(t, path)
	assertOwnerOnly(t, path)
	if got := journalMode(t, db); got != "wal" {
		t.Errorf("journal_mode after reopen = %q, want wal", got)
	}
	if got := schemaVersion(t, db); got != "1" {
		t.Errorf("schema_version after reopen = %q, want 1", got)
	}
	if n := count(t, db, `SELECT count(*) FROM members WHERE id = 'members-1'`); n != 1 {
		t.Errorf("row written before the reopen is gone")
	}
	if got := versionsOf(backups(t, path)); len(got) != 0 {
		t.Errorf("reopening with nothing pending made copies %v", got)
	}
}

// Foreign keys and the WAL are per connection or per file; every connection the pool hands
// out must have them, not just the first.
func TestF05_B_walAndForeignKeysOnEveryPooledConnection(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	var held []*sql.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	for i := 0; i < 4; i++ {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		held = append(held, c)
	}
	for i, c := range held {
		var fk int
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
			t.Errorf("connection %d: foreign_keys = %d, err %v", i, fk, err)
		}
		var jm string
		if err := c.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm); err != nil || jm != "wal" {
			t.Errorf("connection %d: journal_mode = %q, err %v", i, jm, err)
		}
	}
}

func journalMode(t *testing.T, db *sql.DB) string {
	t.Helper()
	var m string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&m); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	return m
}
