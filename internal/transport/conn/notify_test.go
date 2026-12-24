package conn_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// F-27 AC2 and EVENT-AUDIENCE: each connection receives exactly the events of its
// audience, in Notify order; a viewer never sees another project's event and a pairing
// connection sees none.
func TestF27_B_eventAudienceFilterNeverLeaksOtherProjects(t *testing.T) {
	f := newRegFixture(t)
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	viewer := f.device(devD2, memM2, rpc.RoleViewer, projP1)
	member := f.device(devD3, memM3, rpc.RoleMember, projP2)
	o := f.connect("o", "direct", owner)
	v := f.connect("v", "relay", viewer)
	v2 := f.connect("v2", "direct", viewer) // a second connection of the same device
	w := f.connect("w", "direct", member)
	f.waitLen(4, "four device connections")
	p := f.handshake("pairing", "direct", newPairingConfig(f))
	secret := f.sec.New(t, "event payload")

	f.approval("p2", secret, project(projP2))
	f.approval("p1", secret, project(projP1))
	f.notice("admins", rpc.Audience{Kind: rpc.AudienceAdmins})
	f.member("m2-only", memM2, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM2})
	f.member("m3-and-admins", memM3, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: memM3})
	f.revoked("v-and-admins", viewer)
	f.approval("unknown-project", secret, project("01J9ZX3K8Q4V7M2N5B6C1D0EA9"))
	f.approval("empty-project", secret, project(""))
	f.notice("zero-audience", rpc.Audience{})
	f.member("t1", memM1, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM1})
	f.member("t2", memM2, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM2})
	f.member("t3", memM3, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM3})

	o.expectEvents("owner", "approval.requested:p2", "approval.requested:p1", "server.notice:admins",
		"member.updated:m3-and-admins", "device.revoked:v-and-admins", "approval.requested:unknown-project", "member.updated:t1")
	for name, a := range map[string]*appConn{"viewer": v, "viewer second connection": v2} {
		a.expectEvents(name, "approval.requested:p1", "member.updated:m2-only", "device.revoked:v-and-admins", "member.updated:t2")
	}
	w.expectEvents("member of P2", "approval.requested:p2", "member.updated:m3-and-admins", "member.updated:t3")
	p.quiet("pairing connection")
	for name, a := range map[string]*appConn{"owner": o, "viewer": v, "member": w} {
		a.quiet(name + " after its last event")
	}
	f.log.AssertNoSecrets(t)
}

// NotifyDevice reaches every connection of that one device and no other, and only when the
// device is in the audience: a Member gets no admin notice.
func TestF29_B_notifyDeviceOnlyThatDeviceWithinAudience(t *testing.T) {
	f := newRegFixture(t)
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	admin := f.device(devD2, memM2, rpc.RoleAdmin)
	member := f.device(devD3, memM3, rpc.RoleMember, projP1)
	o := f.connect("o", "direct", owner)
	o2 := f.connect("o2", "relay", owner)
	a := f.connect("a", "direct", admin)
	m := f.connect("m", "direct", member)
	f.waitLen(4, "four device connections")
	p := f.handshake("pairing", "direct", newPairingConfig(f))
	send := func(id, tag string) {
		f.reg.NotifyDevice(f.ctx, id, "server.notice", map[string]any{"notice": "update_available", "version": tag},
			rpc.Audience{Kind: rpc.AudienceAdmins})
	}

	send(devD1, "owner")
	send(devD3, "member")
	send("", "nobody")
	send(devNew, "unknown")

	o.expectEvents("owner", "server.notice:owner")
	o2.expectEvents("owner second connection", "server.notice:owner")
	for name, c := range map[string]*appConn{"owner": o, "owner second connection": o2, "admin": a, "member": m, "pairing": p} {
		c.quiet(name)
	}
	f.log.AssertNoSecrets(t)
}

func newPairingConfig(f *regFixture) noise.InitiatorConfig {
	k := keypair(f.t)
	f.sec.Add(f.t, "pairing noise private key", string(k.Private))
	return noise.InitiatorConfig{Static: k, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app}
}

// A connection that stops reading never blocks Notify or the other connections: the fast
// one gets every event in order while the dead one's bounded queue overflows and it is
// closed (drop-and-close), unregistered, and nothing of the payload is logged.
func TestF06_B_slowConnectionNeverBlocksOthersAndIsClosed(t *testing.T) {
	f := newRegFixture(t)
	d := f.device(devD1, memM1, rpc.RoleOwner)
	fast := f.connect("fast", "direct", d)
	slow := f.connect("slow", "direct", d) // never reads until the end
	f.waitLen(2, "two connections")
	pad := f.sec.New(t, "large event payload") + strings.Repeat("x", 32<<10)
	got := make(chan string, 1)
	errs := make(chan error, 1)
	rctx, rcancel := context.WithCancel(context.Background())
	defer rcancel()
	go func() {
		for {
			m, err := readMsg(rctx, fast)
			if err != nil {
				errs <- err
				return
			}
			got <- m.label()
		}
	}()
	const n = 1024 // 32 MiB: far beyond the control queue and the socket buffers
	for i := range n {
		start := time.Now()
		f.approval(fmt.Sprint(i), pad, project(projP1))
		if el := time.Since(start); el > time.Second {
			t.Fatalf("Notify %d took %v while a connection was not reading, want it never to block", i, el)
		}
		select {
		case l := <-got:
			if want := fmt.Sprintf("approval.requested:%d", i); l != want {
				t.Fatalf("fast connection got %q, want %q (events in Notify order)", l, want)
			}
		case err := <-errs:
			t.Fatalf("fast connection ended at event %d: %v", i, err)
		case <-time.After(wait):
			t.Fatalf("fast connection did not get event %d within %v", i, wait)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	read := 0
	for {
		if _, err := readMsg(ctx, slow); err != nil {
			break
		}
		read++
	}
	if ctx.Err() != nil {
		t.Fatalf("slow connection still open after %d of %d events were read back, want it closed on queue overflow", read, n)
	}
	if read >= n {
		t.Errorf("slow connection delivered all %d events, want the overflow dropped and the connection closed", n)
	}
	f.served("slow", 1, "slow connection closed")
	f.notice("still", rpc.Audience{Kind: rpc.AudienceAdmins})
	select {
	case l := <-got:
		if l != "server.notice:still" {
			t.Errorf("fast connection got %q after the slow one closed, want server.notice:still", l)
		}
	case err := <-errs:
		t.Fatalf("fast connection ended: %v", err)
	case <-time.After(wait):
		t.Fatal("fast connection got nothing after the slow one closed")
	}
	f.log.AssertNoSecrets(t)
}
