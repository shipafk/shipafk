//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/test/harness"
)

// F-28: each audited operation is done once through RPC on a whole daemon and leaves exactly
// one entry, and no secret of the test is kept anywhere. The daemon, its stubs and its
// projects are those of roles_test.go.

// f28Items are the audited operations of F-28. Every one has at least one case.
//
//nolint:gochecknoglobals // the list the cases are held against
var f28Items = []string{
	"pairing", "invites", "role changes", "device revocation", "secret reveal and edit", "protected actions",
	"remote unlocks and writes", "landings", "integration connect and disconnect", "server update", "approvals decided",
}

// f28World is the daemon of the role tests with the secrets of this test.
type f28World struct {
	*f27World
	env, nextEnv, apiToken, password, literal string
}

// f28Want is the one entry an operation must leave. db is nil for the daemon of the world.
type f28Want struct {
	member, device, target string
	db                     *sql.DB
}

// f28Do does the audited operation and says which entry it must leave. Everything a case
// needs first is done before it is returned, so that it is not counted.
type f28Do func() f28Want

type f28Case struct {
	item, action, variant string
	set                   func(t *testing.T, w *f28World) f28Do
}

func newF28World(t *testing.T) *f28World {
	t.Helper()
	w := &f28World{f27World: newF27World(t)}
	s := w.r.Secrets
	w.env, w.nextEnv = s.New(t, "env value"), s.New(t, "new env value")
	w.apiToken, w.password = s.New(t, "integration token"), s.New(t, "database password")
	w.literal = s.New(t, "password in a statement")
	w.envFile(t)
	return w
}

// envFile writes the env file of project A with the secret value.
func (w *f28World) envFile(t *testing.T) {
	t.Helper()
	f27Write(t, w.mainA, ".env", f27EnvKey+"="+w.env+"\n")
}

// byOwner is the entry of an operation of the owner's device.
func (w *f28World) byOwner(target string) f28Want {
	return f28Want{member: w.owner.MemberID, device: w.owner.DeviceID, target: target}
}

func (w *f28World) envParams(more map[string]any) map[string]any {
	p := map[string]any{"project_id": sessionProject, "path": ".env"}
	for k, v := range more {
		p[k] = v
	}
	return p
}

func (w *f28World) connectParams(scope string) map[string]any {
	return map[string]any{"id": f27Tool, "method": "token", "values": map[string]string{f27Field: w.apiToken}, "scope": scope}
}

// remoteConnection saves a remote connection with the secret password.
func (w *f28World) remoteConnection(t *testing.T) string {
	t.Helper()
	p := w.newConnection()
	p["password"] = w.password
	var out struct {
		Connection struct {
			ID string `json:"id"`
		} `json:"connection"`
	}
	sessionOK(t, w.owner.Client, "db.connections.create", p, &out)
	return out.Connection.ID
}

// secretApproval is a pending approval of the owner's session whose tool input holds the env
// value, which the daemon must mask before it stores it.
func (w *f28World) secretApproval(t *testing.T) string {
	t.Helper()
	w.envFile(t)
	sessionID, token := w.liveSession(t, sessionProject, w.owner.MemberID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The reply, or the end of the session, is all that matters.
		_, _ = sendHook(w.r.Layout.Hook, token, sessionID, map[string]any{
			"hook_event_name": "PermissionRequest", "tool_name": "Bash",
			"tool_input": map[string]any{"command": "echo " + w.env},
		})
	}()
	t.Cleanup(func() { w.end(sessionID); <-done })
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		var approvalID string
		err := w.r.DB.QueryRow(`SELECT id FROM approvals WHERE session_id = ? AND state = 'pending'`, sessionID).Scan(&approvalID)
		if err == nil {
			return approvalID
		}
		if time.Now().After(deadline) {
			t.Fatalf("no approval: %v", err)
		}
	}
}

