package db

// F-26, the methods as the router serves them: the write unlock, the roles and the switches.
// The database server is the fake of engine_test.go.

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/preview"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/vault"
)

const m26s9Delete = "delete from users"

type m26s9Caller struct {
	member, device string
	role           rpc.Role
}

func (m26s9Caller) Pairing() bool                { return false }
func (c m26s9Caller) Role() rpc.Role             { return c.role }
func (m26s9Caller) Revoked() bool                { return false }
func (c m26s9Caller) MemberID() string           { return c.member }
func (c m26s9Caller) DeviceID() string           { return c.device }
func (m26s9Caller) HasProjectAccess(string) bool { return true }

var (
	m26s9Admin  = m26s9Caller{"admin-1", "device-admin-1", rpc.RoleAdmin}
	m26s9Other  = m26s9Caller{"admin-2", "device-admin-2", rpc.RoleAdmin}
	m26s9Member = m26s9Caller{"member-1", "device-member-1", rpc.RoleMember}
	m26s9Viewer = m26s9Caller{"viewer-1", "device-viewer-1", rpc.RoleViewer}
)

type m26s9Proofs struct{}

func (m26s9Proofs) CheckProof(context.Context, *rpc.Request) error { return nil }

type m26s9Rig struct {
	s          *Service
	router     *rpc.Router
	clk        *clock.Fake
	server     *lockDB
	audit      *lockAudit
	cfg        Config
	connection string
}

func m26s9New(t *testing.T, features ...string) *m26s9Rig {
	t.Helper()
	data := t.TempDir()
	database, err := store.Open(filepath.Join(data, brand.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'one', 'one', ?, 'main', 1)`,
		connProject, t.TempDir())
	for i, c := range []m26s9Caller{m26s9Admin, m26s9Other, m26s9Member, m26s9Viewer} {
		exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, ?, ?, 1)`, c.member, c.member, c.role.String())
		key := make([]byte, 32)
		key[0] = byte(i + 1)
		exec(`INSERT INTO devices(id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
			VALUES (?, ?, 'phone', 'ios', ?, x'01', x'01', 1)`, c.device, c.member, key)
	}
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ids := id.NewGenerator(clk.Now)
	secrets, err := secret.New(secret.NewFileProvider(filepath.Join(data, "master.key")))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := vault.New(database, secrets, clk, ids)
	if err != nil {
		t.Fatal(err)
	}
	r := &m26s9Rig{
		clk:    clk,
		server: &lockDB{started: make(chan struct{}, 8), rows: [][]any{{int64(1)}}},
		audit:  &lockAudit{},
	}
	r.cfg = Config{DB: database, Clock: clk, IDs: ids, Vault: keys, Audit: r.audit, Features: feature.New(features, nil)}
	r.restart(t)

	// The connection is made directly, so that it is there also with the switch off.
	out, err := r.s.createConnection(t.Context(), connRequest(t, connParams(nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.connection = out.(connectionAnswer).Connection.ID
	return r
}

// restart makes a new service and router over the same data, as a restart of the daemon does.
func (r *m26s9Rig) restart(t *testing.T) {
	t.Helper()
	if r.s != nil {
		_ = r.s.Close()
	}
	s, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.engines[enginePostgres] = postgresEngine{dial: r.server.dial(enginePostgres)}
	s.engines[engineMySQL] = mysqlEngine{dial: r.server.dial(engineMySQL)}
	t.Cleanup(func() { _ = s.Close() })
	router := rpc.NewRouter(slog.New(slog.DiscardHandler))
	router.SetProofChecker(m26s9Proofs{})
	router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: id}, nil
	})
	s.Register(router)
	r.s, r.router = s, router
}

