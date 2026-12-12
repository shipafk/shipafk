package store_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// F-06 and SPEC 5.1: a Noise key belongs to one device for ever (revoked devices keep it
// reserved), it is exactly 32 bytes, and an active server has one owner.
func TestF06_B_devicesNoisePubkeyUniqueAndOneOwnerIndex(t *testing.T) {
	t.Run("noise_pubkey is unique and 32 bytes", func(t *testing.T) {
		db := seeded(t)
		mustPut(t, db, "devices", tmpl("devices", 1))
		mustNotPut(t, db, "same noise key on a second device", "devices",
			with(tmpl("devices", 2), "noise_pubkey", bytes.Repeat([]byte{1}, 32)))
		mustNotPut(t, db, "31-byte noise key", "devices", with(tmpl("devices", 3), "noise_pubkey", bytes.Repeat([]byte{3}, 31)))
		mustNotPut(t, db, "33-byte noise key", "devices", with(tmpl("devices", 4), "noise_pubkey", bytes.Repeat([]byte{4}, 33)))
		mustNotPut(t, db, "platform outside ios, android, macos", "devices", with(tmpl("devices", 5), "platform", "windows"))
		mustNotPut(t, db, "device of an unknown member", "devices", with(tmpl("devices", 6), "member_id", "nobody"))
		mustPut(t, db, "devices", tmpl("devices", 7))

		mustExec(t, db, `UPDATE devices SET revoked_at = 5 WHERE id = 'devices-1'`)
		mustNotPut(t, db, "noise key of a revoked device", "devices",
			with(tmpl("devices", 8), "noise_pubkey", bytes.Repeat([]byte{1}, 32)))
	})

	t.Run("one active owner", func(t *testing.T) {
		db, _ := openDB(t)
		owner := func(n int) map[string]any { return with(tmpl("members", n), "role", "owner") }
		mustPut(t, db, "members", owner(1))
		mustNotPut(t, db, "second active owner", "members", owner(2))
		for i, role := range []string{"admin", "member", "viewer", "member"} {
			mustPut(t, db, "members", with(tmpl("members", 10+i), "role", role))
		}
		if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'one_owner'`); n != 1 {
			t.Errorf("index one_owner is missing")
		}

		mustExec(t, db, `UPDATE members SET removed_at = 5 WHERE id = 'members-1'`)
		mustPut(t, db, "members", owner(3)) // the removed owner does not count
		mustNotPut(t, db, "second active owner after a removal", "members", owner(4))
	})

	t.Run("member columns", func(t *testing.T) {
		db, _ := openDB(t)
		mustNotPut(t, db, "role root", "members", with(tmpl("members", 1), "role", "root"))
		mustNotPut(t, db, "empty display name", "members", with(tmpl("members", 2), "display_name", ""))
		mustNotPut(t, db, "65-character display name", "members", with(tmpl("members", 3), "display_name", strings.Repeat("x", 65)))
		mustPut(t, db, "members", with(tmpl("members", 4), "display_name", "x"))
		mustPut(t, db, "members", with(tmpl("members", 5), "display_name", strings.Repeat("x", 64)))
	})
}

// F-06: project_access rows must point at a real project and a real member, and the pair is
// the key. The database holds only the member, the project and the access rows, so a
// refused delete is the access foreign key and nothing else.
func TestF06_B_projectAccessForeignKey(t *testing.T) {
	db, _ := openDB(t)
	mustPut(t, db, "members", tmpl("members", 0))
	mustPut(t, db, "projects", tmpl("projects", 0))
	access := func(project, member string) error {
		return put(db, "project_access", map[string]any{"project_id": project, "member_id": member})
	}
	if err := access("projects-0", "members-0"); err != nil {
		t.Fatalf("valid access row: %v", err)
	}
	if err := access("projects-0", "members-0"); err == nil {
		t.Errorf("the same (project, member) pair was accepted twice")
	}
	if err := access("no-such-project", "members-0"); err == nil {
		t.Errorf("access row for an unknown project was accepted")
	}
	if err := access("projects-0", "no-such-member"); err == nil {
		t.Errorf("access row for an unknown member was accepted")
	}
	if _, err := db.Exec(`DELETE FROM members WHERE id = 'members-0'`); err == nil {
		t.Errorf("a member that still has access rows was deleted")
	}
	if _, err := db.Exec(`DELETE FROM projects WHERE id = 'projects-0'`); err == nil {
		t.Errorf("a project that still has access rows was deleted")
	}
	mustExec(t, db, `DELETE FROM project_access`)
	mustExec(t, db, `DELETE FROM projects WHERE id = 'projects-0'`)
	mustExec(t, db, `DELETE FROM members WHERE id = 'members-0'`)
}

// F-10 and SPEC 5.1: slug and path are unique over all projects, archived ones included, so
// archiving never frees a slug or a path for reuse.
func TestF10_B_projectSlugAndPathUniqueIncludingArchived(t *testing.T) {
	db, _ := openDB(t)
	first := with(tmpl("projects", 1), "slug", "app", "path", "/work/app")
	mustPut(t, db, "projects", first)
	mustNotPut(t, db, "same slug", "projects", with(tmpl("projects", 2), "slug", "app"))
	mustNotPut(t, db, "same path", "projects", with(tmpl("projects", 3), "path", "/work/app"))

	mustExec(t, db, `UPDATE projects SET archived_at = 99 WHERE id = 'projects-1'`)
	mustNotPut(t, db, "slug of an archived project", "projects", with(tmpl("projects", 4), "slug", "app"))
	mustNotPut(t, db, "path of an archived project", "projects", with(tmpl("projects", 5), "path", "/work/app"))
	mustPut(t, db, "projects", with(tmpl("projects", 6), "slug", "app2", "path", "/work/app2"))

	mustNotPut(t, db, "upper-case first character", "projects", with(tmpl("projects", 7), "slug", "Abc"))
	mustNotPut(t, db, "slug starting with a dash", "projects", with(tmpl("projects", 8), "slug", "-abc"))
	mustNotPut(t, db, "empty slug", "projects", with(tmpl("projects", 9), "slug", ""))
	mustNotPut(t, db, "41-character slug", "projects", with(tmpl("projects", 10), "slug", strings.Repeat("a", 41)))
	mustPut(t, db, "projects", with(tmpl("projects", 11), "slug", strings.Repeat("a", 40)))
	mustPut(t, db, "projects", with(tmpl("projects", 12), "slug", "9lives"))
}

// F-06: an invite stores the SHA-256 of its token and nothing else of it; no column in the
// database could hold the token itself.
func TestF06_B_inviteTableTokenHashColumnOnly(t *testing.T) {
	db := seeded(t)
	var tokenish []string
	for _, table := range specTables() {
		for _, c := range columns(t, db, table) {
			if strings.Contains(c, "token") {
				tokenish = append(tokenish, table+"."+c)
			}
		}
	}
	// tool_input is not a token; the only token-named column in the model is the hash.
	if len(tokenish) != 1 || tokenish[0] != "invites.token_hash" {
		t.Errorf("columns named after a token = %v, want only invites.token_hash", tokenish)
	}

	mustPut(t, db, "invites", tmpl("invites", 1))
	mustNotPut(t, db, "same token hash", "invites", with(tmpl("invites", 2), "token_hash", bytes.Repeat([]byte{1}, 32)))
	mustNotPut(t, db, "no token hash", "invites", map[string]any{"id": "x", "kind": "member", "expires_at": 1})
	mustNotPut(t, db, "kind outside owner, member, device", "invites", with(tmpl("invites", 3), "kind", "admin"))
	mustNotPut(t, db, "role owner on an invite", "invites", with(tmpl("invites", 4), "role", "owner"))
	for i, role := range []string{"admin", "member", "viewer"} {
		mustPut(t, db, "invites", with(tmpl("invites", 10+i), "role", role))
	}
	mustNotPut(t, db, "invite for an unknown member", "invites", with(tmpl("invites", 5), "member_id", "nobody"))
	mustNotPut(t, db, "invite created by an unknown member", "invites", with(tmpl("invites", 6), "created_by", "nobody"))
	mustPut(t, db, "invites", with(tmpl("invites", 7), "kind", "device", "member_id", "members-0", "created_by", "members-0"))
}

// One session may run in the main checkout of a project at a time; ended and failed ones
// do not count, isolated ones are not limited.
func TestF05_B_oneInplaceSessionPerProject(t *testing.T) {
	db := seeded(t)
	mustPut(t, db, "projects", tmpl("projects", 1))
	inplace := func(n int, project, state string) map[string]any {
		return with(tmpl("sessions", n), "project_id", project, "isolated", 0, "state", state)
	}
	mustPut(t, db, "sessions", inplace(1, "projects-0", "working"))
	mustNotPut(t, db, "second in-place session on the project", "sessions", inplace(2, "projects-0", "starting"))
	mustPut(t, db, "sessions", with(tmpl("sessions", 3), "isolated", 1))
	mustPut(t, db, "sessions", with(tmpl("sessions", 4), "isolated", 1))
	mustPut(t, db, "sessions", inplace(5, "projects-1", "working"))

	mustExec(t, db, `UPDATE sessions SET state = 'ended' WHERE id = 'sessions-1'`)
	mustPut(t, db, "sessions", inplace(6, "projects-0", "parked"))
	mustNotPut(t, db, "in-place session beside a parked one", "sessions", inplace(7, "projects-0", "working"))
	mustExec(t, db, `UPDATE sessions SET state = 'failed' WHERE id = 'sessions-6'`)
	mustPut(t, db, "sessions", inplace(8, "projects-0", "awaiting_input"))

	if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'one_inplace_session'`); n != 1 {
		t.Errorf("index one_inplace_session is missing")
	}
}

type enum struct {
	table, col string
	good       []string
	bad        string
}

// Every CHECK (x IN (...)) of SPEC 5.1: each listed value is accepted and a value outside
// the list is refused. The accepted rows also prove the template row is valid, so a refusal
// is the CHECK and not another column.
func TestF05_B_checkConstraintsRejectValuesOutsideTheEnums(t *testing.T) {
	cases := []enum{
		{"members", "role", []string{"admin", "member", "viewer"}, "root"},
		{"devices", "platform", []string{"ios", "android", "macos"}, "windows"},
		{"invites", "kind", []string{"owner", "member", "device"}, "guest"},
		{"invites", "role", []string{"admin", "member", "viewer"}, "owner"},
		{"projects", "landing", []string{"queue", "pr"}, "merge"},
		{"terminals", "kind", []string{"shell", "agent", "login", "action", "service"}, "other"},
		{"terminals", "state", []string{"running", "exited"}, "paused"},
		{"sessions", "state", []string{"starting", "working", "awaiting_approval", "awaiting_input", "parked", "ended", "failed"}, "idle"},
		{"approvals", "state", []string{"pending", "allowed", "denied", "deferred", "expired"}, "maybe"},
		{"landings", "mode", []string{"queue", "pr"}, "merge"},
		{"landings", "state", []string{"queued", "rebasing", "conflict", "resolving", "awaiting_review", "checking",
			"checks_failed", "pushing", "pr_open", "landed", "cancelled", "needs_attention"}, "done"},
		{"action_runs", "state", []string{"running", "succeeded", "failed", "cancelled"}, "queued"},
		{"services", "state", []string{"running", "stopped", "crashed"}, "starting"},
		{"secrets", "scope", []string{"server", "member", "project"}, "global"},
		{"integration_state", "scope", []string{"server", "member"}, "project"},
		{"integration_state", "status", []string{"missing", "installed", "connected", "error"}, "unknown"},
		{"db_connections", "engine", []string{"postgres", "mysql"}, "sqlite"},
		{"db_connections", "kind", []string{"local", "remote"}, "cloud"},
	}
	db := seeded(t)
	n := 0
	for _, c := range cases {
		for _, g := range c.good {
			n++
			if err := put(db, c.table, with(tmpl(c.table, n), c.col, g)); err != nil {
				t.Errorf("%s.%s = %q was refused: %v", c.table, c.col, g, err)
			}
		}
		n++
		mustNotPut(t, db, fmt.Sprintf("%s.%s = %q", c.table, c.col, c.bad), c.table, with(tmpl(c.table, n), c.col, c.bad))
	}
}

// Every DEFAULT of SPEC 5.1, read back from rows that leave the column out.
func TestF05_B_defaultsMatchSpec(t *testing.T) {
	db := seeded(t)
	for i, c := range []struct{ table, col, want string }{
		{"devices", "notify", "{}"},
		{"invites", "project_ids", "[]"},
		{"invites", "failed", "0"},
		{"projects", "adopted", "0"},
		{"projects", "landing", "queue"},
		{"sessions", "last_seq", "0"},
		{"approvals", "suggestions", "[]"},
		{"landings", "attempts", "0"},
		{"landings", "detail", "{}"},
		{"services", "restarts", "0"},
		{"db_connections", "read_only", "1"},
	} {
		row := tmpl(c.table, 100+i)
		mustPut(t, db, c.table, row)
		var got string
		q := fmt.Sprintf(`SELECT CAST("%s" AS TEXT) FROM %s WHERE id = ?`, c.col, c.table)
		if err := db.QueryRow(q, row["id"]).Scan(&got); err != nil {
			t.Errorf("%s.%s: %v", c.table, c.col, err)
		} else if got != c.want {
			t.Errorf("%s.%s defaults to %q, want %q", c.table, c.col, got, c.want)
		}
	}

	mustExec(t, db, `INSERT INTO audit_log(ts, action) VALUES (1, 'a')`)
	var detail string
	if err := db.QueryRow(`SELECT detail FROM audit_log`).Scan(&detail); err != nil || detail != "{}" {
		t.Errorf("audit_log.detail defaults to %q (err %v), want {}", detail, err)
	}
}

// The UNIQUE constraints and composite keys of SPEC 5.1 that no other test covers.
func TestF05_B_uniqueConstraintsAndKeys(t *testing.T) {
	db := seeded(t)
	mustPut(t, db, "projects", tmpl("projects", 1))

	mustPut(t, db, "services", tmpl("services", 1))
	mustNotPut(t, db, "second service for one (project, action, workdir)", "services", with(tmpl("services", 1), "id", "other"))
	mustPut(t, db, "services", with(tmpl("services", 1), "id", "other2", "workdir", "/elsewhere"))

	mustPut(t, db, "secrets", tmpl("secrets", 1))
	mustNotPut(t, db, "second secret for one (scope, scope_id, key)", "secrets", with(tmpl("secrets", 1), "id", "other"))
	mustPut(t, db, "secrets", with(tmpl("secrets", 1), "id", "other2", "scope", "member"))
	mustNotPut(t, db, "secret without a nonce", "secrets", map[string]any{"id": "s9", "scope": "server", "scope_id": "x",
		"key": "k9", "ciphertext": []byte{1}, "created_at": 1, "updated_at": 1})

	mustPut(t, db, "db_connections", tmpl("db_connections", 1))
	mustNotPut(t, db, "second connection named alike in a project", "db_connections", with(tmpl("db_connections", 1), "id", "other"))
	mustPut(t, db, "db_connections", with(tmpl("db_connections", 1), "id", "other2", "project_id", "projects-1"))
	mustNotPut(t, db, "connection with an unknown secret", "db_connections", with(tmpl("db_connections", 2), "secret_id", "nope"))
	mustPut(t, db, "db_connections", with(tmpl("db_connections", 3), "secret_id", "secrets-0"))

	mustPut(t, db, "integration_state", tmpl("integration_state", 1))
	mustNotPut(t, db, "second state for one (integration, scope, scope_id)", "integration_state", tmpl("integration_state", 1))
	mustPut(t, db, "integration_state", with(tmpl("integration_state", 1), "scope", "member"))

	mustPut(t, db, "env_history", tmpl("env_history", 1))
	mustNotPut(t, db, "env history for an unknown member", "env_history", with(tmpl("env_history", 2), "member_id", "nobody"))
}

// session_events and approvals go with their session; every other child blocks its deletion.
func TestF05_B_sessionDeleteCascadesToEventsAndApprovalsOnly(t *testing.T) {
	db := seeded(t)
	event := func(seq int) error {
		return put(db, "session_events", map[string]any{"session_id": "sessions-0", "seq": seq, "ts": 1, "kind": "k", "payload": "{}"})
	}
	if err := event(1); err != nil {
		t.Fatalf("event 1: %v", err)
	}
	if err := event(2); err != nil {
		t.Fatalf("event 2: %v", err)
	}
	if err := event(1); err == nil {
		t.Errorf("duplicate (session_id, seq) was accepted")
	}
	if err := put(db, "session_events", map[string]any{"session_id": "nobody", "seq": 1, "ts": 1, "kind": "k", "payload": "{}"}); err == nil {
		t.Errorf("event of an unknown session was accepted")
	}
	mustPut(t, db, "approvals", with(tmpl("approvals", 1), "decided_by", "devices-0", "state", "allowed"))
	mustNotPut(t, db, "approval decided by an unknown device", "approvals", with(tmpl("approvals", 2), "decided_by", "nobody"))
	mustPut(t, db, "landings", tmpl("landings", 1))

	if _, err := db.Exec(`DELETE FROM sessions WHERE id = 'sessions-0'`); err == nil {
		t.Errorf("a session with a landing was deleted")
	}
	mustExec(t, db, `DELETE FROM landings`)
	mustExec(t, db, `DELETE FROM sessions WHERE id = 'sessions-0'`)
	for _, table := range []string{"session_events", "approvals"} {
		if n := count(t, db, `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%s kept %d rows of a deleted session", table, n)
		}
	}
}

// audit_log ids come from AUTOINCREMENT: an id is never handed out twice, even after the
// newest row is deleted.
func TestF05_B_auditLogIDsAreNeverReused(t *testing.T) {
	db, _ := openDB(t)
	last := func() int64 {
		res, err := db.Exec(`INSERT INTO audit_log(ts, action, target) VALUES (1, 'action.run', 'x')`)
		if err != nil {
			t.Fatalf("insert audit row: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	a, b := last(), last()
	mustExec(t, db, `DELETE FROM audit_log WHERE id = ?`, b)
	c := last()
	if b != a+1 || c != b+1 {
		t.Errorf("audit ids %d, %d, %d: want strictly increasing with no reuse", a, b, c)
	}
}