func (w *f28World) waitLanded(t *testing.T, landingID string) {
	t.Helper()
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(50 * time.Millisecond) {
		var state string
		if err := w.r.DB.QueryRow(`SELECT state FROM landings WHERE id = ?`, landingID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "landed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the landing is %s", state)
		}
	}
}

// f28Releases is a release host whose latest release is v2.0.0.
type f28Releases struct{}

func (f28Releases) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
		Body: io.NopCloser(strings.NewReader(`{"tag_name":"v2.0.0"}`)),
	}, nil
}

type f28NoAudit struct{}

func (f28NoAudit) Record(context.Context, audit.Entry) error { return errors.New("no entry") }

// f28UpdateServer is a daemon whose update control runs at version current against
// f28Releases and installs nothing. The daemon of the world cannot do this: a test build has
// no release key. recorder nil is the daemon's audit log. performed receives each update that
// starts.
func f28UpdateServer(t *testing.T, current string, recorder audit.Recorder) (r *harness.Rig, owner *harness.Device, control *update.Control, performed chan string) {
	t.Helper()
	performed = make(chan string, 4)
	control = &update.Control{
		Updater: &update.Updater{
			HTTP: &http.Client{Transport: f28Releases{}}, PublicKey: "test", Current: current, Clock: clock.Real{},
		},
		Perform: func(_ context.Context, rel update.Release) error {
			performed <- rel.Tag
			return nil
		},
	}
	module := daemon.Module{Name: "update-fake", Order: daemon.OrderUpdate, Init: func(d *daemon.Deps) error {
		router, ok1 := daemon.Lookup[*rpc.Router](d)
		log, ok2 := daemon.Lookup[audit.Recorder](d)
		if !ok1 || !ok2 {
			return errors.New("the core and audit modules do not provide their services")
		}
		control.Audit = recorder
		if recorder == nil {
			control.Audit = log
		}
		router.Register("server.update.start", control.ServerUpdateStart)
		return nil
	}}
	r = harness.Start(t, harness.Options{Modules: []daemon.Module{module}})
	return r, r.PairOwner(t), control, performed
}