type m26s9Answer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a m26s9Answer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// m26s9Serve sends one request. A proof goes with it unless proof is false.
func m26s9Serve(t *testing.T, router *rpc.Router, by m26s9Caller, method string, params map[string]any, proof bool) m26s9Answer {
	t.Helper()
	message := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	if proof {
		message["proof"] = map[string]string{
			"nonce": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
			"sig":   "MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg==",
		}
	}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	var out m26s9Answer
	if err := json.Unmarshal(router.Serve(context.Background(), by, raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *m26s9Rig) query(t *testing.T, by m26s9Caller, statement string) m26s9Answer {
	t.Helper()
	return m26s9Serve(t, r.router, by, "db.query", map[string]any{"connection_id": r.connection, "sql": statement}, false)
}

func (r *m26s9Rig) unlock(t *testing.T, by m26s9Caller, minutes int) m26s9Answer {
	t.Helper()
	return m26s9Serve(t, r.router, by, "db.unlock", map[string]any{"connection_id": r.connection, "minutes": minutes}, true)
}

func (r *m26s9Rig) unlockedUntil(t *testing.T, by m26s9Caller) *int64 {
	t.Helper()
	a := m26s9Serve(t, r.router, by, "db.connections.list", map[string]any{"project_id": connProject}, false)
	var list connectionsAnswer
	if a.Error != nil || json.Unmarshal(a.Result, &list) != nil || len(list.Connections) != 1 {
		t.Fatalf("list: %s %s", a.code(), a.Result)
	}
	return list.Connections[0].UnlockedUntil
}

func (r *m26s9Rig) actions() []string {
	var out []string
	for _, e := range r.audit.entries {
		out = append(out, e.Action)
	}
	return out
}

func (r *m26s9Rig) refused(t *testing.T, by m26s9Caller, when string) {
	t.Helper()
	before := len(r.server.log())
	if got := r.query(t, by, m26s9Delete).code(); got != "failed_precondition" {
		t.Errorf("%s: code %q, want failed_precondition", when, got)
	}
	if after := len(r.server.log()); after != before {
		t.Errorf("%s: the statement reached the server", when)
	}
}

func TestF26_4_unlockLetsOneWriteThroughAndEndsAfter15Minutes(t *testing.T) {
	r := m26s9New(t, "db")
	r.refused(t, m26s9Admin, "before the unlock")

	start := r.clk.Now()
	a := r.unlock(t, m26s9Admin, 15)
	var got struct {
		Until int64 `json:"unlocked_until"`
	}
	if a.Error != nil || json.Unmarshal(a.Result, &got) != nil || got.Until != start.Add(15*time.Minute).UnixMilli() {
		t.Fatalf("unlock: %q %s", a.code(), a.Result)
	}
	if until := r.unlockedUntil(t, m26s9Admin); until == nil || *until != got.Until {
		t.Errorf("unlocked_until is %v", until)
	}

	a = r.query(t, m26s9Admin, m26s9Delete)
	var res Result
	if a.Error != nil || json.Unmarshal(a.Result, &res) != nil || res.RowsAffected == nil || *res.RowsAffected != 3 {
		t.Fatalf("write: %q %s", a.code(), a.Result)
	}
	if want := []string{"db.unlock", "db.write"}; !slices.Equal(r.actions(), want) {
		t.Errorf("audit %q, want %q", r.actions(), want)
	}
	for _, e := range r.audit.entries {
		if e.MemberID != m26s9Admin.member || e.DeviceID != m26s9Admin.device || e.Target != r.connection {
			t.Errorf("audit entry %+v", e)
		}
		for _, v := range e.Detail {
			if strings.Contains(v, connPassword) {
				t.Errorf("%s holds the password", e.Action)
			}
		}
	}

	r.clk.Advance(15 * time.Minute)
	r.refused(t, m26s9Admin, "after 15 minutes")
	if until := r.unlockedUntil(t, m26s9Admin); until != nil {
		t.Errorf("unlocked_until is %d after the end", *until)
	}
	if len(r.audit.entries) != 2 {
		t.Errorf("audit %q", r.actions())
	}
}

func TestF26_aMemberCannotUnlockNorUseAnothersUnlock(t *testing.T) {
	r := m26s9New(t, "db")
	for _, c := range []m26s9Caller{m26s9Member, m26s9Viewer} {
		if got := r.unlock(t, c, 15).code(); got != "permission_denied" {
			t.Errorf("%s unlocks: code %q", c.member, got)
		}
	}
	r.refused(t, m26s9Member, "after their own refused unlock")

	if a := r.unlock(t, m26s9Admin, 15); a.Error != nil {
		t.Fatal(a.code())
	}
	r.refused(t, m26s9Member, "a member during an admin's unlock")
	r.refused(t, m26s9Viewer, "a viewer during an admin's unlock")
	r.refused(t, m26s9Other, "another admin during an admin's unlock")
	if until := r.unlockedUntil(t, m26s9Other); until != nil {
		t.Error("another admin is told the connection is unlocked")
	}
	if want := []string{"db.unlock"}; !slices.Equal(r.actions(), want) {
		t.Errorf("audit %q, want %q", r.actions(), want)
	}
}

func TestF26_unlockIsRefused(t *testing.T) {
	r := m26s9New(t, "db")
	params := map[string]any{"connection_id": r.connection, "minutes": 15}
	if got := m26s9Serve(t, r.router, m26s9Admin, "db.unlock", params, false).code(); got != "proof_required" {
		t.Errorf("without a proof: code %q", got)
	}
	for _, minutes := range []int{-1, 0, 16} {
		if got := r.unlock(t, m26s9Admin, minutes).code(); got == "" {
			t.Errorf("%d minutes were accepted", minutes)
		}
	}
	const local = "01J00000000000000000000009"
	if _, err := r.cfg.DB.Exec(`INSERT INTO db_connections (id, project_id, name, engine, kind, ssl_mode, read_only, created_at)
		VALUES (?, ?, 'near', 'postgres', 'local', 'disable', 0, 1)`, local, connProject); err != nil {
		t.Fatal(err)
	}
	a := m26s9Serve(t, r.router, m26s9Admin, "db.unlock", map[string]any{"connection_id": local, "minutes": 5}, true)
	if a.code() != "failed_precondition" {
		t.Errorf("a local database: code %q", a.code())
	}
	if len(r.audit.entries) != 0 {
		t.Errorf("audit %q", r.actions())
	}

	// Without its audit entry there is no unlock.
	r.audit.err = context.DeadlineExceeded
	if a := r.unlock(t, m26s9Admin, 15); a.Error == nil {
		t.Error("unlocked without an audit entry")
	}
	r.audit.err = nil
	r.refused(t, m26s9Admin, "after the audit failed")
}

func TestF26_unlockEndsWithTheDeviceARestartAndAChange(t *testing.T) {
	t.Run("revoked device", func(t *testing.T) {
		r := m26s9New(t, "db")
		if a := r.unlock(t, m26s9Admin, 15); a.Error != nil {
			t.Fatal(a.code())
		}
		if _, err := r.cfg.DB.Exec(`UPDATE devices SET revoked_at = 1 WHERE id = ?`, m26s9Admin.device); err != nil {
			t.Fatal(err)
		}
		// Another device of the same member.
		second := m26s9Admin
		second.device = m26s9Other.device
		r.refused(t, second, "after the device was revoked")
	})
	t.Run("restart", func(t *testing.T) {
		r := m26s9New(t, "db")
		if a := r.unlock(t, m26s9Admin, 15); a.Error != nil {
			t.Fatal(a.code())
		}
		r.restart(t)
		r.refused(t, m26s9Admin, "after a restart")
	})
	t.Run("connection changed", func(t *testing.T) {
		r := m26s9New(t, "db")
		if a := r.unlock(t, m26s9Admin, 15); a.Error != nil {
			t.Fatal(a.code())
		}
		a := m26s9Serve(t, r.router, m26s9Member, "db.connections.update",
			map[string]any{"connection_id": r.connection, "host": "other.example.invalid", "password": connPassword}, false)
		if a.Error != nil {
			t.Fatal(a.code())
		}
		r.refused(t, m26s9Admin, "after the host changed")
	})
}

func TestF26_noWriteStaysOpenPastTheUnlock(t *testing.T) {
	for _, c := range []struct {
		name    string
		revoke  bool
		advance time.Duration
	}{
		// One minute: the end of the writes comes before the 60 s limit of a query.
		{"the unlock ends", false, time.Minute - writeLead},
		{"the device is revoked", true, revokeEvery},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := m26s9New(t, "db")
			if a := r.unlock(t, m26s9Admin, 1); a.Error != nil {
				t.Fatal(a.code())
			}
			r.server.block = true
			done := make(chan m26s9Answer, 1)
			go func() { done <- r.query(t, m26s9Admin, m26s9Delete) }()
			select {
			case <-r.server.started:
			case <-time.After(10 * time.Second):
				t.Fatal("the statement did not start")
			}
			if c.revoke {
				if _, err := r.cfg.DB.Exec(`UPDATE devices SET revoked_at = 1 WHERE id = ?`, m26s9Admin.device); err != nil {
					t.Fatal(err)
				}
			}
			r.clk.Advance(c.advance)
			select {
			case a := <-done:
				if a.code() != "failed_precondition" || a.Error.Message != errUnlockEnded.Message {
					t.Errorf("code %q", a.code())
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the write was not cancelled")
			}
			if slices.Contains(r.server.log(), "COMMIT") {
				t.Error("the cancelled write was committed")
			}
			r.server.block = false
			r.refused(t, m26s9Admin, "after the writes ended")
		})
	}
}

func TestF26_roleTableOfTheSeventeenMethods(t *testing.T) {
	// SPEC 4.6: previews for every role, the console read-only for a viewer, the unlock for
	// the owner and admins.
	const (
		all     = rpc.RoleViewer
		members = rpc.RoleMember
		admins  = rpc.RoleAdmin
	)
	table := map[string]rpc.Role{
		"preview.ports": all, "preview.dial": all,
		"db.connections.list": all, "db.connections.create": members, "db.connections.update": members,
		"db.connections.delete": members, "db.connections.test": members,
		"db.local.start": members, "db.local.stop": members, "db.local.status": all,
		"db.schema": all, "db.table.rows": all, "db.query": all, "db.query.cancel": all,
		"db.unlock": admins, "db.export": members, "db.import": members,
	}
	if len(table) != 17 {
		t.Fatalf("%d methods", len(table))
	}
	for method, lowest := range table {
		for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner} {
			if allowed := rpc.Authorize(method, false, role) == nil; allowed != (role >= lowest) {
				t.Errorf("%s as %v: allowed is %v", method, role, allowed)
			}
		}
		info, _ := rpc.Lookup(method)
		if (info.Proof == rpc.ProofAlways) != (method == "db.unlock") {
			t.Errorf("%s: proof %v", method, info.Proof)
		}
	}
}

