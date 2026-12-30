package daemon_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// S31 (F-06, Go leg of pairing): pair.complete through a started daemon. The contract the
// tests rely on, besides the S27b core contract described in wire_core_test.go:
//
//   - exactly one module is registered at daemon.OrderMember (wire_member.go). Started
//     with the core and audit modules it provides the noise.PairTokens service the core
//     handshake looks up at call time, so tokens from internal/invite open pairing
//     connections, and it registers pair.complete on the router;
//   - the app side is the Go reference client (internal/transport/client) holding a real
//     pair token; once pair.complete succeeds the same connection is the new device's.
//
// PAIR-EDGES (adopted): display_name defaults to the device name; a second owner, in
// sequence or in a race, is failed_precondition; re-pairing with a revoked Noise key is
// invalid_argument; limits are resource_exhausted counted on active rows (25 members, 10
// devices per member); last_seen_at is set at accept; each successful pairing writes one
// device.pair audit row, a refused one writes none.

const pairComplete = "pair.complete"

// memberModule is the one module wire_member.go registers.
func memberModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderMember {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderMember, want exactly 1 (the member module of wire_member.go)", len(found))
	}
	return found[0]
}

// auditModule is the one module wire_audit.go registers; the member module needs its recorder.
func auditModule(t *testing.T) daemon.Module {
	t.Helper()
	return moduleAt(t, daemon.OrderAudit, "the audit module of wire_audit.go")
}

// pairRig is a started daemon (core, audit and member modules, loopback listener) plus an
// invite service on the same database for minting real pairing tokens.
type pairRig struct {
	*coreRun
	invites *invite.Service
	ids     *id.Generator
	secrets *testkit.Secrets
}

func startPairing(t *testing.T) *pairRig {
	t.Helper()
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), auditModule(t), memberModule(t), r.listener()})
	var once sync.Once
	var stopErr error
	r.stop = func() error {
		once.Do(func() { stopErr = stop() })
		return stopErr
	}
	t.Cleanup(func() { _ = r.stop() })
	return &pairRig{
		coreRun: r,
		invites: invite.New(invite.Config{DB: r.db, Clock: clock.Real{}}),
		ids:     id.NewGenerator(time.Now),
		secrets: testkit.NewSecrets(),
	}
}

// newInvite stores an invite and returns its token, registered as a secret.
func (r *pairRig) newInvite(t *testing.T, req invite.Request) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := r.invites.Create(ctx, req)
	if err != nil {
		t.Fatalf("invite.Create(%s): %v", req.Kind, err)
	}
	r.secrets.Add(t, "pair token", c.Token)
	_, secret, _ := strings.Cut(c.Token, ".")
	r.secrets.Add(t, "pair token secret", secret)
	return c.Token
}

// pairApp is the app side of one pairing connection.
type pairApp struct {
	c     *client.Client
	key   noise.Keypair
	sign  string // Base64 SPKI
	proof string // Base64 SPKI
}

func (r *pairRig) dialPairing(t *testing.T, token string, key noise.Keypair, appVersion string) *pairApp {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		URL: r.url, Static: key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(),
		PairToken: token, AppVersion: appVersion, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("pairing handshake with a fresh invite token: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &pairApp{
		c: c, key: key,
		sign:  r.secrets.Add(t, "sign spki", p256SPKI(t)),
		proof: r.secrets.Add(t, "proof spki", p256SPKI(t)),
	}
}