func f28Cases() []f28Case {
	return []f28Case{
		{"pairing", "device.pair", "", func(t *testing.T, w *f28World) f28Do {
			return func() f28Want {
				d := w.r.PairDevice(t, w.owner)
				return f28Want{member: d.MemberID, device: d.DeviceID, target: "Harness device"}
			}
		}},
		{"invites", "member.invite", "", func(t *testing.T, w *f28World) f28Do {
			return func() f28Want {
				var out struct {
					URI string `json:"invite_uri"`
				}
				sessionOK(t, w.owner.Client, "member.invite", map[string]any{"role": "viewer", "project_ids": []string{}}, &out)
				u, err := url.Parse(out.URI)
				if err != nil {
					t.Fatal("the pairing string is no URI")
				}
				w.r.Secrets.Add(t, "invite token", u.Query().Get("token"))
				return w.byOwner("viewer")
			}
		}},
		{"role changes", "member.update", "", func(t *testing.T, w *f28World) f28Do {
			memberID := w.spareMember(t)
			return func() f28Want {
				sessionOK(t, w.owner.Client, "member.update", map[string]any{"member_id": memberID, "role": "viewer"}, nil)
				return w.byOwner("Spare")
			}
		}},
		{"device revocation", "device.revoke", "", func(t *testing.T, w *f28World) f28Do {
			d := w.r.PairDevice(t, w.owner)
			return func() f28Want {
				sessionOK(t, w.owner.Client, "device.revoke", map[string]any{"device_id": d.DeviceID}, nil)
				return w.byOwner("Harness device")
			}
		}},
		{"device revocation", "member.remove", "", func(t *testing.T, w *f28World) f28Do {
			memberID := w.spareMember(t)
			return func() f28Want {
				sessionOK(t, w.owner.Client, "member.remove", map[string]any{"member_id": memberID}, nil)
				return w.byOwner("Spare")
			}
		}},
		{"secret reveal and edit", "env.reveal", "", func(t *testing.T, w *f28World) f28Do {
			w.envFile(t)
			return func() f28Want {
				w.proven(t, w.owner, "env.reveal", w.envParams(map[string]any{"key": f27EnvKey}), nil)
				return w.byOwner(".env#" + f27EnvKey)
			}
		}},
		{"secret reveal and edit", "env.set", "", func(t *testing.T, w *f28World) f28Do {
			w.envFile(t)
			return func() f28Want {
				w.proven(t, w.owner, "env.set", w.envParams(map[string]any{
					"key": f27EnvKey, "value": w.nextEnv, "apply_to_worktrees": false,
				}), nil)
				return w.byOwner(".env")
			}
		}},
		{"secret reveal and edit", "env.unset", "", func(t *testing.T, w *f28World) f28Do {
			w.envFile(t)
			return func() f28Want {
				w.proven(t, w.owner, "env.unset", w.envParams(map[string]any{"key": f27EnvKey, "apply_to_worktrees": false}), nil)
				return w.byOwner(".env")
			}
		}},
		{"secret reveal and edit", "env.restore", "", func(t *testing.T, w *f28World) f28Do {
			w.envFile(t)
			w.proven(t, w.owner, "env.set", w.envParams(map[string]any{
				"key": f27EnvKey, "value": w.nextEnv, "apply_to_worktrees": false,
			}), nil)
			var history struct {
				Versions []struct {
					ID string `json:"id"`
				} `json:"versions"`
			}
			sessionOK(t, w.owner.Client, "env.history", w.envParams(nil), &history)
			if len(history.Versions) == 0 {
				t.Fatal("no version to restore")
			}
			return func() f28Want {
				w.proven(t, w.owner, "env.restore", w.envParams(map[string]any{"version_id": history.Versions[0].ID}), nil)
				return w.byOwner(".env")
			}
		}},
		{"protected actions", "action.run", "task", func(t *testing.T, w *f28World) f28Do {
			w.clean(t)
			p := map[string]any{"project_id": sessionProject, "action_id": "deploy-prod", "root": "main", "confirm": w.confirm(t, "deploy-prod")}
			return func() f28Want {
				var out struct {
					RunID string `json:"run_id"`
				}
				w.proven(t, w.owner, "action.run", p, &out)
				t.Cleanup(func() { w.cancelRun(out.RunID) })
				return w.byOwner("deploy-prod")
			}
		}},
		{"protected actions", "action.run", "service", func(t *testing.T, w *f28World) f28Do {
			c := f27Service("service.start", "prod", true)(t, w.f27World, f27Owner)
			return func() f28Want {
				w.proven(t, w.owner, "service.start", c.params, nil)
				return w.byOwner("prod")
			}
		}},
		// The one refusal that leaves an entry.
		{"protected actions", "action.run", "refused", func(t *testing.T, w *f28World) f28Do {
			w.clean(t)
			p := map[string]any{"project_id": sessionProject, "action_id": "deploy-prod", "root": "main", "confirm": w.confirm(t, "deploy-prod")}
			return func() f28Want {
				if got, _ := w.call(t, f27Member, "action.run", f27Call{params: p, proof: true}); got != f27No {
					t.Errorf("a member ran a protected action: %s", got)
				}
				d := w.callers[f27Member]
				return f28Want{member: d.MemberID, device: d.DeviceID, target: "deploy-prod"}
			}
		}},
		{"remote unlocks and writes", "db.unlock", "", func(t *testing.T, w *f28World) f28Do {
			connectionID := w.remoteConnection(t)
			return func() f28Want {
				w.proven(t, w.owner, "db.unlock", map[string]any{"connection_id": connectionID, "minutes": 5}, nil)
				return w.byOwner(connectionID)
			}
		}},
		{"remote unlocks and writes", "db.write", "", func(t *testing.T, w *f28World) f28Do {
			connectionID := w.remoteConnection(t)
			w.proven(t, w.owner, "db.unlock", map[string]any{"connection_id": connectionID, "minutes": 5}, nil)
			return func() f28Want {
				// Nothing listens: the entry is written before the statement is sent.
				got, _ := w.call(t, f27Owner, "db.query", f27Call{params: map[string]any{
					"connection_id": connectionID, "sql": "ALTER USER app PASSWORD '" + w.literal + "'",
				}})
				if got != "unavailable" {
					t.Errorf("db.query: %s, want unavailable", got)
				}
				return w.byOwner(connectionID)
			}
		}},
		{"landings", "landing.landed", "", func(t *testing.T, w *f28World) f28Do {
			sessionID, tree := w.treeSession(t, w.owner.MemberID)
			f27Write(t, tree, "landed.txt", "landed\n")
			sessionGit(t, tree, "add", "landed.txt")
			sessionGit(t, tree, "commit", "-m", "to land")
			w.clean(t)
			w.dropLandings(t, sessionID)
			return func() f28Want {
				var out struct {
					Landing struct {
						ID string `json:"id"`
					} `json:"landing"`
				}
				sessionOK(t, w.owner.Client, "landing.enqueue", map[string]any{"session_id": sessionID}, &out)
				w.waitLanded(t, out.Landing.ID)
				// The queue writes the entry, with the device that enqueued.
				return w.byOwner(out.Landing.ID)
			}
		}},
		// The stubbed tool reports that it is signed in once the login terminal has ended.
		{"integration connect and disconnect", "integration.connect", "terminal", func(t *testing.T, w *f28World) f28Do {
			return func() f28Want {
				sessionOK(t, w.owner.Client, "integration.connect.start", map[string]any{"id": f27Tool, "method": "interactive"}, nil)
				return w.byOwner(f27Tool)
			}
		}},
		{"integration connect and disconnect", "integration.connect", "secret", func(t *testing.T, w *f28World) f28Do {
			return func() f28Want {
				w.proven(t, w.owner, "integration.connect.submit", w.connectParams("member"), nil)
				return w.byOwner(f27Tool)
			}
		}},
		// The coding agent's own login, which opens its terminal apart from connect.start.
		{"integration connect and disconnect", "integration.connect", "agent", func(t *testing.T, w *f28World) f28Do {
			return func() f28Want {
				sessionOK(t, w.owner.Client, "agent.auth.login.start", map[string]any{"agent": w.agent.Adapter}, nil)
				return w.byOwner(w.agent.ID)
			}
		}},
		{"integration connect and disconnect", "integration.disconnect", "", func(t *testing.T, w *f28World) f28Do {
			w.proven(t, w.owner, "integration.connect.submit", w.connectParams("member"), nil)
			return func() f28Want {
				sessionOK(t, w.owner.Client, "integration.disconnect", map[string]any{"id": f27Tool, "scope": "member"}, nil)
				return w.byOwner(f27Tool)
			}
		}},
		{"server update", "server.update", "", func(t *testing.T, _ *f28World) f28Do {
			r, owner, control, _ := f28UpdateServer(t, "1.0.0", nil)
			return func() f28Want {
				sessionOK(t, owner.Client, "server.update.start", map[string]any{}, nil)
				if err := control.Wait(); err != nil {
					t.Error(err)
				}
				return f28Want{member: owner.MemberID, device: owner.DeviceID, target: "2.0.0", db: r.DB}
			}
		}},
		{"approvals decided", "approval.decide", "", func(t *testing.T, w *f28World) f28Do {
			approvalID := w.secretApproval(t)
			return func() f28Want {
				sessionOK(t, w.owner.Client, "approval.decide", map[string]any{"approval_id": approvalID, "decision": "allow"}, nil)
				return w.byOwner(approvalID)
			}
		}},
		// Last: the owner is an admin afterwards. The command runs on the server, so no
		// device is part of the entry.
		{"role changes", "owner.transfer", "", func(t *testing.T, w *f28World) f28Do {
			var name string
			if err := w.r.DB.QueryRow(`SELECT display_name FROM members WHERE id = ?`, w.peer.MemberID).Scan(&name); err != nil {
				t.Fatal(err)
			}
			return func() f28Want {
				ctx, cancel := context.WithTimeout(context.Background(), sessionWait)
				defer cancel()
				if err := ctl.Call(ctx, w.r.Layout.Ctl, member.CtlTransfer, member.TransferParams{Member: w.peer.MemberID, Confirm: name}, nil); err != nil {
					t.Fatal(err)
				}
				return f28Want{member: w.owner.MemberID, target: name}
			}
		}},
	}
}

