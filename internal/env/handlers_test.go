package env

// The env.* methods through the real router. No failure message here prints a value or an
// answer that may hold one.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	hdProject = "01J0000000000000000000000P"
	hdFile    = ".env.production"
	hdOld     = "hd-old-value-0123456789"
	hdNew     = "hd-new-value-9876543210"
	hdContent = "PAYMENT_KEY=" + hdOld + "\nMODE=live\n"
)

var hdMethods = []string{"env.files", "env.get", "env.reveal", "env.set", "env.unset", "env.history", "env.restore"}

// hdProof are the methods the schema marks with a proof.
var hdProof = map[string]bool{"env.reveal": true, "env.set": true, "env.unset": true, "env.restore": true}

type hdCaller struct{ role rpc.Role }

func (hdCaller) Pairing() bool                { return false }
func (c hdCaller) Role() rpc.Role             { return c.role }
func (hdCaller) Revoked() bool                { return false }
func (c hdCaller) MemberID() string           { return "member-" + c.role.String() }
func (c hdCaller) DeviceID() string           { return "device-" + c.role.String() }
func (hdCaller) HasProjectAccess(string) bool { return true }

// hdChecker accepts every proof, or none.
type hdChecker struct{ refuse bool }

func (c hdChecker) CheckProof(context.Context, *rpc.Request) error {
	if c.refuse {
		return errors.New("refused")
	}
	return nil
}

type hdRig struct {
	readRig
	router  *rpc.Router
	log     *bytes.Buffer
	changes int
}

