package member

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// auditRig is a rig whose service has a real audit log, invite service and server
// identity, plus a listener that accepts pairing tokens and serves pair.complete.
type auditRig struct {
	*rig
	invites *invite.Service
	pairURL string
}

func newAuditRig(t *testing.T) *auditRig {
	t.Helper()
	r := newRig(t)
	srv, err := identity.Generate()
	if err != nil {
		t.Fatalf("identity.Generate: %v", err)
	}
	invites := invite.New(invite.Config{DB: r.db, Clock: r.clk, Logger: r.log.Logger()})
	r.svc = New(Config{DB: r.db, Server: srv, Notifier: r.reg, Clock: r.clk, Logger: r.log.Logger(), Invites: invites, Conns: r.reg,
		Push:  func() (PushRegistrar, bool) { return r.push, true },
		Link:  func(token string) (string, error) { return "link:" + token, nil },
		Audit: audit.New(r.db, r.clk)})

	nr, err := noise.NewResponder(noise.ResponderConfig{Static: r.server, ServerID: r.serverID, Devices: r.devs, Tokens: invites, Clock: r.clk})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: r.clk, Logger: r.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	router := rpc.NewRouter(r.log.Logger())
	router.Register("pair.complete", r.svc.PairComplete)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sock, err := conn.Accept(w, req)
		if err != nil {
			return
		}
		_ = r.reg.Serve(r.ctx, sock, conn.LinkDirect, conn.ServeConfig{Responder: resp, Router: router, Callers: r.devs, Logger: r.log.Logger()})
	}))
	t.Cleanup(hs.Close)
	return &auditRig{rig: r, invites: invites, pairURL: "ws" + strings.TrimPrefix(hs.URL, "http")}
}

// token registers a pairing token and its secret part.
func (r *auditRig) token(token string) string {
	r.t.Helper()
	r.sec.Add(r.t, "pair token", token)
	_, secret, _ := strings.Cut(token, ".")
	r.sec.Add(r.t, "pair token secret", secret)
	return token
}

func (r *auditRig) newInvite(req invite.Request) invite.Created {
	r.t.Helper()
	c, err := r.invites.Create(context.Background(), req)
	if err != nil {
		r.t.Fatalf("invite.Create(%s): %v", req.Kind, err)
	}
	r.token(c.Token)
	return c
}

// spki is a fresh P-256 public key in Base64, registered as a secret in both forms.
func (r *auditRig) spki() string {
	r.t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		r.t.Fatalf("P-256 key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		r.t.Fatalf("SPKI: %v", err)
	}
	r.sec.Add(r.t, "public key bytes", string(der))
	return r.sec.Add(r.t, "public key", base64.StdEncoding.EncodeToString(der))
}