// dialDevice opens a normal device connection with the paired device's own key.
func (r *pairRig) dialDevice(t *testing.T, key noise.Keypair, deviceID string) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		URL: r.url, Static: key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(),
		DeviceID: deviceID, AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("handshake of the paired device with its own key: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// call is safe from any goroutine: it reports through its error only.
func call(c *client.Client, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return c.Call(ctx, method, params, nil)
}

// complete calls pair.complete; over replaces params, a nil value removes one.
func (a *pairApp) complete(over map[string]any) (json.RawMessage, error) {
	p := map[string]any{
		"device_name": "Asha's Pixel", "platform": "ios",
		"sign_pubkey": a.sign, "proof_pubkey": a.proof, "display_name": "Asha",
	}
	for k, v := range over {
		if v == nil {
			delete(p, k)
		} else {
			p[k] = v
		}
	}
	return call(a.c, pairComplete, p)
}

type pairResult struct {
	MemberID   string `json:"member_id"`
	DeviceID   string `json:"device_id"`
	Role       string `json:"role"`
	DeviceCert string `json:"device_cert"`
}

func (a *pairApp) mustComplete(t *testing.T, over map[string]any) pairResult {
	t.Helper()
	raw, err := a.complete(over)
	if err != nil {
		t.Fatalf("pair.complete: %v (code %q)", err, callCode(err))
	}
	if err := coreSchemas(t).Validate("pair.complete.result", raw); err != nil {
		t.Fatalf("pair.complete result fails its schema: %v", err)
	}
	var res pairResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func callCode(err error) string {
	var ce *client.CallError
	if errors.As(err, &ce) {
		return ce.DataCode
	}
	if err != nil {
		return "not a call error: " + err.Error()
	}
	return ""
}

type helloMember struct {
	Member struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"member"`
}

func mustHello(t *testing.T, c *client.Client, what string) helloMember {
	t.Helper()
	raw, err := call(c, "hello", map[string]any{})
	if err != nil {
		t.Fatalf("hello %s: %v (code %q)", what, err, callCode(err))
	}
	var h helloMember
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

// expectStillPairing checks that the connection was not promoted: hello is unauthenticated.
func expectStillPairing(t *testing.T, a *pairApp, what string) {
	t.Helper()
	if _, err := call(a.c, "hello", map[string]any{}); callCode(err) != "unauthenticated" {
		t.Errorf("hello %s: code %q, want unauthenticated (still a pairing connection)", what, callCode(err))
	}
}

func (r *pairRig) pairOwner(t *testing.T) (*pairApp, pairResult) {
	t.Helper()
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	return a, a.mustComplete(t, nil)
}

func (r *pairRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

type rowCounts struct{ members, devices, access, audit int }

func (r *pairRig) counts(t *testing.T) rowCounts {
	t.Helper()
	return rowCounts{
		members: r.count(t, `SELECT count(*) FROM members`),
		devices: r.count(t, `SELECT count(*) FROM devices`),
		access:  r.count(t, `SELECT count(*) FROM project_access`),
		audit:   r.count(t, `SELECT count(*) FROM audit_log`),
	}
}

func (r *pairRig) addMember(role string, removed bool) string {
	mid := r.ids.ULID()
	var removedAt any
	if removed {
		removedAt = time.Now().UnixMilli()
	}
	r.exec(`INSERT INTO members (id, display_name, role, created_at, removed_at) VALUES (?, ?, ?, ?, ?)`,
		mid, "Member "+mid[20:], role, time.Now().UnixMilli(), removedAt)
	return mid
}

func (r *pairRig) insertDevice(t *testing.T, memberID string, noisePub []byte, revoked bool) string {
	t.Helper()
	did := r.ids.ULID()
	var revokedAt any
	if revoked {
		revokedAt = time.Now().UnixMilli()
	}
	spki := mustB64(t, p256SPKI(t))
	r.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at, revoked_at)
		VALUES (?, ?, 'Old phone', 'android', ?, ?, ?, ?, ?)`, did, memberID, noisePub, spki, spki, time.Now().UnixMilli(), revokedAt)
	return did
}

func (r *pairRig) insertProject(slug string) string {
	pid := r.ids.ULID()
	r.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, ?, ?, 'main', ?)`,
		pid, slug, slug, filepath.Join(r.l.Data, "work", slug), time.Now().UnixMilli())
	return pid
}

// p256SPKI is a throwaway P-256 public key as 91-byte SPKI DER in Base64.
func p256SPKI(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(der) != 91 {
		t.Fatalf("P-256 SPKI is %d bytes, want 91", len(der))
	}
	return base64.StdEncoding.EncodeToString(der)
}

// offCurveSPKI has the P-256 SPKI header and the schema's Base64 shape, but its point
// (0, 0) is not on the curve: only a real key check refuses it.
func offCurveSPKI(t *testing.T) string {
	t.Helper()
	der := mustB64(t, p256SPKI(t))
	clear(der[27:])
	return base64.StdEncoding.EncodeToString(der)
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestF06_A1_pairTokenThenPairCompleteThenSameConnectionIsTheDevice(t *testing.T) {
	r := startPairing(t)
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	expectStillPairing(t, a, "before pair.complete")

	res := a.mustComplete(t, nil)
	if res.Role != "owner" {
		t.Errorf("pair.complete on a fresh server: role %q, want owner", res.Role)
	}
	h := mustHello(t, a.c, "on the same connection after pair.complete")
	if h.Member.ID != res.MemberID || h.Member.Role != "owner" {
		t.Errorf("hello after pair.complete: member %q role %q, want %q owner", h.Member.ID, h.Member.Role, res.MemberID)
	}
	if _, err := a.complete(nil); callCode(err) != "permission_denied" {
		t.Errorf("pair.complete again on the promoted connection: code %q, want permission_denied", callCode(err))
	}
	if n := r.count(t, `SELECT count(*) FROM members WHERE role = 'owner' AND removed_at IS NULL`); n != 1 {
		t.Errorf("%d owners after the first pairing, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`, res.MemberID); n != 1 {
		t.Errorf("the owner has %d devices, want 1", n)
	}
}