func TestF26_switchesOffAnswerUnavailable(t *testing.T) {
	r := m26s9New(t)
	p, err := preview.New(preview.Config{DB: r.cfg.DB, Clock: r.clk, IDs: r.cfg.IDs, Features: r.cfg.Features})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	p.Register(r.router)

	conn := map[string]any{"connection_id": r.connection}
	with := func(more map[string]any) map[string]any {
		out := map[string]any{"connection_id": r.connection}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	for method, params := range map[string]map[string]any{
		"preview.ports":         {"project_id": connProject},
		"preview.dial":          {"project_id": connProject, "port": 3000},
		"db.connections.list":   {"project_id": connProject},
		"db.connections.create": connParams(nil),
		"db.connections.update": conn,
		"db.connections.delete": conn,
		"db.connections.test":   conn,
		"db.local.start":        conn,
		"db.local.stop":         conn,
		"db.local.status":       conn,
		"db.schema":             conn,
		"db.table.rows":         with(map[string]any{"table": "public.users", "limit": 10, "offset": 0, "order_by": nil}),
		"db.query":              with(map[string]any{"sql": "select 1"}),
		"db.query.cancel":       with(map[string]any{"query_id": "q1"}),
		"db.unlock":             with(map[string]any{"minutes": 5}),
		"db.export":             with(map[string]any{"path": "out.sql"}),
		"db.import":             with(map[string]any{"path": "out.sql"}),
	} {
		if got := m26s9Serve(t, r.router, m26s9Admin, method, params, true).code(); got != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, got)
		}
	}
	if secrets := r.s.Secrets(t.Context(), connProject); len(secrets) != 0 {
		t.Errorf("%d secrets with the switch off", len(secrets))
	}
}