func f28LastID(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var last int64
	if err := db.QueryRow(`SELECT COALESCE(max(id), 0) FROM audit_log`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	return last
}

type f28Entry struct{ member, device, action, target string }

// f28Since returns the entries after id. With wait set it first waits for one, because some
// are written after the answer, and then a moment for a second one.
func f28Since(t *testing.T, db *sql.DB, id int64, wait bool) []f28Entry {
	t.Helper()
	for deadline := time.Now().Add(sessionWait); wait && f28LastID(t, db) == id && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	rows, err := db.Query(`SELECT COALESCE(member_id, ''), COALESCE(device_id, ''), action, COALESCE(target, '')
		FROM audit_log WHERE id > ? ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []f28Entry
	for rows.Next() {
		var e f28Entry
		if err := rows.Scan(&e.member, &e.device, &e.action, &e.target); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// f28Run does one case and checks that it left its one entry.
func f28Run(t *testing.T, w *f28World, c f28Case) {
	t.Helper()
	do := c.set(t, w)
	// The server update has a daemon of its own, whose log holds only the pairing before.
	db, last := w.r.DB, f28LastID(t, w.r.DB)
	want := do()
	if want.db != nil {
		db, last = want.db, 0
	}
	got := f28Since(t, db, last, true)
	if want.db != nil {
		got = slices.DeleteFunc(got, func(e f28Entry) bool { return e.action == "device.pair" })
	}
	entry := f28Entry{member: want.member, device: want.device, action: c.action, target: want.target}
	if len(got) != 1 || got[0] != entry {
		t.Errorf("%s: entries %+v, want exactly %+v", c.action, got, entry)
	}
}

// F28.1: the cases cover the audited operations, no more and no less.
func TestF28_1_theCasesAreTheAuditedOperations(t *testing.T) {
	var items []string
	for _, c := range f28Cases() {
		items = append(items, c.item)
	}
	slices.Sort(items)
	want := slices.Sorted(slices.Values(f28Items))
	if got := slices.Compact(items); !slices.Equal(got, want) {
		t.Errorf("cases for %v, want %v", got, want)
	}
}

// F28.1: each operation gives exactly one entry.
func TestF28_1_eachOperationGivesExactlyOneEntry(t *testing.T) {
	w := newF28World(t)
	for _, c := range f28Cases() {
		t.Run(c.action+"/"+c.variant, func(t *testing.T) { f28Run(t, w, c) })
	}
}

// F28.1: a refused operation gives no entry. The refused protected action, which does, is a
// case above.
func TestF28_1_aRefusedOperationGivesNoEntry(t *testing.T) {
	w := newF28World(t)
	connectionID := w.remoteConnection(t)
	approvalID := w.secretApproval(t)
	sessionID, _ := w.treeSession(t, w.owner.MemberID)
	cases := []struct {
		as     int
		method string
		params map[string]any
		proof  bool
	}{
		{f27Admin, "member.update", map[string]any{"member_id": w.owner.MemberID, "role": "viewer"}, false},
		{f27Owner, "member.remove", map[string]any{"member_id": w.owner.MemberID}, false},
		{f27Viewer, "member.invite", map[string]any{"role": "viewer", "project_ids": []string{}}, false},
		{f27Member, "device.revoke", map[string]any{"device_id": w.peerSpare.DeviceID}, false},
		{f27Viewer, "env.reveal", w.envParams(map[string]any{"key": f27EnvKey}), true},
		{f27Member, "db.unlock", map[string]any{"connection_id": connectionID, "minutes": 5}, true},
		{f27Viewer, "landing.enqueue", map[string]any{"session_id": sessionID}, false},
		{f27Member, "integration.connect.submit", w.connectParams("server"), true},
		{f27Member, "integration.disconnect", map[string]any{"id": f27Tool, "scope": "server"}, false},
		{f27Member, "approval.decide", map[string]any{"approval_id": approvalID, "decision": "allow"}, false},
		{f27Member, "server.update.start", map[string]any{}, false},
	}
	for _, c := range cases {
		last := f28LastID(t, w.r.DB)
		if got, _ := w.call(t, c.as, c.method, f27Call{params: c.params, proof: c.proof}); got != f27No {
			t.Errorf("method %s, role %s: expected %s, actual %s", c.method, f27CallerNames[c.as], f27No, got)
		}
		if got := f28Since(t, w.r.DB, last, false); len(got) != 0 {
			t.Errorf("method %s, role %s: a refused call left %+v", c.method, f27CallerNames[c.as], got)
		}
	}

	// Without its proof an edit is refused too.
	last := f28LastID(t, w.r.DB)
	got, _ := w.call(t, f27Owner, "env.set", f27Call{params: w.envParams(map[string]any{
		"key": f27EnvKey, "value": w.nextEnv, "apply_to_worktrees": false,
	})})
	if got != "proof_required" {
		t.Errorf("env.set without a proof: expected proof_required, actual %s", got)
	}
	if entries := f28Since(t, w.r.DB, last, false); len(entries) != 0 {
		t.Errorf("env.set without a proof left %+v", entries)
	}
}

// F28.1: an update that is not started leaves no entry, and one whose entry cannot be written
// is not started.
func TestF28_1_serverUpdateStartsOnlyWithItsEntry(t *testing.T) {
	for _, c := range []struct {
		name, current, code string
		recorder            audit.Recorder
	}{
		{"nothing newer", "2.0.0", "failed_precondition", nil},
		{"no entry", "1.0.0", "", f28NoAudit{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, owner, control, performed := f28UpdateServer(t, c.current, c.recorder)
			last := f28LastID(t, r.DB)
			raw, code, err := sessionCall(owner.Client, "server.update.start", map[string]any{})
			// An internal error has no code of its own here: either way there is no result.
			if err != nil || raw != nil {
				t.Errorf("the call did not end in a refusal: %v", err)
			}
			if c.code != "" && code != c.code {
				t.Errorf("code %q, want %q", code, c.code)
			}
			if err := control.Wait(); err != nil {
				t.Error(err)
			}
			if len(performed) != 0 {
				t.Error("an update was installed")
			}
			if got := f28Since(t, r.DB, last, false); len(got) != 0 {
				t.Errorf("entries %+v", got)
			}
		})
	}
}

// F28.2: no secret of the test is found anywhere.
func TestF28_2_noSecretIsKeptAnywhere(t *testing.T) {
	w := newF28World(t)
	for _, c := range f28Cases() {
		t.Run(c.action+"/"+c.variant, func(t *testing.T) { c.set(t, w)() })
	}

	rows, err := w.r.DB.Query(`SELECT COALESCE(member_id, '') || ' ' || COALESCE(device_id, '') || ' ' || action || ' ' ||
		COALESCE(target, '') || ' ' || detail FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all bytes.Buffer
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		all.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if all.Len() == 0 {
		t.Fatal("no audit rows to search")
	}
	w.r.Secrets.AssertAbsent(t, "the audit rows", all.Bytes())

	var export bytes.Buffer
	if err := audit.New(w.r.DB, clock.Real{}).Export(context.Background(), &export, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w.r.Secrets.AssertAbsent(t, "the export", export.Bytes())

	for _, suffix := range []string{"", "-wal", "-journal"} {
		b, err := os.ReadFile(w.r.Layout.DB + suffix)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		w.r.Secrets.AssertAbsent(t, "the database"+suffix, b)
	}

	w.r.ScanSecrets(t) // the daemon's log files and the captured logs
}