func TestF06_B_ownerInvitePairCompleteCreatesOwnerMemberAndDevice(t *testing.T) {
	r := startPairing(t)
	a, res := r.pairOwner(t)

	var name, role string
	if err := r.db.QueryRow(`SELECT display_name, role FROM members WHERE id = ? AND removed_at IS NULL`, res.MemberID).Scan(&name, &role); err != nil {
		t.Fatalf("member row of the result: %v", err)
	}
	if name != "Asha" || role != "owner" {
		t.Errorf("member row: display_name %q role %q, want Asha owner", name, role)
	}
	var member, dname, platform string
	var noisePub, sign, proof []byte
	if err := r.db.QueryRow(`SELECT member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey
		FROM devices WHERE id = ? AND revoked_at IS NULL`, res.DeviceID).Scan(&member, &dname, &platform, &noisePub, &sign, &proof); err != nil {
		t.Fatalf("device row of the result: %v", err)
	}
	if member != res.MemberID || dname != "Asha's Pixel" || platform != "ios" {
		t.Errorf("device row: member %q name %q platform %q, want %q, Asha's Pixel, ios", member, dname, platform, res.MemberID)
	}
	if !bytes.Equal(noisePub, a.key.Public) {
		t.Error("devices.noise_pubkey is not the pairing handshake's remote static key")
	}
	if !bytes.Equal(sign, mustB64(t, a.sign)) || !bytes.Equal(proof, mustB64(t, a.proof)) {
		t.Error("devices.sign_pubkey or proof_pubkey is not the SPKI DER from the params")
	}
	if got, want := r.counts(t), (rowCounts{members: 1, devices: 1, audit: 1}); got != want {
		t.Errorf("rows after the owner pairing %+v, want %+v (no project_access, one device.pair audit row)", got, want)
	}
	if n := r.count(t, `SELECT count(*) FROM invites WHERE kind = 'owner' AND used_at IS NULL`); n != 0 {
		t.Errorf("%d unused owner invites after pairing, want 0", n)
	}

	c := r.dialDevice(t, a.key, res.DeviceID)
	if h := mustHello(t, c, "on a new connection of the paired device"); h.Member.ID != res.MemberID {
		t.Errorf("hello as the paired device: member %q, want %q", h.Member.ID, res.MemberID)
	}
}