func TestF26_passwordsAreASourceOfTheMasker(t *testing.T) {
	r := m26s9New(t, "db")
	if !slices.Contains(r.s.Secrets(t.Context(), connProject), connPassword) {
		t.Error("the password of the connection is missing")
	}
	if got := r.s.Secrets(t.Context(), "01J00000000000000000000002"); got == nil || len(got) != 0 {
		t.Errorf("another project: %d values", len(got))
	}
}

func TestF26_aResultIsCutToOneControlFrame(t *testing.T) {
	cell := strings.Repeat("x", maxCellBytes)
	res := Result{Columns: []string{"v"}, Rows: [][]any{}}
	for range 100 {
		res.Rows = append(res.Rows, []any{cell})
	}
	got, err := fitResult(res)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(got); err != nil || len(b) > maxGridResult || !got.Truncated || len(got.Rows) == 0 {
		t.Errorf("%d bytes, %d rows, truncated %v", len(b), len(got.Rows), got.Truncated)
	}

	// One row that is too wide has its cells cut.
	wide := Result{Columns: []string{}, Rows: [][]any{{}}}
	for i := range 30 {
		wide.Columns = append(wide.Columns, "c"+strconv.Itoa(i))
		wide.Rows[0] = append(wide.Rows[0], cell)
	}
	got, err = fitResult(wide)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(got); err != nil || len(b) > maxGridResult || !got.Truncated || len(got.Rows) != 1 {
		t.Errorf("%d bytes, %d rows, truncated %v", len(b), len(got.Rows), got.Truncated)
	}
	if wide.Rows[0][0] != cell {
		t.Error("the result that was passed in was changed")
	}
}
