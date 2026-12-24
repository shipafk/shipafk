package conn_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

// A blocked registry closes a new connection without registering it or reporting it, keeps
// the registered ones, and accepts again after Unblock.
func TestF32_registryBlockRefusesNewConnections(t *testing.T) {
	f := newRegFixture(t)
	connects := f.connects()
	d1 := f.device(devD1, memM1, rpc.RoleMember, projP1)
	d2 := f.device(devD2, memM2, rpc.RoleMember, projP1)
	f.connect("a", "relay", d1)
	recv(t, connects, "OnConnect of the first connection")

	f.reg.Block()
	if n := f.reg.Refused(); n != 0 {
		t.Fatalf("Refused = %d right after Block", n)
	}
	b := f.connect("b", "direct", d2)
	expectClosed(t, b.c, "a connection while blocked")
	recv(t, f.result("b"), "Serve of the refused connection to return")
	if n, r := f.reg.Len(), f.reg.Refused(); n != 1 || r != 1 {
		t.Errorf("Len = %d, Refused = %d; want 1 and 1", n, r)
	}
	noConnect(t, connects, "a refused connection")

	f.reg.Unblock()
	f.connect("c", "direct", d2)
	f.waitLen(2, "after Unblock")
	if id := recv(t, connects, "OnConnect after Unblock"); id != devD2 {
		t.Errorf("OnConnect for %q, want %q", id, devD2)
	}
	f.reg.Block()
	defer f.reg.Unblock()
	if n := f.reg.Refused(); n != 0 {
		t.Errorf("Refused = %d after a second Block, want 0", n)
	}
}