func TestF06_B_displayNameDefaultsToDeviceName(t *testing.T) {
	r := startPairing(t)
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	res := a.mustComplete(t, map[string]any{"display_name": nil, "device_name": "Ravi's iPhone"})
	var name string
	if err := r.db.QueryRow(`SELECT display_name FROM members WHERE id = ?`, res.MemberID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "Ravi's iPhone" {
		t.Errorf("display_name without the param: %q, want the device name", name)
	}
}

func TestF06_B_memberInviteCreatesMemberWithProjectAccessRowsAndRole(t *testing.T) {
	r := startPairing(t)
	_, owner := r.pairOwner(t)
	p1, p2 := r.insertProject("api"), r.insertProject("web")
	r.insertProject("ops") // not in the invite
	tok := r.newInvite(t, invite.Request{Kind: invite.KindMember, Role: "viewer", ProjectIDs: []string{p1, p2}, CreatedBy: owner.MemberID})
	b := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0")
	res := b.mustComplete(t, map[string]any{"display_name": "Ravi", "device_name": "Ravi's iPhone"})

	if res.Role != "viewer" || res.MemberID == owner.MemberID {
		t.Fatalf("pair.complete with a viewer invite: member %q role %q, want a new viewer", res.MemberID, res.Role)
	}
	var name, role string
	if err := r.db.QueryRow(`SELECT display_name, role FROM members WHERE id = ? AND removed_at IS NULL`, res.MemberID).Scan(&name, &role); err != nil {
		t.Fatalf("member row: %v", err)
	}
	if name != "Ravi" || role != "viewer" {
		t.Errorf("member row: %q %q, want Ravi viewer", name, role)
	}
	rows, err := r.db.Query(`SELECT project_id FROM project_access WHERE member_id = ?`, res.MemberID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	rows.Close()
	want := []string{p1, p2}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("project_access of the new member %v, want %v", got, want)
	}
	var devMember string
	if err := r.db.QueryRow(`SELECT member_id FROM devices WHERE id = ?`, res.DeviceID).Scan(&devMember); err != nil || devMember != res.MemberID {
		t.Errorf("device row member %q (%v), want %q", devMember, err, res.MemberID)
	}
	if h := mustHello(t, b.c, "as the new member"); h.Member.Role != "viewer" {
		t.Errorf("hello as the new member: role %q, want viewer", h.Member.Role)
	}
}

func TestF06_B_deviceInviteAttachesToInviteMember(t *testing.T) {
	r := startPairing(t)
	_, owner := r.pairOwner(t)
	tok := r.newInvite(t, invite.Request{Kind: invite.KindDevice, MemberID: owner.MemberID, CreatedBy: owner.MemberID})
	b := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0")
	res := b.mustComplete(t, map[string]any{"display_name": nil, "device_name": "Asha's Mac", "platform": "macos"})

	if res.MemberID != owner.MemberID || res.Role != "owner" || res.DeviceID == owner.DeviceID {
		t.Errorf("device invite: member %q role %q device %q, want the owner's member, owner, a new device", res.MemberID, res.Role, res.DeviceID)
	}
	if n := r.count(t, `SELECT count(*) FROM members`); n != 1 {
		t.Errorf("%d members after a device invite, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`, owner.MemberID); n != 2 {
		t.Errorf("the owner has %d devices, want 2", n)
	}
}

func TestF06_B_lastSeenAndAppVersionSetAtHandshakeAccept(t *testing.T) {
	r := startPairing(t)
	before := time.Now().UnixMilli()
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "2.7.1")
	res := a.mustComplete(t, nil)
	after := time.Now().UnixMilli()

	var ver sql.NullString
	var seen sql.NullInt64
	if err := r.db.QueryRow(`SELECT app_version, last_seen_at FROM devices WHERE id = ?`, res.DeviceID).Scan(&ver, &seen); err != nil {
		t.Fatal(err)
	}
	if !ver.Valid || ver.String != "2.7.1" {
		t.Errorf("devices.app_version %v, want the handshake's app.version 2.7.1", ver)
	}
	if !seen.Valid || seen.Int64 < before || seen.Int64 > after {
		t.Errorf("devices.last_seen_at %v, want set between %d and %d", seen, before, after)
	}
}

func TestF06_B_deviceCertIs305BytesAndVerifies(t *testing.T) {
	r := startPairing(t)
	a, res := r.pairOwner(t)
	cert := mustB64(t, res.DeviceCert)
	if len(cert) != 305 {
		t.Fatalf("device_cert is %d bytes, want 305", len(cert))
	}
	d, err := identity.VerifyCertificate(r.srv.SignPublic(), cert)
	if err != nil {
		t.Fatalf("device_cert does not verify against the server signing key: %v", err)
	}
	if d.ID != res.DeviceID || !bytes.Equal(d.NoisePublic, a.key.Public) ||
		!bytes.Equal(d.SignPublic, mustB64(t, a.sign)) || !bytes.Equal(d.ProofPublic, mustB64(t, a.proof)) {
		t.Error("device_cert fields are not the device id, the handshake Noise key and the two SPKI keys")
	}
}

func TestF06_B_spkiValidatedBeforeInsert(t *testing.T) {
	for _, which := range []string{"sign_pubkey", "proof_pubkey"} {
		t.Run(which, func(t *testing.T) {
			r := startPairing(t)
			a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
			if _, err := a.complete(map[string]any{which: offCurveSPKI(t)}); callCode(err) != "invalid_argument" {
				t.Errorf("%s off the curve: code %q, want invalid_argument", which, callCode(err))
			}
			if got := r.counts(t); got != (rowCounts{}) {
				t.Errorf("rows after a refused key %+v, want none", got)
			}
			expectStillPairing(t, a, "after a refused key")
		})
	}
}

func TestF06_B_noDeviceRowOnAnyFailurePath(t *testing.T) {
	owner := invite.Request{Kind: invite.KindOwner}
	cases := []struct {
		name  string
		setup func(t *testing.T, r *pairRig) (token string, key noise.Keypair, over map[string]any)
		want  string
	}{
		{"sign key off the curve", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			return r.newInvite(t, owner), coreDeviceKey(t), map[string]any{"sign_pubkey": offCurveSPKI(t)}
		}, "invalid_argument"},
		{"proof key off the curve", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			return r.newInvite(t, owner), coreDeviceKey(t), map[string]any{"proof_pubkey": offCurveSPKI(t)}
		}, "invalid_argument"},
		{"second owner", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			r.pairOwner(t)
			return r.newInvite(t, owner), coreDeviceKey(t), nil
		}, "failed_precondition"},
		{"member limit", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			by := r.addMember("owner", false)
			for range 23 {
				r.addMember("member", false)
			}
			r.addMember("member", true)
			tok := r.newInvite(t, invite.Request{Kind: invite.KindMember, Role: "member", CreatedBy: by})
			r.addMember("member", false) // 25 active now
			return tok, coreDeviceKey(t), nil
		}, "resource_exhausted"},
		{"device limit", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			m := r.addMember("owner", false)
			for range 9 {
				r.insertDevice(t, m, coreDeviceKey(t).Public, false)
			}
			r.insertDevice(t, m, coreDeviceKey(t).Public, true)
			tok := r.newInvite(t, invite.Request{Kind: invite.KindDevice, MemberID: m, CreatedBy: m})
			r.insertDevice(t, m, coreDeviceKey(t).Public, false) // 10 active now
			return tok, coreDeviceKey(t), map[string]any{"display_name": nil}
		}, "resource_exhausted"},
		{"revoked noise key", func(t *testing.T, r *pairRig) (string, noise.Keypair, map[string]any) {
			by := r.addMember("owner", false)
			key := coreDeviceKey(t)
			r.insertDevice(t, by, key.Public, true)
			return r.newInvite(t, invite.Request{Kind: invite.KindMember, Role: "member", CreatedBy: by}), key, nil
		}, "invalid_argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := startPairing(t)
			tok, key, over := tc.setup(t, r)
			a := r.dialPairing(t, tok, key, "1.0.0")
			before := r.counts(t)
			if _, err := a.complete(over); callCode(err) != tc.want {
				t.Errorf("pair.complete: code %q, want %s", callCode(err), tc.want)
			}
			if after := r.counts(t); after != before {
				t.Errorf("rows changed by a failed pair.complete: %+v -> %+v", before, after)
			}
			expectStillPairing(t, a, "after a failed pair.complete")
		})
	}
}

