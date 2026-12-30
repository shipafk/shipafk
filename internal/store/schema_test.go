package store_test

import (
	"database/sql"
	"slices"
	"sort"
	"strings"
	"testing"
)

// SPEC 5.1, column by column: "name TYPE" plus "pk" for a primary-key column or "nn" for a
// column declared NOT NULL (the NOT NULL of a primary-key column is not checked).
var specColumns = map[string]string{
	"meta":    "key TEXT pk;value TEXT nn",
	"members": "id TEXT pk;display_name TEXT nn;role TEXT nn;git_name TEXT;git_email TEXT;created_at INTEGER nn;removed_at INTEGER",
	"devices": "id TEXT pk;member_id TEXT nn;name TEXT nn;platform TEXT nn;noise_pubkey BLOB nn;sign_pubkey BLOB nn;" +
		"proof_pubkey BLOB nn;push_reg_id TEXT;notify TEXT nn;app_version TEXT;created_at INTEGER nn;last_seen_at INTEGER;revoked_at INTEGER",
	"invites": "id TEXT pk;token_hash BLOB nn;kind TEXT nn;role TEXT;member_id TEXT;project_ids TEXT nn;created_by TEXT;" +
		"failed INTEGER nn;expires_at INTEGER nn;used_at INTEGER",
	"projects": "id TEXT pk;slug TEXT nn;name TEXT nn;path TEXT nn;adopted INTEGER nn;default_branch TEXT nn;remote_url TEXT;" +
		"landing TEXT nn;created_at INTEGER nn;archived_at INTEGER",
	"project_access": "project_id TEXT pk;member_id TEXT pk",
	"terminals": "id TEXT pk;member_id TEXT nn;project_id TEXT;kind TEXT nn;title TEXT nn;shell TEXT;cwd TEXT nn;" +
		"cols INTEGER nn;rows INTEGER nn;pid INTEGER;state TEXT nn;exit_code INTEGER;created_at INTEGER nn;exited_at INTEGER",
	"sessions": "id TEXT pk;project_id TEXT nn;member_id TEXT nn;agent TEXT nn;name TEXT nn;state TEXT nn;workdir TEXT nn;" +
		"isolated INTEGER nn;branch TEXT;base_branch TEXT;base_commit TEXT;permission_mode TEXT;model TEXT;terminal_id TEXT;" +
		"last_seq INTEGER nn;created_at INTEGER nn;updated_at INTEGER nn;ended_at INTEGER;end_reason TEXT;effort TEXT;forked_from TEXT;next_settings TEXT",
	"session_events": "session_id TEXT pk;seq INTEGER pk;ts INTEGER nn;kind TEXT nn;payload TEXT nn",
	"approvals": "id TEXT pk;session_id TEXT nn;seq INTEGER nn;tool_name TEXT nn;tool_input TEXT nn;suggestions TEXT nn;" +
		"state TEXT nn;decision TEXT;decided_by TEXT;created_at INTEGER nn;decided_at INTEGER",
	"landings": "id TEXT pk;project_id TEXT nn;session_id TEXT nn;mode TEXT nn;state TEXT nn;position INTEGER;pr_number INTEGER;" +
		"attempts INTEGER nn;detail TEXT nn;created_at INTEGER nn;updated_at INTEGER nn",
	"action_runs": "id TEXT pk;project_id TEXT nn;action_id TEXT nn;member_id TEXT nn;environment TEXT;workdir TEXT nn;commit_sha TEXT;" +
		"state TEXT nn;exit_code INTEGER;terminal_id TEXT;started_at INTEGER nn;finished_at INTEGER",
	"services": "id TEXT pk;project_id TEXT nn;action_id TEXT nn;workdir TEXT nn;state TEXT nn;port INTEGER;restarts INTEGER nn;" +
		"terminal_id TEXT;started_at INTEGER;stopped_at INTEGER",
	"secrets": "id TEXT pk;scope TEXT nn;scope_id TEXT nn;key TEXT nn;nonce BLOB nn;ciphertext BLOB nn;created_at INTEGER nn;updated_at INTEGER nn",
	"env_history": "id TEXT pk;project_id TEXT nn;file_path TEXT nn;nonce BLOB nn;ciphertext BLOB nn;changed_keys TEXT nn;" +
		"member_id TEXT nn;created_at INTEGER nn",
	"integration_state": "integration_id TEXT pk;scope TEXT pk;scope_id TEXT pk;installed_ver TEXT;status TEXT nn;identity TEXT;" +
		"detail TEXT;checked_at INTEGER nn",
	"db_connections": "id TEXT pk;project_id TEXT nn;name TEXT nn;engine TEXT nn;kind TEXT nn;host TEXT;port INTEGER;database TEXT;" +
		"username TEXT;secret_id TEXT;ssl_mode TEXT;read_only INTEGER nn;container TEXT;image TEXT;created_at INTEGER nn",
	"audit_log": "id INTEGER pk;ts INTEGER nn;member_id TEXT;device_id TEXT;action TEXT nn;target TEXT;detail TEXT nn",
}

