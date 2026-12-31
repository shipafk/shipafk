package daemon_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// S33 (F-06 devices and members over RPC): device.invite, device.list, device.revoke,
// member.list and member.invite through a started daemon, over real loopback sockets with
// the Go reference client (S21). Contract beyond wire_member_test.go:
//
//   - the member module registers the handlers through router.Register only; the
//     generated table decides roles (device.* viewer, member.* admin), the handlers add
//     the SPEC 4.6 object rules (own devices only; PAIR-EDGES: self-revoke allowed,
//     foreign device permission_denied);
//   - device.revoke stores revoked_at, emits device.revoked (EVENT-AUDIENCE: the device
//     plus admins), closes every live connection of the device through the registry
//     before it answers, and asks the member.PushRegistrar found in the service registry
//     (provided here by a fake at OrderPush, by the push module from S41) to delete the
//     device's push registration;
//   - invite_uri is the PROTOCOL 2.5 pairing string; device invites live 5 minutes,
//     member invites 24 hours (PAIR-EDGES); member.invite takes project_ids only for the
//     member and viewer roles; limits are resource_exhausted.
//
// member.update and member.remove are F-27 (M6) per the S33 slice notes: not tested here.

const (
	gone       = 2 * time.Second // a revoked device's connection is closed within this
	fiveMinMs  = int64(5 * time.Minute / time.Millisecond)
	oneDayMs   = int64(24 * time.Hour / time.Millisecond)
	unknownULD = "01J9ZX3K8Q4V7M2N5B6C1D0E8Z"
)

// fakePush records the push registrations the daemon asks to delete.
type fakePush struct {
	mu  sync.Mutex
	ids []string
}

func (f *fakePush) Delete(_ context.Context, pushRegID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = append(f.ids, pushRegID)
	return nil
}

func (f *fakePush) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ids)
}

// startMembers is startPairing plus a fake member.PushRegistrar provided at OrderPush.
func startMembers(t *testing.T) (*pairRig, *fakePush) {
	t.Helper()
	push := &fakePush{}
	pm := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		return daemon.Provide[member.PushRegistrar](d, push)
	}}
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), auditModule(t), memberModule(t), pm, r.listener()})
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
	}, push
}

// paired is a paired device whose pairing connection is now its device connection.
type paired struct {
	app *pairApp
	res pairResult
}

func (p paired) c() *client.Client { return p.app.c }

func (r *pairRig) owner(t *testing.T) paired {
	t.Helper()
	a, res := r.pairOwner(t)
	return paired{a, res}
}

// joinMember pairs a new member through a member invite stored directly.
func (r *pairRig) joinMember(t *testing.T, role, display string, projects []string, by string) paired {
	t.Helper()
	tok := r.newInvite(t, invite.Request{Kind: invite.KindMember, Role: role, ProjectIDs: projects, CreatedBy: by})
	a := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0")
	return paired{a, a.mustComplete(t, map[string]any{"display_name": display})}
}

// pairDevice pairs another device of of's member through a device invite stored directly.
func (r *pairRig) pairDevice(t *testing.T, of paired, name string) paired {
	t.Helper()
	tok := r.newInvite(t, invite.Request{Kind: invite.KindDevice, MemberID: of.res.MemberID, CreatedBy: of.res.MemberID})
	return r.pairWith(t, tok, name)
}

func (r *pairRig) pairWith(t *testing.T, token, name string) paired {
	t.Helper()
	a := r.dialPairing(t, token, coreDeviceKey(t), "1.0.0")
	return paired{a, a.mustComplete(t, map[string]any{"display_name": nil, "device_name": name, "platform": "macos"})}
}

// mustCall calls method and checks its result against the schema.
func mustCall(t *testing.T, c *client.Client, method string, params any) json.RawMessage {
	t.Helper()
	raw, err := call(c, method, params)
	if err != nil {
		t.Fatalf("%s: %v (code %q)", method, err, callCode(err))
	}
	if err := coreSchemas(t).Validate(method+".result", raw); err != nil {
		t.Fatalf("%s result fails its schema: %v", method, err)
	}
	return raw
}

func wantCode(t *testing.T, c *client.Client, method string, params any, code, what string) {
	t.Helper()
	if _, err := call(c, method, params); callCode(err) != code {
		t.Errorf("%s: code %q, want %s", what, callCode(err), code)
	}
}