func TestF06_B_limits25MembersAnd10ActiveDevicesResourceExhausted(t *testing.T) {
	t.Run("members", func(t *testing.T) {
		r := startPairing(t)
		by := r.addMember("owner", false)
		for range 23 {
			r.addMember("member", false)
		}
		for range 3 {
			r.addMember("viewer", true) // removed members do not count
		}
		req := invite.Request{Kind: invite.KindMember, Role: "member", CreatedBy: by}
		a := r.dialPairing(t, r.newInvite(t, req), coreDeviceKey(t), "1.0.0")
		b := r.dialPairing(t, r.newInvite(t, req), coreDeviceKey(t), "1.0.0")
		a.mustComplete(t, map[string]any{"display_name": "Twenty-five"})
		if _, err := b.complete(map[string]any{"display_name": "Twenty-six"}); callCode(err) != "resource_exhausted" {
			t.Errorf("the 26th active member: code %q, want resource_exhausted", callCode(err))
		}
		if n := r.count(t, `SELECT count(*) FROM members WHERE removed_at IS NULL`); n != 25 {
			t.Errorf("%d active members, want 25", n)
		}
	})
	t.Run("devices", func(t *testing.T) {
		r := startPairing(t)
		m := r.addMember("member", false)
		for range 8 {
			r.insertDevice(t, m, coreDeviceKey(t).Public, false)
		}
		for range 3 {
			r.insertDevice(t, m, coreDeviceKey(t).Public, true) // revoked devices do not count
		}
		req := invite.Request{Kind: invite.KindDevice, MemberID: m, CreatedBy: m}
		a := r.dialPairing(t, r.newInvite(t, req), coreDeviceKey(t), "1.0.0")
		b := r.dialPairing(t, r.newInvite(t, req), coreDeviceKey(t), "1.0.0")
		c := r.dialPairing(t, r.newInvite(t, req), coreDeviceKey(t), "1.0.0")
		a.mustComplete(t, map[string]any{"display_name": nil})
		b.mustComplete(t, map[string]any{"display_name": nil})
		if _, err := c.complete(map[string]any{"display_name": nil}); callCode(err) != "resource_exhausted" {
			t.Errorf("the 11th active device: code %q, want resource_exhausted", callCode(err))
		}
		if n := r.count(t, `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`, m); n != 10 {
			t.Errorf("%d active devices, want 10", n)
		}
	})
}

