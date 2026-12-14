package member

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

func checkRevoked(t *testing.T, m msg, deviceID, memberID, by, who string) {
	t.Helper()
	if m.ID != nil || m.Method != "device.revoked" {
		t.Fatalf("%s: got method %q id %v, want the device.revoked notification", who, m.Method, m.ID)
	}
	var p deviceRevoked
	if err := json.Unmarshal(m.Params, &p); err != nil || p != (deviceRevoked{DeviceID: deviceID, MemberID: memberID, By: by}) {
		t.Fatalf("%s: device.revoked params %+v, want device %s of member %s by %q", who, p, deviceID, memberID, by)
	}
}

func wantDenied(t *testing.T, err error, what string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != "permission_denied" {
		t.Fatalf("%s: Revoke returned %v, want permission_denied", what, err)
	}
}

// F-06 AC5 (S33b): device.revoked is the first and only message the revoked device
// receives and it arrives before its connection closes, every time, with no fixed wait
// on the clock between the event and the close; the admins receive it too.
func TestF06_A5_revokeSendsDeviceRevokedThenClosesDeterministically(t *testing.T) {
	r := newRig(t)
	owner := r.member("owner", "Asha")
	admin := r.device(owner, "")
	ac := r.dial(admin)
	r.online(1, "the admin device")
	const rounds = 50
	adminGot := drainN(ac, rounds, time.Minute)
	for i := range rounds {
		d := r.device(owner, "")
		sc := r.dial(d)
		r.online(2, "the admin device and the device to revoke")
		got := drain(sc, wait)
		if err := r.revoke(d.id, owner); err != nil {
			t.Fatalf("round %d: Revoke: %v", i, err)
		}
		if n := r.reg.OnlineDevices(); n != 1 {
			t.Fatalf("round %d: %d devices online after Revoke returned, want 1 (its connections closed before it returns)", i, n)
		}
		res := recv(t, got, "the revoked device's connection to close")
		if res.stillOpen {
			t.Fatalf("round %d: the revoked device's connection is still open after Revoke returned", i)
		}
		if len(res.msgs) == 0 {
			t.Fatalf("round %d: the revoked device's connection closed without device.revoked", i)
		}
		checkRevoked(t, res.msgs[0], d.id, owner, "Asha", "first message to the revoked device")
		if len(res.msgs) != 1 {
			t.Fatalf("round %d: the revoked device received %d messages, want only device.revoked before the close", i, len(res.msgs))
		}
	}
	res := recv(t, adminGot, "the admin device to receive every device.revoked event")
	_ = ac.Close()
	if len(res.msgs) != rounds {
		t.Fatalf("the admin device received %d messages, want %d device.revoked events", len(res.msgs), rounds)
	}
	r.log.AssertNoSecrets(t)
}

// F-06 AC5 (S33b): a connection whose handshake was accepted before revoked_at was stored
// but which registers only after the revoke closed the device's connections is closed
// too, deterministically (the caller lookup is held, nothing sleeps).
func TestF06_A5_revokeClosesConnectionRegisteredAfterClose(t *testing.T) {
	r := newRig(t)
	owner := r.member("owner", "Asha")
	other := r.device(owner, "")
	oc := r.dial(other)
	r.online(1, "the other device")
	d := r.device(owner, "")
	h := r.devs.holdNext(d.id)
	late := r.dial(d) // accepted: the device is not revoked yet
	recv(t, h.entered, "the late connection's caller lookup")
	if err := r.revoke(d.id, owner); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	got := drain(late, wait)
	close(h.release) // the connection registers now, after the device's connections were closed

	res := recv(t, got, "the late connection to close")
	if res.stillOpen {
		t.Fatal("a connection that registered after the revoke closed the device is still open, want it closed")
	}
	for _, m := range res.msgs {
		if m.Method != "device.revoked" {
			t.Errorf("the late connection received %q, want nothing but device.revoked before its close", m.Method)
		}
	}
	r.online(1, "only the other device after the late connection closed")
	_ = oc
	r.log.AssertNoSecrets(t)
}