// The REFERENCES clauses of SPEC 5.1 as "from>table.to"; only the two ON DELETE CASCADE
// clauses carry a suffix, every other one is the default NO ACTION.
var specForeignKeys = map[string]string{
	"devices":        "member_id>members.id",
	"invites":        "member_id>members.id;created_by>members.id",
	"project_access": "project_id>projects.id;member_id>members.id",
	"terminals":      "member_id>members.id;project_id>projects.id",
	"sessions":       "project_id>projects.id;member_id>members.id;terminal_id>terminals.id",
	"session_events": "session_id>sessions.id!CASCADE",
	"approvals":      "session_id>sessions.id!CASCADE;decided_by>devices.id",
	"landings":       "project_id>projects.id;session_id>sessions.id",
	"action_runs":    "project_id>projects.id;member_id>members.id;terminal_id>terminals.id",
	"services":       "project_id>projects.id;terminal_id>terminals.id",
	"env_history":    "project_id>projects.id;member_id>members.id",
	"db_connections": "project_id>projects.id;secret_id>secrets.id",
}

func specTables() []string {
	out := make([]string, 0, len(specColumns))
	for t := range specColumns {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func queryStrings(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s)
	}
	return out
}

func split(s string) []string {
	if s == "" {
		return nil
	}
	out := strings.Split(s, ";")
	sort.Strings(out)
	return out
}

// F-05 and F-06 (SPEC 5.1): migration 1 creates exactly the tables of the data model, and
// every table has the columns, types and primary keys the spec lists, no more and no fewer.
func TestF05_B_schemaHasEverySpecTableAndColumn(t *testing.T) {
	db, _ := openDB(t)

	got := queryStrings(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if want := specTables(); !slices.Equal(got, want) {
		t.Fatalf("tables = %v\nwant    %v", got, want)
	}
	for _, table := range specTables() {
		actual := queryStrings(t, db, `SELECT name || ' ' || upper(type) ||
			CASE WHEN pk > 0 THEN ' pk' WHEN "notnull" = 1 THEN ' nn' ELSE '' END
			FROM pragma_table_info(?)`, table)
		sort.Strings(actual)
		if want := split(specColumns[table]); !slices.Equal(actual, want) {
			t.Errorf("table %s columns\n got  %v\n want %v", table, actual, want)
		}
	}
	// session_events is WITHOUT ROWID in the spec.
	if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE name = 'session_events' AND upper(sql) LIKE '%WITHOUT ROWID%'`); n != 1 {
		t.Errorf("session_events is not WITHOUT ROWID")
	}
}

// Every REFERENCES clause of SPEC 5.1 is there, with ON DELETE CASCADE only on the two that
// the spec gives it.
func TestF05_B_foreignKeysMatchSpec(t *testing.T) {
	db, _ := openDB(t)
	for _, table := range specTables() {
		actual := queryStrings(t, db, `SELECT "from" || '>' || "table" || '.' || "to" ||
			CASE WHEN upper(on_delete) = 'NO ACTION' THEN '' ELSE '!' || upper(on_delete) END
			FROM pragma_foreign_key_list(?)`, table)
		sort.Strings(actual)
		if want := split(specForeignKeys[table]); !slices.Equal(actual, want) {
			t.Errorf("table %s foreign keys\n got  %v\n want %v", table, actual, want)
		}
	}
}

// Both partial unique indexes of SPEC 5.1 exist under their spec names.
func TestF05_B_namedIndexesExist(t *testing.T) {
	db, _ := openDB(t)
	for name, table := range map[string]string{"one_owner": "members", "one_inplace_session": "sessions"} {
		if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ? AND tbl_name = ?`, name, table); n != 1 {
			t.Errorf("index %s on %s is missing", name, table)
		}
	}
}

// A new database holds no rows beyond the meta keys of the spec: no default owner, device,
// invite, secret or key is shipped in the migration.
func TestF05_B_freshDatabaseHoldsNoRowsBesidesMeta(t *testing.T) {
	db, _ := openDB(t)
	for _, table := range specTables() {
		if table == "meta" {
			continue
		}
		if n := count(t, db, `SELECT count(*) FROM "`+table+`"`); n != 0 {
			t.Errorf("table %s has %d rows in a new database", table, n)
		}
	}
	allowed := []string{"created_at", "schema_version", "server_id", "server_name"}
	for _, k := range queryStrings(t, db, `SELECT key FROM meta`) {
		if !slices.Contains(allowed, k) {
			t.Errorf("meta holds the key %q, which SPEC 5.1 does not list", k)
		}
	}
}