func newHdRig(t *testing.T, protected bool) *hdRig {
	t.Helper()
	r := &hdRig{readRig: newReadRig(t), log: &bytes.Buffer{}}
	if _, err := r.db.Exec(`UPDATE projects SET id = ? WHERE id = ?`, hdProject, readProject); err != nil {
		t.Fatal(err)
	}
	for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner} {
		if _, err := r.db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, ?, ?, 1)`,
			hdCaller{role}.MemberID(), "The "+role.String(), role.String()); err != nil {
			t.Fatal(err)
		}
	}
	if protected {
		r.write(t, brand.ProjectFile, `{"environments":{"production":{"env_file":".env.production","protected":true}}}`)
	}
	r.write(t, hdFile, hdContent)
	r.router = hdRouter(r, r.svc)
	return r
}

func hdRouter(r *hdRig, svc *Service) *rpc.Router {
	router := rpc.NewRouter(slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: id}, nil
	})
	router.SetProofChecker(hdChecker{})
	svc.Register(router, func() { r.changes++ })
	return router
}

type hdAnswer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Data struct {
			Code         string `json:"code"`
			RequiredRole string `json:"required_role"`
		} `json:"data"`
	} `json:"error"`
}

func (a hdAnswer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

func (a hdAnswer) required() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.RequiredRole
}

// call sends one request as role, with a proof member when proof is set.
func (r *hdRig) call(t *testing.T, role rpc.Role, method string, params map[string]any, proof bool) hdAnswer {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	if proof {
		msg["proof"] = map[string]any{"nonce": strings.Repeat("A", 43) + "=", "sig": "AAAA"}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var a hdAnswer
	if err := json.Unmarshal(r.router.Serve(context.Background(), hdCaller{role}, raw), &a); err != nil {
		t.Fatalf("%s: the answer is not JSON", method)
	}
	return a
}

// ok calls method with a proof, fails t unless it succeeds and decodes the result into into.
func (r *hdRig) ok(t *testing.T, role rpc.Role, method string, params map[string]any, into any) {
	t.Helper()
	a := r.call(t, role, method, params, true)
	if a.Error != nil {
		t.Fatalf("%s: refused with %q", method, a.code())
	}
	if into != nil {
		if err := json.Unmarshal(a.Result, into); err != nil {
			t.Fatalf("%s: the result has another shape", method)
		}
	}
}

// hdParams are valid params of method.
func hdParams(method, versionID string) map[string]any {
	p := map[string]any{"project_id": hdProject}
	if method != "env.files" {
		p["path"] = hdFile
	}
	switch method {
	case "env.reveal":
		p["key"] = "PAYMENT_KEY"
	case "env.set":
		p["key"], p["value"], p["apply_to_worktrees"] = "PAYMENT_KEY", hdNew, false
	case "env.unset":
		p["key"], p["apply_to_worktrees"] = "PAYMENT_KEY", false
	case "env.restore":
		p["version_id"] = versionID
	}
	return p
}

// version makes one change as the owner, so that there is something to restore, and puts the
// first content back.
func (r *hdRig) version(t *testing.T) string {
	t.Helper()
	var v versionResult
	r.ok(t, rpc.RoleOwner, "env.set", hdParams("env.set", ""), &v)
	r.write(t, hdFile, hdContent)
	return v.Version
}

func TestF22_4_theRoleTableOfTheSevenMethods(t *testing.T) {
	for _, protected := range []bool{false, true} {
		r := newHdRig(t, protected)
		versionID := r.version(t)
		for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner} {
			for _, method := range hdMethods {
				name := fmt.Sprintf("protected=%v %s %s", protected, role.String(), method)
				r.write(t, hdFile, hdContent)
				want, required := "", ""
				switch {
				case role == rpc.RoleViewer:
					want, required = "permission_denied", "member"
				case protected && role == rpc.RoleMember && hdProof[method]:
					want, required = "permission_denied", "admin"
				}
				a := r.call(t, role, method, hdParams(method, versionID), true)
				if a.code() != want || a.required() != required {
					t.Errorf("%s: code %q needing %q, want %q needing %q", name, a.code(), a.required(), want, required)
				}
				if want != "" && bytes.Contains(a.Result, []byte(hdOld)) {
					t.Errorf("%s: a refusal carries a value", name)
				}
			}
		}
	}
}

func TestF22_methodsMarkedWithAProofRefuseWithoutOne(t *testing.T) {
	r := newHdRig(t, false)
	versionID := r.version(t)
	audits := r.auditRows(t)
	for _, method := range hdMethods {
		info, ok := rpc.Lookup(method)
		if !ok || (info.Proof == rpc.ProofAlways) != hdProof[method] {
			t.Errorf("%s: the schema and the test disagree about the proof", method)
		}
		if !hdProof[method] {
			continue
		}
		if a := r.call(t, rpc.RoleOwner, method, hdParams(method, versionID), false); a.code() != "proof_required" {
			t.Errorf("%s without a proof: code %q", method, a.code())
		}
		r.router.SetProofChecker(hdChecker{refuse: true})
		if a := r.call(t, rpc.RoleOwner, method, hdParams(method, versionID), true); a.code() != "proof_required" {
			t.Errorf("%s with a bad proof: code %q", method, a.code())
		}
		r.router.SetProofChecker(hdChecker{})
	}
	if n := r.auditRows(t); n != audits {
		t.Errorf("audit entries grew by %d after refusals", n-audits)
	}
	entries, err := r.svc.Get(context.Background(), hdProject, hdFile)
	if err != nil || len(entries) != 2 {
		t.Error("a refused call changed the file")
	}
}

func TestF22_theResultsFollowTheSchema(t *testing.T) {
	r := newHdRig(t, false)
	r.write(t, hdFile, "# the payment key\nPAYMENT_KEY="+hdOld+"\nMODE=live\n")

	var files filesResult
	r.ok(t, rpc.RoleMember, "env.files", hdParams("env.files", ""), &files)
	if len(files.Files) != 1 || files.Files[0] != (fileResult{Path: hdFile, Keys: 2}) {
		t.Errorf("files: %+v", files.Files)
	}

	a := r.call(t, rpc.RoleMember, "env.get", hdParams("env.get", ""), false)
	var got entriesResult
	if a.Error != nil || json.Unmarshal(a.Result, &got) != nil || len(got.Entries) != 2 {
		t.Fatalf("env.get: code %q or another shape", a.code())
	}
	if got.Entries[0].Comment == nil || got.Entries[1].Comment != nil || bytes.Contains(a.Result, []byte(hdOld)) {
		t.Error("env.get: a comment is wrong or a value is not masked")
	}

	var value valueResult
	r.ok(t, rpc.RoleMember, "env.reveal", hdParams("env.reveal", ""), &value)
	if value.Value != hdOld {
		t.Error("env.reveal did not return the value")
	}

	var set versionResult
	r.ok(t, rpc.RoleMember, "env.set", hdParams("env.set", ""), &set)
	a = r.call(t, rpc.RoleMember, "env.history", hdParams("env.history", ""), false)
	var history versionsResult
	if a.Error != nil || json.Unmarshal(a.Result, &history) != nil || len(history.Versions) != 1 {
		t.Fatalf("env.history: code %q or another shape", a.code())
	}
	v := history.Versions[0]
	if v.ID != set.Version || v.TS != r.clk.Now().UnixMilli() || v.Member != "The member" ||
		len(v.ChangedKeys) != 1 || v.ChangedKeys[0] != "PAYMENT_KEY" {
		t.Errorf("env.history: %+v", v)
	}
	if bytes.Contains(a.Result, []byte(hdOld)) || bytes.Contains(a.Result, []byte(hdNew)) {
		t.Error("env.history holds a value")
	}
}

func TestF22_theMaskerIsToldAfterEachChangeOnly(t *testing.T) {
	r := newHdRig(t, false)
	ctx := context.Background()
	if len(r.svc.Secrets(ctx, hdProject)) != 1 {
		t.Fatal("want one value before the change")
	}

	var set versionResult
	r.ok(t, rpc.RoleOwner, "env.set", hdParams("env.set", ""), &set)
	if r.changes != 1 {
		t.Errorf("after set: told %d times", r.changes)
	}
	if got := r.svc.Secrets(ctx, hdProject); len(got) != 1 || got[0] != hdNew {
		t.Error("after set: the values from before the change are still used")
	}
	r.ok(t, rpc.RoleOwner, "env.unset", hdParams("env.unset", ""), nil)
	r.ok(t, rpc.RoleOwner, "env.restore", hdParams("env.restore", set.Version), nil)
	if r.changes != 3 {
		t.Errorf("after unset and restore: told %d times, want 3", r.changes)
	}

	for _, method := range []string{"env.files", "env.get", "env.reveal", "env.history"} {
		r.ok(t, rpc.RoleOwner, method, hdParams(method, ""), nil)
	}
	missing := hdParams("env.restore", "01J00000000000000000000009")
	if a := r.call(t, rpc.RoleOwner, "env.restore", missing, true); a.code() != "not_found" {
		t.Errorf("an unknown version: code %q", a.code())
	}
	if r.changes != 3 {
		t.Errorf("a read or a failed change told the masker: %d times", r.changes)
	}
}

func TestF22_failedCallsLogNoParams(t *testing.T) {
	r := newHdRig(t, false)
	r.svc.cfg.Audit = readFailingAudit{}
	for _, method := range []string{"env.reveal", "env.set"} {
		if a := r.call(t, rpc.RoleOwner, method, hdParams(method, ""), true); a.code() != "internal" {
			t.Errorf("%s without an audit log: code %q", method, a.code())
		}
	}
	for _, value := range []string{hdOld, hdNew} {
		if strings.Contains(r.log.String(), value) {
			t.Error("the router logged a value")
		}
	}
}

func TestF22_withTheSwitchOffEveryMethodIsUnavailable(t *testing.T) {
	r := newHdRig(t, false)
	r.svc.cfg.Features = feature.New(nil, nil)
	r.router = hdRouter(r, r.svc)
	for _, method := range hdMethods {
		a := r.call(t, rpc.RoleOwner, method, hdParams(method, "01J00000000000000000000009"), true)
		if a.code() != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, a.code())
		}
	}
	if r.changes != 0 || r.auditRows(t) != 0 {
		t.Error("something happened with the switch off")
	}
}
