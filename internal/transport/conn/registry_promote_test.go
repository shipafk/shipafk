package conn_test

import (
	"fmt"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// F-06 AC5 (S33b): a pairing connection promoted to a device that was revoked, and whose
// connections were closed, before the promotion is closed at the promotion and
// unregistered; it never runs as that device.
func TestF06_A5_promotionToRevokedDeviceClosesConnection(t *testing.T) {
	f := newRegFixture(t)
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	gone := f.device(devNew, memM2, rpc.RoleOwner, projP1)
	o := f.connect("o", "direct", owner)
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	p := f.handshake("p", "relay", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	f.waitLen(2, "owner and pairing connection")

	gone.revoked.Store(true) // revoked_at stored, then the device's connections closed
	f.reg.CloseDevice(devNew)
	p.send(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: fmt.Appendf(nil,
		`{"jsonrpc":"2.0","id":1,"method":"pair.complete","params":{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}}`,
		spki(t), spki(t))})

	expectClosed(t, p.c, "connection promoted to a revoked device")
	f.served("p", 1, "promoted connection of a revoked device closed")
	o.quiet("owner still serves")
	f.log.AssertNoSecrets(t)
}