// removalsModule is the module wire_member.go registers to finish pending removals.
func removalsModule(t *testing.T) daemon.Module {
	t.Helper()
	i := slices.IndexFunc(daemon.Registered(), func(m daemon.Module) bool { return m.Name == "member-removals" })
	if i < 0 {
		t.Fatal("the member-removals module is not registered")
	}
	return daemon.Registered()[i]
}

// startRemoval is startPairing with the given config.json and more modules.
func startRemoval(t *testing.T, config string, more ...daemon.Module) *pairRig {
	t.Helper()
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	if err := os.WriteFile(l.Config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	mods := append([]daemon.Module{coreModule(t), auditModule(t), memberModule(t), r.listener()}, more...)
	stop := startDaemon(t, coreOpts(l), mods)
	t.Cleanup(func() { _ = stop() })
	r.stop = stop
	return &pairRig{
		coreRun: r,
		invites: invite.New(invite.Config{DB: r.db, Clock: clock.Real{}}),
		ids:     id.NewGenerator(time.Now),
		secrets: testkit.NewSecrets(),
	}
}

func TestF27_removalClosesTheMembersShellAndActionOnly(t *testing.T) {
	// The terminal manager of the daemon, over processes that are not real.
	spawner := terminal.NewFakeSpawner()
	var terms *terminal.Manager
	fake := daemon.Module{Name: "terminal-fake", Order: daemon.OrderTerminal, Init: func(d *daemon.Deps) error {
		db, ok := daemon.Lookup[*sql.DB](d)
		if !ok {
			return errors.New("no database")
		}
		m, err := terminal.New(terminal.Config{DB: db, Spawner: spawner})
		if err != nil {
			return err
		}
		d.OnStop(func() error { return m.Shutdown(context.Background()) })
		terms = m
		return daemon.Provide(d, m)
	}}
	r := startRemoval(t, `{"features":["teams"]}`, fake)
	app, owner := r.pairOwner(t)
	member := r.joinMember(t, "member", "Max", nil, owner.MemberID)

	open := func(memberID string, kind terminal.Kind) string {
		req := terminal.OpenRequest{Kind: kind, Cwd: t.TempDir(), Cols: 80, Rows: 24}
		if kind != terminal.KindShell {
			req.Argv = []string{"tool"}
		}
		info, err := terms.Open(context.Background(), terminal.Caller{MemberID: memberID, Role: rpc.RoleMember}, req)
		if err != nil {
			t.Fatalf("open a %s terminal: %v", kind, err)
		}
		return info.ID
	}
	open(member.res.MemberID, terminal.KindShell)  // process 0
	open(member.res.MemberID, terminal.KindAction) // process 1
	open(owner.MemberID, terminal.KindShell)       // process 2
	open(owner.MemberID, terminal.KindAction)      // process 3

	folder := filepath.Join(r.l.Data, "members", member.res.MemberID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := call(app.c, "member.remove", map[string]any{"member_id": member.res.MemberID}); err != nil {
		t.Fatalf("member.remove: %v (code %q)", err, callCode(err))
	}
	for i, want := range []bool{true, true, false, false} {
		if got := spawner.Proc(i).Exited(); got != want {
			t.Errorf("process %d ended: %v, want %v", i, got, want)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM terminals WHERE member_id = ? AND state = 'running'`, member.res.MemberID); n != 0 {
		t.Errorf("%d terminals of the removed member still run", n)
	}
	if n := r.count(t, `SELECT count(*) FROM terminals WHERE member_id = ? AND state = 'running'`, owner.MemberID); n != 2 {
		t.Errorf("%d terminals of the owner run, want 2", n)
	}
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the member folder is still there: %v", err)
	}
	if n := r.count(t, `SELECT count(*) FROM meta WHERE key = ?`, "member_removal:"+member.res.MemberID); n != 0 {
		t.Error("the removal is still pending")
	}
}

func TestF27_pendingRemovalIsFinishedAtStartOnlyWithTeamsOn(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		pending      int
	}{
		{"teams on", `{"features":["teams"]}`, 0},
		{"teams off", `{"features":[]}`, 1},
		{"no list", `{}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const removed = "01J9ZX3K8Q4V7M2N5B6C1D0E8Z"
			var folder string
			// What a run that died after the mark left behind.
			seed := daemon.Module{Name: "removal-seed", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
				db, ok := daemon.Lookup[*sql.DB](d)
				if !ok {
					return errors.New("no database")
				}
				_, err1 := db.Exec(`INSERT INTO members (id, display_name, role, created_at, removed_at) VALUES (?, 'Max', 'member', 1, 2)`, removed)
				_, err2 := db.Exec(`INSERT INTO meta (key, value) VALUES (?, '')`, "member_removal:"+removed)
				folder = filepath.Join(d.Layout.Data, "members", removed)
				return errors.Join(err1, err2, os.MkdirAll(folder, 0o700))
			}}
			r := startRemoval(t, tc.config, seed, removalsModule(t))
			if n := r.count(t, `SELECT count(*) FROM meta WHERE key = ?`, "member_removal:"+removed); n != tc.pending {
				t.Errorf("%d pending removals, want %d", n, tc.pending)
			}
			if _, err := os.Stat(folder); errors.Is(err, fs.ErrNotExist) != (tc.pending == 0) {
				t.Errorf("the member folder: %v", err)
			}
		})
	}
}

