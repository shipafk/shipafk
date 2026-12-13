package harness

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// Device is one paired device: its keys and the connection it paired on, which is a
// normal device connection after pair.complete and has completed hello.
type Device struct {
	Client   *client.Client
	Key      noise.Keypair     // the device's Noise static key
	SignKey  *ecdsa.PrivateKey // P-256 key behind pair.complete sign_pubkey
	ProofKey *ecdsa.PrivateKey // P-256 key behind pair.complete proof_pubkey
	DeviceID string
	MemberID string
	Role     string
}

// PairOwner pairs the first device, which makes its member the owner. It pairs once: a
// later call returns the same Device.
func (r *Rig) PairOwner(t testing.TB) *Device {
	t.Helper()
	if r.owner == nil {
		r.owner = r.pair(t, invite.Request{Kind: invite.KindOwner}, "owner")
	}
	return r.owner
}

// PairMember pairs a new member of role (admin, member or viewer) through a member
// invite from the owner, who is paired first if that has not happened.
func (r *Rig) PairMember(t testing.TB, role string) *Device {
	t.Helper()
	switch role {
	case "admin", "member", "viewer":
	default:
		t.Fatalf("harness: PairMember role %q, want admin, member or viewer", role)
	}
	owner := r.PairOwner(t)
	return r.pair(t, invite.Request{Kind: invite.KindMember, Role: role, CreatedBy: owner.MemberID}, role)
}

// PairDevice pairs one more device of the member of of, through a device invite.
func (r *Rig) PairDevice(t testing.TB, of *Device) *Device {
	t.Helper()
	return r.pair(t, invite.Request{Kind: invite.KindDevice, MemberID: of.MemberID, CreatedBy: of.MemberID}, of.Role)
}

// Dial opens a new connection of the paired device d with its own key (not a pairing
// connection), as an app does after a drop.
func (r *Rig) Dial(t testing.TB, d *Device) *client.Client {
	t.Helper()
	return r.dial(t, client.Config{Static: d.Key, DeviceID: d.DeviceID})
}

// pair runs one invite through the handshake with its token and pair.complete, then
// checks that the same connection answers hello as a member of wantRole.
func (r *Rig) pair(t testing.TB, req invite.Request, wantRole string) *Device {
	t.Helper()
	token := r.newInvite(t, req)
	key := noiseKey(t)
	r.Secrets.Add(t, "device noise private key", string(key.Private))
	d := &Device{Key: key, SignKey: p256Key(t), ProofKey: p256Key(t)}
	for label, k := range map[string]*ecdsa.PrivateKey{"device sign private key": d.SignKey, "device proof private key": d.ProofKey} {
		sk, err := k.ECDH()
		if err != nil {
			t.Fatalf("harness: %s: %v", label, err)
		}
		r.Secrets.Add(t, label, string(sk.Bytes()))
	}
	d.Client = r.dial(t, client.Config{Static: key, PairToken: token})
	var res struct {
		MemberID string `json:"member_id"`
		DeviceID string `json:"device_id"`
		Role     string `json:"role"`
	}
	raw := mustCall(t, d.Client, "pair.complete", map[string]any{
		"device_name": "Harness device", "platform": "ios", "display_name": "Harness " + wantRole,
		"sign_pubkey": spki(t, d.SignKey), "proof_pubkey": spki(t, d.ProofKey),
	})
	decode(t, "pair.complete", raw, &res)
	d.DeviceID, d.MemberID, d.Role = res.DeviceID, res.MemberID, res.Role
	if res.Role != wantRole {
		t.Fatalf("harness: pair.complete gave role %q, want %q", res.Role, wantRole)
	}
	var hello struct {
		Member struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"member"`
	}
	decode(t, "hello", mustCall(t, d.Client, "hello", map[string]any{}), &hello)
	if hello.Member.ID != res.MemberID || hello.Member.Role != wantRole {
		t.Fatalf("harness: hello answered member %q role %q, want %q role %q", hello.Member.ID, hello.Member.Role, res.MemberID, wantRole)
	}
	return d
}

// newInvite stores an invite with the committed invite service on the daemon's database
// and returns its token, registered as a secret together with its secret part.
func (r *Rig) newInvite(t testing.TB, req invite.Request) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), Wait)
	defer cancel()
	c, err := invite.New(invite.Config{DB: r.DB, Clock: clock.Real{}}).Create(ctx, req)
	if err != nil {
		t.Fatalf("harness: invite %s: %v", req.Kind, err)
	}
	r.Secrets.Add(t, "pair token", c.Token)
	_, secret, _ := strings.Cut(c.Token, ".")
	r.Secrets.Add(t, "pair token secret", secret)
	return c.Token
}

func noiseKey(t testing.TB) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("harness: device key: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

func p256Key(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("harness: P-256 key: %v", err)
	}
	return k
}

// spki is the Base64 of the 91-byte SubjectPublicKeyInfo of k's public key.
func spki(t testing.TB, k *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatalf("harness: SPKI: %v", err)
	}
	return base64.StdEncoding.EncodeToString(der)
}