// pair runs one pairing over a real connection: the handshake with a fresh invite's token,
// then pair.complete.
func (r *auditRig) pair(req invite.Request, deviceName string) (pairResult, error) {
	r.t.Helper()
	token := r.newInvite(req).Token
	key := newKeypair(r.t)
	r.sec.Add(r.t, "device noise private key", string(key.Private))
	r.sec.Add(r.t, "device noise public key", string(key.Public))
	ctx, cancel := context.WithTimeout(r.ctx, wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{URL: r.pairURL, Static: key, ServerStatic: r.server.Public, ServerID: r.serverID,
		PairToken: token, AppVersion: "1.0.0", Logger: r.log.Logger()})
	if err != nil {
		r.t.Fatalf("pairing handshake: %v", err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	raw, err := c.Call(ctx, "pair.complete", map[string]any{"device_name": deviceName, "platform": "ios",
		"display_name": "Asha", "sign_pubkey": r.spki(), "proof_pubkey": r.spki()}, nil)
	if err != nil {
		return pairResult{}, err
	}
	var res pairResult
	if err := json.Unmarshal(raw, &res); err != nil {
		r.t.Fatalf("pair.complete result: %v", err)
	}
	return res, nil
}

// request is a request from the device d of member, as the router hands it to a handler.
func (r *auditRig) request(member string, d dev, params any) *rpc.Request {
	r.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		r.t.Fatalf("params: %v", err)
	}
	return &rpc.Request{Params: raw, Principal: liveCaller{db: r.db, member: member, deviceID: d.id, role: rpc.RoleOwner}}
}

func (r *auditRig) memberInvite(member string, d dev, params map[string]any) error {
	r.t.Helper()
	res, err := r.svc.MemberInvite(context.Background(), r.request(member, d, params))
	if err == nil {
		out, ok := res.(inviteResult)
		if !ok {
			r.t.Fatalf("member.invite result %T", res)
		}
		r.token(strings.TrimPrefix(out.InviteURI, "link:"))
	}
	return err
}

func (r *auditRig) deviceRevoke(member string, d dev, target string) error {
	r.t.Helper()
	_, err := r.svc.DeviceRevoke(context.Background(), r.request(member, d, map[string]any{"device_id": target}))
	return err
}

type auditRow struct{ member, device, action, target, detail string }

func (r *auditRig) entries() []auditRow {
	r.t.Helper()
	rows, err := r.db.Query(`SELECT coalesce(member_id, ''), coalesce(device_id, ''), action, coalesce(target, ''), detail
		FROM audit_log ORDER BY id`)
	if err != nil {
		r.t.Fatalf("read the audit log: %v", err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var e auditRow
		if err := rows.Scan(&e.member, &e.device, &e.action, &e.target, &e.detail); err != nil {
			r.t.Fatalf("read the audit log: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatalf("read the audit log: %v", err)
	}
	return out
}

func (r *auditRig) wantEntries(want ...auditRow) {
	r.t.Helper()
	if got := r.entries(); !slices.Equal(got, want) {
		r.t.Errorf("audit entries %+v, want %+v", got, want)
	}
}

func (r *auditRig) count(query string) int {
	r.t.Helper()
	var n int
	if err := r.db.QueryRow(query).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// blockAudit makes every insert into audit_log fail.
func (r *auditRig) blockAudit() {
	r.t.Helper()
	if _, err := r.db.Exec(`CREATE TRIGGER block_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'audit blocked'); END`); err != nil {
		r.t.Fatalf("block the audit log: %v", err)
	}
}

func TestF28_A1_pairingLeavesOneEntry(t *testing.T) {
	r := newAuditRig(t)
	res, err := r.pair(invite.Request{Kind: invite.KindOwner}, "Asha's phone")
	if err != nil {
		t.Fatalf("pair.complete: %v", err)
	}
	r.wantEntries(auditRow{res.MemberID, res.DeviceID, "device.pair", "Asha's phone", "{}"})
	r.log.AssertNoSecrets(t)
}

func TestF28_A1_refusedPairingLeavesNoEntry(t *testing.T) {
	r := newAuditRig(t)
	r.member("owner", "Asha")
	_, err := r.pair(invite.Request{Kind: invite.KindOwner}, "second owner")
	var ce *client.CallError
	if !errors.As(err, &ce) || ce.DataCode != "failed_precondition" {
		t.Fatalf("pairing a second owner: %v, want failed_precondition", err)
	}
	r.wantEntries()
}

// A pairing whose connection cannot be promoted is removed again, its entry included.
func TestF28_A1_undonePairingLeavesNoEntry(t *testing.T) {
	r := newAuditRig(t)
	inv := r.newInvite(invite.Request{Kind: invite.KindOwner})
	if code, err := r.invites.Redeem(context.Background(), inv.Token); err != nil || code != "" {
		t.Fatalf("Redeem: %q, %v", code, err)
	}
	sign, errSign := p256(r.spki())
	proof, errProof := p256(r.spki())
	if err := errors.Join(errSign, errProof); err != nil {
		t.Fatalf("keys: %v", err)
	}
	c, err := r.svc.store(context.Background(), inv.ID, newKeypair(t).Public, sign, proof, pairParams{DeviceName: "phone", Platform: "ios"})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	r.wantEntries(auditRow{c.memberID, c.deviceID, "device.pair", "phone", "{}"})
	r.svc.undo(context.Background(), c)
	r.wantEntries()
	if n := r.count(`SELECT count(*) FROM devices`); n != 0 {
		t.Errorf("%d devices after undo, want none", n)
	}
}

func TestF28_A1_memberInviteLeavesOneEntry(t *testing.T) {
	r := newAuditRig(t)
	owner := r.member("owner", "Asha")
	d := r.device(owner, "")
	if err := r.memberInvite(owner, d, map[string]any{"role": "viewer"}); err != nil {
		t.Fatalf("member.invite: %v", err)
	}
	r.wantEntries(auditRow{owner, d.id, "member.invite", "viewer", "{}"})
	r.log.AssertNoSecrets(t)
}

func TestF28_A1_refusedMemberInviteLeavesNoEntry(t *testing.T) {
	r := newAuditRig(t)
	owner := r.member("owner", "Asha")
	d := r.device(owner, "")
	if err := r.memberInvite(owner, d, map[string]any{"role": "admin", "project_ids": []string{r.ids.ULID()}}); !errors.Is(err, errAdminProjects) {
		t.Errorf("admin invite with projects: %v, want errAdminProjects", err)
	}
	if err := r.memberInvite(owner, d, map[string]any{"role": "member", "project_ids": []string{r.ids.ULID()}}); !errors.Is(err, errNoProject) {
		t.Errorf("invite with an unknown project: %v, want errNoProject", err)
	}
	for i := 1; i < maxMembers; i++ {
		r.member("member", fmt.Sprintf("Member %d", i))
	}
	if err := r.memberInvite(owner, d, map[string]any{"role": "member"}); !errors.Is(err, errMembers) {
		t.Errorf("invite at the member limit: %v, want errMembers", err)
	}
	r.wantEntries()
}

func TestF28_A1_deviceRevokeLeavesOneEntry(t *testing.T) {
	r := newAuditRig(t)
	owner := r.member("owner", "Asha")
	acting := r.device(owner, "")
	target := r.device(owner, "")
	if err := r.deviceRevoke(owner, acting, target.id); err != nil {
		t.Fatalf("device.revoke: %v", err)
	}
	want := auditRow{owner, acting.id, "device.revoke", "phone", "{}"}
	r.wantEntries(want)
	wantDenied(t, r.deviceRevoke(owner, acting, target.id), "already revoked device")
	wantDenied(t, r.deviceRevoke(owner, acting, r.ids.ULID()), "unknown device")
	r.wantEntries(want)
	r.log.AssertNoSecrets(t)
}

func TestF28_B_failedAuditWriteStopsPairing(t *testing.T) {
	r := newAuditRig(t)
	r.blockAudit()
	if _, err := r.pair(invite.Request{Kind: invite.KindOwner}, "phone"); err == nil {
		t.Fatal("pair.complete succeeded without its audit entry")
	}
	for _, table := range []string{"members", "devices", "project_access", "audit_log"} {
		if n := r.count(`SELECT count(*) FROM ` + table); n != 0 {
			t.Errorf("%d rows in %s after a failed pairing, want none", n, table)
		}
	}
	r.log.AssertNoSecrets(t)
}

func TestF28_B_failedAuditWriteStopsMemberInvite(t *testing.T) {
	r := newAuditRig(t)
	owner := r.member("owner", "Asha")
	d := r.device(owner, "")
	r.blockAudit()
	if err := r.memberInvite(owner, d, map[string]any{"role": "member"}); err == nil {
		t.Fatal("member.invite succeeded without its audit entry")
	}
	if n := r.count(`SELECT count(*) FROM invites`); n != 0 {
		t.Errorf("%d invites after a failed member.invite, want none", n)
	}
	r.wantEntries()
	r.log.AssertNoSecrets(t)
}

func TestF28_B_failedAuditWriteStopsDeviceRevoke(t *testing.T) {
	r := newAuditRig(t)
	owner := r.member("owner", "Asha")
	acting := r.device(owner, "")
	target := r.device(owner, "pr_"+r.ids.ULID())
	r.blockAudit()
	if err := r.deviceRevoke(owner, acting, target.id); err == nil {
		t.Fatal("device.revoke succeeded without its audit entry")
	}
	if r.revokedAt(target.id).Valid {
		t.Error("the device is revoked although its audit entry failed")
	}
	if got := r.push.deleted(); len(got) != 0 {
		t.Errorf("PushRegistrar.Delete called %d times after a failed revoke, want none", len(got))
	}
	r.wantEntries()
	r.log.AssertNoSecrets(t)
}

func TestF28_A2_noTokenOrKeyInTheAuditLog(t *testing.T) {
	r := newAuditRig(t)
	res, err := r.pair(invite.Request{Kind: invite.KindOwner}, "phone")
	if err != nil {
		t.Fatalf("pair.complete: %v", err)
	}
	acting := dev{id: res.DeviceID}
	if err := r.memberInvite(res.MemberID, acting, map[string]any{"role": "member"}); err != nil {
		t.Fatalf("member.invite: %v", err)
	}
	target := r.device(res.MemberID, "")
	if err := r.deviceRevoke(res.MemberID, acting, target.id); err != nil {
		t.Fatalf("device.revoke: %v", err)
	}
	got := r.entries()
	if len(got) != 3 {
		t.Fatalf("%d audit entries, want 3", len(got))
	}
	r.sec.AssertAbsent(t, "audit log", fmt.Appendf(nil, "%q", got))
	r.log.AssertNoSecrets(t)
}