// raceComplete runs pair.complete on every app at once and returns the errors.
func raceComplete(apps []*pairApp, over map[string]any) []error {
	errs := make([]error, len(apps))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, a := range apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = a.complete(over)
		}()
	}
	close(start)
	wg.Wait()
	return errs
}

func TestF06_B_ownerUniquenessUnderRace(t *testing.T) {
	r := startPairing(t)
	apps := make([]*pairApp, 4)
	for i := range apps { // each owner invite is burned by its handshake before the next is made
		apps[i] = r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	}
	ok := 0
	for i, err := range raceComplete(apps, nil) {
		switch {
		case err == nil:
			ok++
		case callCode(err) != "failed_precondition":
			t.Errorf("racing owner pairing %d: code %q, want failed_precondition", i, callCode(err))
		}
	}
	if ok != 1 {
		t.Errorf("%d racing owner pairings succeeded, want exactly 1", ok)
	}
	if got, want := r.counts(t), (rowCounts{members: 1, devices: 1, audit: 1}); got != want {
		t.Errorf("rows after the race %+v, want %+v", got, want)
	}
}

func TestF06_B_concurrentPairCompleteOnOneConnectionCreatesOneDevice(t *testing.T) {
	r := startPairing(t)
	_, owner := r.pairOwner(t)
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindMember, Role: "member", CreatedBy: owner.MemberID}), coreDeviceKey(t), "1.0.0")
	ok := 0
	for _, err := range raceComplete([]*pairApp{a, a, a, a}, map[string]any{"display_name": "Ravi"}) {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Errorf("%d concurrent pair.complete calls on one pairing connection succeeded, want exactly 1", ok)
	}
	if got, want := r.counts(t), (rowCounts{members: 2, devices: 2, audit: 2}); got != want {
		t.Errorf("rows after concurrent pair.complete %+v, want %+v", got, want)
	}
	if n := r.count(t, `SELECT count(*) FROM devices WHERE noise_pubkey = ?`, a.key.Public); n != 1 {
		t.Errorf("%d device rows hold the connection's Noise key, want 1", n)
	}
}

func TestF06_B_pairingNeverLogsTokenKeysOrCertificate(t *testing.T) {
	r := startPairing(t)
	_, res := r.pairOwner(t)
	r.secrets.Add(t, "device cert", res.DeviceCert)
	b := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	if _, err := b.complete(nil); err == nil {
		t.Error("a second owner pairing succeeded")
	}
	if err := r.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	data, err := os.ReadFile(r.l.Log)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	r.secrets.AssertAbsent(t, "daemon log", data)
}