// invited calls an invite method and returns the pairing token of its invite_uri, which
// must be the PROTOCOL 2.5 pairing string of this server, and expires_at. The URI and
// token are registered as secrets and never printed.
func (r *pairRig) invited(t *testing.T, c *client.Client, method string, params any) (string, int64) {
	t.Helper()
	var out struct {
		InviteURI string `json:"invite_uri"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(mustCall(t, c, method, params), &out); err != nil {
		t.Fatal(err)
	}
	r.secrets.Add(t, "invite uri", out.InviteURI)
	u, err := url.Parse(out.InviteURI)
	if err != nil {
		t.Fatalf("%s: invite_uri does not parse as a URI", method)
	}
	q := u.Query()
	if u.Scheme != brand.URLScheme || u.Host != "pair" || len(q["token"]) != 1 {
		t.Fatalf("%s: invite_uri scheme %q host %q with %d token parameters, want <brand scheme>://pair with one token (PROTOCOL 2.5)",
			method, u.Scheme, u.Host, len(q["token"]))
	}
	if q.Get("noise") != base64.RawURLEncoding.EncodeToString(r.srv.NoisePublic()) ||
		q.Get("sign") != base64.RawURLEncoding.EncodeToString(r.srv.SignPublic()) {
		t.Errorf("%s: invite_uri noise or sign is not this server's key in unpadded base64url (PROTOCOL 2.5)", method)
	}
	tok := q.Get("token")
	r.secrets.Add(t, "pair token", tok)
	if _, secret, ok := strings.Cut(tok, "."); ok {
		r.secrets.Add(t, "pair token secret", secret)
	}
	return tok, out.ExpiresAt
}

type listedDevice struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Platform   string  `json:"platform"`
	LastSeenAt *int64  `json:"last_seen_at"`
	AppVersion *string `json:"app_version"`
	Current    bool    `json:"current"`
}

func devicesOf(t *testing.T, c *client.Client) []listedDevice {
	t.Helper()
	var out struct {
		Devices []listedDevice `json:"devices"`
	}
	if err := json.Unmarshal(mustCall(t, c, "device.list", map[string]any{}), &out); err != nil {
		t.Fatal(err)
	}
	return out.Devices
}

type listedMember struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	Devices     int      `json:"devices"`
	ProjectIDs  []string `json:"project_ids"`
}

func membersOf(t *testing.T, c *client.Client) map[string]listedMember {
	t.Helper()
	var out struct {
		Members []listedMember `json:"members"`
	}
	if err := json.Unmarshal(mustCall(t, c, "member.list", map[string]any{}), &out); err != nil {
		t.Fatal(err)
	}
	m := map[string]listedMember{}
	for _, x := range out.Members {
		if _, dup := m[x.ID]; dup {
			t.Errorf("member.list lists member %s twice", x.ID)
		}
		m[x.ID] = x
	}
	return m
}

func revoke(t *testing.T, c *client.Client, deviceID string) {
	t.Helper()
	mustCall(t, c, "device.revoke", map[string]any{"device_id": deviceID})
}

func (r *pairRig) revokedAt(t *testing.T, deviceID string) bool {
	t.Helper()
	return r.count(t, `SELECT count(*) FROM devices WHERE id = ? AND revoked_at IS NOT NULL`, deviceID) == 1
}

// expectGone checks that the server closed c's connection: no request is answered again.
func expectGone(t *testing.T, c *client.Client, what string) {
	t.Helper()
	deadline := time.Now().Add(gone)
	for {
		_, err := call(c, "hello", map[string]any{})
		var ce *client.CallError
		switch {
		case errors.Is(err, client.ErrNotConnected) || errors.Is(err, client.ErrClosed):
			return
		case err == nil || errors.As(err, &ce):
			t.Fatalf("%s: the server still answered a request (code %q); the connection must be closed", what, callCode(err))
		case time.Now().After(deadline):
			t.Fatalf("%s: still connected %s after the revoke", what, gone)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitNote returns the params of the next notification named method.
func waitNote(t *testing.T, c *client.Client, method, who string) json.RawMessage {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case n, ok := <-c.Notifications():
			if !ok {
				t.Fatalf("%s: notifications ended before %s", who, method)
			}
			if n.Method == method {
				return n.Params
			}
		case <-timer.C:
			t.Fatalf("%s: no %s within %s", who, method, wait)
		}
	}
}

// noNote fails when c receives a notification named method within a short window. Call
// it after a request on c was answered, so an event sent before that answer has arrived.
func noNote(t *testing.T, c *client.Client, method, who string) {
	t.Helper()
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case n, ok := <-c.Notifications():
			if !ok {
				return
			}
			if n.Method == method {
				t.Errorf("%s received %s, want none (EVENT-AUDIENCE)", who, method)
				return
			}
		case <-timer.C:
			return
		}
	}
}

// rawDev is one device connection driven frame by frame, to see exactly what the
// server sends and whether it answers.
type rawDev struct {
	t  *testing.T
	sc *conn.Secure
}

func (r *pairRig) rawDial(t *testing.T, key noise.Keypair, deviceID string) *rawDev {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	sock, err := conn.Dial(ctx, r.url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sc, err := conn.Initiate(ctx, sock, conn.LinkDirect, conn.InitiatorConfig{Noise: noise.InitiatorConfig{
		Static: key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(), DeviceID: deviceID, App: coreAppInfo,
	}})
	if err != nil {
		t.Fatalf("handshake of a paired device: %v", err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	d := &rawDev{t: t, sc: sc}
	if err := d.send(`{"jsonrpc":"2.0","id":1,"method":"hello","params":{}}`); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	if m, ok := d.next(); !ok || m.ID == nil || *m.ID != 1 || m.Error != nil {
		t.Fatalf("hello on a raw device connection was not answered")
	}
	return d
}

type rawMsg struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Error  json.RawMessage `json:"error"`
}

// send writes one channel-0 message; an error means the connection is already closed.
func (d *rawDev) send(msg string) error {
	pt, err := frame.Encode(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: []byte(msg)})
	if err != nil {
		d.t.Fatalf("frame.Encode: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return d.sc.WriteFrame(ctx, pt)
}

// next returns the next channel-0 message, or false once the server closed the connection.
func (d *rawDev) next() (rawMsg, bool) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		pt, err := d.sc.ReadFrame(ctx)
		if err != nil {
			if ctx.Err() != nil {
				d.t.Fatalf("the connection is neither sending nor closed after %s", wait)
			}
			return rawMsg{}, false
		}
		fr, err := frame.Decode(pt)
		if err != nil {
			d.t.Fatalf("frame.Decode: %v", err)
		}
		if fr.Type != frame.TypeData || fr.Channel != 0 {
			continue
		}
		var m rawMsg
		if err := json.Unmarshal(fr.Payload, &m); err != nil {
			d.t.Fatalf("channel-0 message is not JSON: %v", err)
		}
		return m, true
	}
}

type revokedEvent struct {
	DeviceID string `json:"device_id"`
	MemberID string `json:"member_id"`
	By       string `json:"by"`
}

func checkRevokedEvent(t *testing.T, raw json.RawMessage, want revokedEvent, who string) {
	t.Helper()
	if err := coreSchemas(t).Validate("device.revoked.params", raw); err != nil {
		t.Errorf("%s: device.revoked params fail the schema: %v", who, err)
	}
	var got revokedEvent
	if err := json.Unmarshal(raw, &got); err != nil || got != want {
		t.Errorf("%s: device.revoked %+v, want %+v", who, got, want)
	}
}

// ---- F-06 AC2 ----

func TestF06_A2_secondDeviceSameMember(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	before := time.Now().UnixMilli()
	tok, exp := r.invited(t, o.c(), "device.invite", map[string]any{})
	after := time.Now().UnixMilli()
	if exp < before+fiveMinMs || exp > after+fiveMinMs {
		t.Errorf("device.invite expires_at is %d ms from the call, want 5 minutes (PAIR-EDGES)", exp-before)
	}

	mac := r.pairWith(t, tok, "Asha's Mac")
	if mac.res.MemberID != o.res.MemberID || mac.res.Role != "owner" || mac.res.DeviceID == o.res.DeviceID {
		t.Errorf("device.invite pairing: member %q role %q, want the owner's member and role and a new device", mac.res.MemberID, mac.res.Role)
	}
	if ds := devicesOf(t, o.c()); len(ds) != 2 {
		t.Errorf("device.list shows %d devices, want 2", len(ds))
	}
	ms := membersOf(t, o.c())
	if len(ms) != 1 || ms[o.res.MemberID].Devices != 2 || ms[o.res.MemberID].Role != "owner" {
		t.Errorf("member.list %+v, want one owner with devices 2", ms)
	}
	if _, err := call(mac.c(), "hello", map[string]any{}); err != nil {
		t.Errorf("the second device's connection: hello %v", err)
	}
}

// ---- F-06 AC5 ----

func TestF06_A5_revokeClosesLiveConnectionImmediately(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	second := r.rawDial(t, b.app.key, b.res.DeviceID) // a second live connection of the same device
	invitesBefore := r.count(t, `SELECT count(*) FROM invites`)

	revoke(t, o.c(), b.res.DeviceID)
	if !r.revokedAt(t, b.res.DeviceID) {
		t.Error("devices.revoked_at not set after device.revoke")
	}
	// The next frame of the revoked device is never served.
	_ = second.send(`{"jsonrpc":"2.0","id":7,"method":"device.invite","params":{}}`)
	for {
		m, ok := second.next()
		if !ok {
			break
		}
		if m.ID != nil {
			t.Fatalf("the revoked device's request id %d was answered; the connection must close", *m.ID)
		}
	}
	expectGone(t, b.c(), "the revoked device's other connection")
	if n := r.count(t, `SELECT count(*) FROM invites`); n != invitesBefore {
		t.Errorf("%d invites after the revoked device's device.invite, want %d (never served)", n, invitesBefore)
	}
	if ds := devicesOf(t, o.c()); len(ds) != 1 || ds[0].ID != o.res.DeviceID {
		t.Errorf("the revoking device's list %+v, want only itself", ds)
	}
}

func TestF06_A5_reconnectRejectedDeviceRevoked(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	revoke(t, o.c(), b.res.DeviceID)
	expectGone(t, b.c(), "the revoked device")

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		URL: r.url, Static: b.app.key, ServerStatic: r.srv.NoisePublic(), ServerID: r.srv.ID(),
		DeviceID: b.res.DeviceID, AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
	})
	if err == nil {
		_ = c.Close()
	}
	var rej *noise.Reject
	if !errors.As(err, &rej) || rej.Code != noise.CodeDeviceRevoked {
		t.Errorf("reconnect of a revoked device: %v, want handshake.reject device_revoked", err)
	}
}

func TestF06_A5_deviceRevokedEventThenClose(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	m1 := r.joinMember(t, "member", "Mira", []string{}, o.res.MemberID)
	m2 := r.pairDevice(t, m1, "Mira's Mac")
	n1 := r.joinMember(t, "member", "Noor", []string{}, o.res.MemberID)
	_ = m2.c().Close()
	raw := r.rawDial(t, m2.app.key, m2.res.DeviceID)

	revoke(t, m1.c(), m2.res.DeviceID)
	want := revokedEvent{DeviceID: m2.res.DeviceID, MemberID: m1.res.MemberID, By: "Mira"}

	m, ok := raw.next()
	if !ok {
		t.Fatal("the revoked device's connection closed without device.revoked")
	}
	if m.ID != nil || m.Method != "device.revoked" {
		t.Fatalf("first message to the revoked device: method %q id %v, want the device.revoked notification", m.Method, m.ID)
	}
	checkRevokedEvent(t, m.Params, want, "revoked device")
	if m, ok := raw.next(); ok {
		t.Errorf("the revoked device received %q after device.revoked, want the connection closed", m.Method)
	}

	checkRevokedEvent(t, waitNote(t, o.c(), "device.revoked", "owner"), want, "owner (admin and above)")
	if _, err := call(n1.c(), "hello", map[string]any{}); err != nil {
		t.Fatalf("hello on another member's device: %v", err)
	}
	noNote(t, n1.c(), "device.revoked", "another member's device")
}

func TestF06_A5_pushRegistrationDeleteRequested(t *testing.T) {
	r, push := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	c := r.pairDevice(t, o, "Asha's iPad")
	regID := "pr_" + r.ids.ULID()
	r.exec(`UPDATE devices SET push_reg_id = ? WHERE id = ?`, regID, b.res.DeviceID)

	revoke(t, o.c(), b.res.DeviceID)
	deadline := time.Now().Add(wait)
	for len(push.deleted()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	revoke(t, o.c(), c.res.DeviceID) // no push registration: nothing to delete
	time.Sleep(200 * time.Millisecond)
	if got := push.deleted(); !slices.Equal(got, []string{regID}) {
		t.Errorf("PushRegistrar.Delete calls %q, want exactly one for the revoked device's registration", got)
	}
}

// ---- F-06 Behavior (no numbered AC) ----

func TestF06_B_memberInviteThenPairCreatesMemberWithRoleAndProjectAccess24hTtl(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	p := r.insertProject("alpha")
	r.insertProject("beta")

	before := time.Now().UnixMilli()
	tok, exp := r.invited(t, o.c(), "member.invite", map[string]any{"role": "member", "project_ids": []string{p}})
	after := time.Now().UnixMilli()
	if exp < before+oneDayMs || exp > after+oneDayMs {
		t.Errorf("member.invite expires_at is %d ms from the call, want 24 hours (PAIR-EDGES)", exp-before)
	}
	a := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0")
	res := a.mustComplete(t, map[string]any{"display_name": "Ravi"})
	if res.Role != "member" || res.MemberID == o.res.MemberID {
		t.Errorf("member invite pairing: role %q member %q, want a new member with role member", res.Role, res.MemberID)
	}
	if n := r.count(t, `SELECT count(*) FROM project_access WHERE member_id = ?`, res.MemberID); n != 1 ||
		r.count(t, `SELECT count(*) FROM project_access WHERE member_id = ? AND project_id = ?`, res.MemberID, p) != 1 {
		t.Errorf("project_access of the new member: %d rows, want exactly the invited project", n)
	}
	got := membersOf(t, o.c())[res.MemberID]
	if got.Role != "member" || got.DisplayName != "Ravi" || got.Devices != 1 || !slices.Equal(got.ProjectIDs, []string{p}) {
		t.Errorf("member.list entry %+v, want Ravi, member, 1 device, the invited project", got)
	}

	tok, _ = r.invited(t, o.c(), "member.invite", map[string]any{"role": "viewer", "project_ids": []string{p}})
	v := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0").mustComplete(t, map[string]any{"display_name": "Vik"})
	if v.Role != "viewer" {
		t.Errorf("viewer invite pairing: role %q, want viewer", v.Role)
	}
}

func TestF06_B_memberInviteAdminOnlyAndRoleRules(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	p := r.insertProject("alpha")
	adm := r.joinMember(t, "admin", "Ade", []string{}, o.res.MemberID)
	mem := r.joinMember(t, "member", "Mira", []string{p}, o.res.MemberID)
	vie := r.joinMember(t, "viewer", "Vik", []string{p}, o.res.MemberID)
	invites := func() int { return r.count(t, `SELECT count(*) FROM invites`) }
	n0 := invites()

	ok := map[string]any{"role": "member", "project_ids": []string{p}}
	wantCode(t, mem.c(), "member.invite", ok, "permission_denied", "member.invite by a member")
	wantCode(t, vie.c(), "member.invite", ok, "permission_denied", "member.invite by a viewer")
	wantCode(t, o.c(), "member.invite", map[string]any{"role": "owner", "project_ids": []string{}}, "invalid_argument",
		"member.invite with role owner (invite_role has no owner)")
	wantCode(t, adm.c(), "member.invite", map[string]any{"role": "owner", "project_ids": []string{}}, "invalid_argument",
		"member.invite with role owner by an admin")
	wantCode(t, o.c(), "member.invite", map[string]any{"role": "admin", "project_ids": []string{p}}, "invalid_argument",
		"member.invite of an admin with project_ids (project access is for member and viewer only)")
	if _, err := call(o.c(), "member.invite", map[string]any{"role": "member", "project_ids": []string{unknownULD}}); err == nil {
		t.Error("member.invite with an unknown project id succeeded, want it refused")
	}
	if n := invites(); n != n0 {
		t.Fatalf("%d invites after refused member.invite calls, want %d", n, n0)
	}

	tok, _ := r.invited(t, adm.c(), "member.invite", map[string]any{"role": "admin", "project_ids": []string{}})
	if res := r.dialPairing(t, tok, coreDeviceKey(t), "1.0.0").mustComplete(t, map[string]any{"display_name": "Ada"}); res.Role != "admin" {
		t.Errorf("admin-created admin invite paired with role %q, want admin", res.Role)
	}
	r.invited(t, adm.c(), "member.invite", map[string]any{"role": "viewer", "project_ids": []string{p}})
}

func TestF06_B_memberListAdminAndAboveWithDevicesCount(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	r.pairDevice(t, o, "Asha's Mac")
	p := r.insertProject("alpha")
	mem := r.joinMember(t, "member", "Mira", []string{p}, o.res.MemberID)
	r.insertDevice(t, mem.res.MemberID, coreDeviceKey(t).Public, true) // revoked: not counted
	adm := r.joinMember(t, "admin", "Ade", []string{}, o.res.MemberID)
	vie := r.joinMember(t, "viewer", "Vik", []string{p}, o.res.MemberID)
	removed := r.addMember("member", true)

	for _, by := range []paired{o, adm} {
		ms := membersOf(t, by.c())
		if _, has := ms[removed]; has || len(ms) != 4 {
			t.Errorf("member.list by %s lists %d members (removed included: %v), want the 4 active ones", by.res.Role, len(ms), has)
		}
		for _, w := range []listedMember{
			{ID: o.res.MemberID, DisplayName: "Asha", Role: "owner", Devices: 2},
			{ID: mem.res.MemberID, DisplayName: "Mira", Role: "member", Devices: 1, ProjectIDs: []string{p}},
			{ID: adm.res.MemberID, DisplayName: "Ade", Role: "admin", Devices: 1},
			{ID: vie.res.MemberID, DisplayName: "Vik", Role: "viewer", Devices: 1, ProjectIDs: []string{p}},
		} {
			g := ms[w.ID]
			if g.DisplayName != w.DisplayName || g.Role != w.Role || g.Devices != w.Devices ||
				(w.ProjectIDs != nil && !slices.Equal(g.ProjectIDs, w.ProjectIDs)) {
				t.Errorf("member.list by %s: %+v, want %+v (devices counts active devices only)", by.res.Role, g, w)
			}
		}
	}
	wantCode(t, mem.c(), "member.list", map[string]any{}, "permission_denied", "member.list by a member")
	wantCode(t, vie.c(), "member.list", map[string]any{}, "permission_denied", "member.list by a viewer")
}

func TestF06_B_lastSeenAtUpdatedAtHandshakeAccept(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	_ = b.c().Close()
	r.exec(`UPDATE devices SET last_seen_at = NULL WHERE id = ?`, b.res.DeviceID)

	before := time.Now().UnixMilli()
	r.dialDevice(t, b.app.key, b.res.DeviceID)
	// The device knows of the accept a moment before the daemon has stored it.
	var accepted sql.NullInt64
	for deadline := time.Now().Add(wait); !accepted.Valid && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if err := r.db.QueryRow(`SELECT last_seen_at FROM devices WHERE id = ?`, b.res.DeviceID).Scan(&accepted); err != nil {
			t.Fatal(err)
		}
	}
	if after := time.Now().UnixMilli(); !accepted.Valid || accepted.Int64 < before || accepted.Int64 > after {
		t.Errorf("last_seen_at %v after the accept, want between %d and %d", accepted, before, after)
	}
	// A device that is connected is seen now, not when it connected.
	asked := time.Now().UnixMilli()
	for _, d := range devicesOf(t, o.c()) {
		if d.ID == b.res.DeviceID && (d.LastSeenAt == nil || *d.LastSeenAt < asked || *d.LastSeenAt > time.Now().UnixMilli()) {
			t.Errorf("device.list last_seen_at %v for the connected device, want the time of the call", d.LastSeenAt)
		}
	}
}

func TestF06_B_foreignDeviceRevokePermissionDenied(t *testing.T) {
	r, push := startMembers(t)
	o := r.owner(t)
	mem := r.joinMember(t, "member", "Mira", []string{}, o.res.MemberID)
	nor := r.joinMember(t, "member", "Noor", []string{}, o.res.MemberID)
	r.exec(`UPDATE devices SET push_reg_id = ? WHERE id = ?`, "pr_"+r.ids.ULID(), nor.res.DeviceID)

	wantCode(t, mem.c(), "device.revoke", map[string]any{"device_id": nor.res.DeviceID}, "permission_denied",
		"device.revoke of another member's device by a member")
	wantCode(t, o.c(), "device.revoke", map[string]any{"device_id": mem.res.DeviceID}, "permission_denied",
		"device.revoke of another member's device by the owner (own devices only, PAIR-EDGES)")
	wantCode(t, mem.c(), "device.revoke", map[string]any{"device_id": unknownULD}, "permission_denied",
		"device.revoke of an unknown device")
	if r.revokedAt(t, nor.res.DeviceID) || r.revokedAt(t, mem.res.DeviceID) {
		t.Error("a refused device.revoke revoked a device")
	}
	if _, err := call(nor.c(), "hello", map[string]any{}); err != nil {
		t.Errorf("the foreign device's connection after refused revokes: hello %v", err)
	}
	if got := push.deleted(); len(got) != 0 {
		t.Errorf("a refused device.revoke deleted %d push registrations", len(got))
	}
}

func TestF06_B_deviceListOwnActiveDevicesWithCurrentFlag(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	_ = b.c().Close()
	old := r.insertDevice(t, o.res.MemberID, coreDeviceKey(t).Public, true)
	mem := r.joinMember(t, "member", "Mira", []string{}, o.res.MemberID)

	ds := devicesOf(t, o.c())
	got := map[string]listedDevice{}
	for _, d := range ds {
		got[d.ID] = d
	}
	if len(ds) != 2 || len(got) != 2 {
		t.Fatalf("device.list shows %d devices, want the 2 active devices of the caller (revoked %s and other members' excluded)", len(ds), old)
	}
	if d := got[o.res.DeviceID]; !d.Current || d.Name != "Asha's Pixel" || d.Platform != "ios" {
		t.Errorf("calling device %+v, want current true, its name and platform", d)
	}
	if d := got[b.res.DeviceID]; d.Current || d.Name != "Asha's Mac" || d.Platform != "macos" {
		t.Errorf("other device %+v, want current false, its name and platform", d)
	}
	if ms := devicesOf(t, mem.c()); len(ms) != 1 || ms[0].ID != mem.res.DeviceID || !ms[0].Current {
		t.Errorf("another member's device.list %+v, want only its own device, current", ms)
	}
}

func TestF06_B_selfRevokeAllowedThenClosed(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	b := r.pairDevice(t, o, "Asha's Mac")
	_, err := call(b.c(), "device.revoke", map[string]any{"device_id": b.res.DeviceID})
	var ce *client.CallError
	if errors.As(err, &ce) {
		t.Fatalf("self-revoke refused with %q, want allowed (PAIR-EDGES)", ce.DataCode)
	}
	if !r.revokedAt(t, b.res.DeviceID) {
		t.Error("devices.revoked_at not set after a self-revoke")
	}
	expectGone(t, b.c(), "the self-revoked device")
	if _, err := call(o.c(), "hello", map[string]any{}); err != nil {
		t.Errorf("the member's other device after a self-revoke: hello %v", err)
	}
}

func TestF06_B_inviteLimitsResourceExhausted(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	for range 9 { // 10 active devices with the paired one
		r.insertDevice(t, o.res.MemberID, coreDeviceKey(t).Public, false)
	}
	r.insertDevice(t, o.res.MemberID, coreDeviceKey(t).Public, true)
	for range 24 { // 25 active members with the owner
		r.addMember("member", false)
	}
	r.addMember("member", true)
	n0 := r.count(t, `SELECT count(*) FROM invites`)

	wantCode(t, o.c(), "device.invite", map[string]any{}, "resource_exhausted", "device.invite with 10 active devices")
	wantCode(t, o.c(), "member.invite", map[string]any{"role": "admin", "project_ids": []string{}}, "resource_exhausted",
		"member.invite with 25 active members")
	if n := r.count(t, `SELECT count(*) FROM invites`); n != n0 {
		t.Errorf("%d invites after refused invites, want %d", n, n0)
	}
}

func TestF06_B_invitesAndRevokeNeverLogTokens(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	r.secrets.Add(t, "device cert", o.res.DeviceCert)
	tok, _ := r.invited(t, o.c(), "device.invite", map[string]any{})
	b := r.pairWith(t, tok, "Asha's Mac")
	r.invited(t, o.c(), "member.invite", map[string]any{"role": "admin", "project_ids": []string{}})
	revoke(t, o.c(), b.res.DeviceID)
	if err := r.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	data, err := os.ReadFile(r.l.Log)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	r.secrets.AssertAbsent(t, "daemon log", data)
}