// F-06 AC5 edge (S33b): revoking an unknown device or one already revoked is
// permission_denied, sends nothing, leaves revoked_at unchanged and asks for no push
// deletion.
func TestF06_A5_revokeUnknownOrAlreadyRevokedDenied(t *testing.T) {
	r := newRig(t)
	owner := r.member("owner", "Asha")
	admin := r.device(owner, "")
	ac := r.dial(admin)
	r.online(1, "the admin device")
	adminGot := drainN(ac, 2, time.Minute)

	wantDenied(t, r.revoke(r.ids.ULID(), owner), "unknown device")

	d := r.device(owner, "pr_"+r.ids.ULID())
	if err := r.revoke(d.id, owner); err != nil {
		t.Fatalf("first Revoke: %v", err)
	}
	first := r.revokedAt(d.id)
	if !first.Valid {
		t.Fatal("revoked_at not stored by Revoke")
	}
	r.clk.Advance(time.Minute)
	wantDenied(t, r.revoke(d.id, owner), "already revoked device")
	if again := r.revokedAt(d.id); again != first {
		t.Errorf("revoked_at changed from %v to %v by a second Revoke, want it unchanged", first, again)
	}
	if got := r.push.deleted(); len(got) != 1 {
		t.Errorf("PushRegistrar.Delete called %d times, want once (only the first, successful Revoke)", len(got))
	}
	// A second successful Revoke is the barrier: events reach the admin in order, so once its
	// device.revoked has arrived, nothing the two refused calls could have sent is still in
	// flight (closing the connection right after the calls would race the delivery).
	d2 := r.device(owner, "")
	if err := r.revoke(d2.id, owner); err != nil {
		t.Fatalf("barrier Revoke: %v", err)
	}
	res := recv(t, adminGot, "the admin device to receive both device.revoked events")
	_ = ac.Close()
	if len(res.msgs) != 2 {
		t.Fatalf("the admin device received %d events, want 2 (only the two successful Revokes send device.revoked)", len(res.msgs))
	}
	checkRevoked(t, res.msgs[0], d.id, owner, "Asha", "first event to the admin")
	checkRevoked(t, res.msgs[1], d2.id, owner, "Asha", "second event to the admin")
	r.log.AssertNoSecrets(t)
}

// F-06 Behavior (S33b): revoking a device with a push registration asks the push
// registrar to delete it exactly once, even when the registrar fails; a device without
// one asks for nothing; the failure is logged without its text.
func TestF06_A5_revokeDeletesPushRegistrationExactlyOnce(t *testing.T) {
	r := newRig(t)
	owner := r.member("owner", "Asha")
	regID := "pr_" + r.ids.ULID()
	withPush := r.device(owner, regID)
	without := r.device(owner, "")
	failing := r.device(owner, "pr_"+r.ids.ULID())
	sc := r.dial(withPush)
	r.online(1, "the device with a push registration")
	got := drain(sc, wait)

	if err := r.revoke(withPush.id, owner); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if res := recv(t, got, "the revoked device's connection to close"); res.stillOpen {
		t.Fatal("the revoked device's connection is still open")
	}
	if err := r.revoke(without.id, owner); err != nil {
		t.Fatalf("Revoke of a device without a push registration: %v", err)
	}
	if d := r.push.deleted(); !slices.Equal(d, []string{regID}) {
		t.Fatalf("PushRegistrar.Delete calls %q, want exactly one for the revoked device's registration", d)
	}

	r.push.mu.Lock()
	r.push.err = errors.New("gateway refused: " + r.sec.New(t, "push gateway error text"))
	r.push.mu.Unlock()
	if err := r.revoke(failing.id, owner); err != nil {
		t.Fatalf("Revoke with a failing push registrar: %v, want the device revoked anyway", err)
	}
	if d := r.push.deleted(); len(d) != 2 {
		t.Errorf("PushRegistrar.Delete called %d times after two revokes with a registration, want 2", len(d))
	}
	if !r.revokedAt(failing.id).Valid {
		t.Error("a failing push deletion left the device unrevoked")
	}
	r.log.AssertNoSecrets(t)
}
