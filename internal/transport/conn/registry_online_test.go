package conn_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// OnlineDevices counts distinct paired devices: a second connection of the same device and
// a pairing connection do not add to it, and a closed device leaves the count.
func TestF05_B_registryOnlineDevicesCountsDistinctPairedDevices(t *testing.T) {
	f := newRegFixture(t)
	d1 := f.device(devD1, memM1, rpc.RoleMember, projP1)
	d2 := f.device(devD2, memM2, rpc.RoleMember, projP1)
	f.connect("a", "relay", d1)
	f.connect("b", "direct", d1)
	f.connect("c", "direct", d2)
	newKey := keypair(t)
	f.sec.Add(t, "pairing device noise private key", string(newKey.Private))
	f.handshake("p", "relay", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	f.waitLen(4, "three device connections and one pairing connection")
	if n := f.reg.OnlineDevices(); n != 2 {
		t.Errorf("OnlineDevices = %d, want 2 (two devices, one of them connected twice, plus a pairing connection)", n)
	}
	if on := f.reg.Online(); !on[devD1] || !on[devD2] || len(on) != 2 {
		t.Errorf("Online = %v, want the two devices", on)
	}
	f.reg.CloseDevice(devD1)
	f.waitLen(2, "after CloseDevice of the first device")
	if n := f.reg.OnlineDevices(); n != 1 {
		t.Errorf("OnlineDevices = %d after CloseDevice, want 1", n)
	}
}
