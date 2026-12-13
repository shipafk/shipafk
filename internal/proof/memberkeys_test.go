package proof_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

// memberKeys is a real store with member rows, read through *member.Service, the daemon's
// proof key source (S31 ProofPublicKey).
type memberKeys struct {
	t    *testing.T
	svc  *member.Service
	exec func(query string, args ...any)
	n    int
}

func newMemberKeys(t *testing.T) *memberKeys {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	m := &memberKeys{t: t, svc: member.New(member.Config{DB: db, Clock: clock.NewFake(start)})}
	m.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	return m
}

// add inserts a member and one device with spki as its proof key and returns the ids.
func (m *memberKeys) add(spki []byte, role string, revoked, removed bool) (memberID, deviceID string) {
	m.t.Helper()
	m.n++
	memberID, deviceID = idN("01JM", m.n), idN("01JD", m.n)
	var removedAt, revokedAt any
	if removed {
		removedAt = start.UnixMilli()
	}
	if revoked {
		revokedAt = start.UnixMilli()
	}
	noise := make([]byte, 32)
	if _, err := rand.Read(noise); err != nil {
		m.t.Fatal(err)
	}
	m.exec(`INSERT INTO members (id, display_name, role, created_at, removed_at) VALUES (?, ?, ?, ?, ?)`,
		memberID, "Member", role, start.UnixMilli(), removedAt)
	m.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at, revoked_at)
		VALUES (?, ?, 'Phone', 'ios', ?, ?, ?, ?, ?)`, deviceID, memberID, noise, spki, spki, start.UnixMilli(), revokedAt)
	return memberID, deviceID
}

func idN(prefix string, n int) string {
	const digits = "0123456789"
	b := []byte(prefix + "0000000000000000000000")
	for i := len(b) - 1; n > 0 && i >= len(prefix); i-- {
		b[i] = digits[n%10]
		n /= 10
	}
	return string(b)
}

func TestF07_A2_memberProofPublicKeyActiveDevicesOnly(t *testing.T) {
	m := newMemberKeys(t)
	_, spki := newKey(t)
	ctx := context.Background()
	_, active := m.add(spki, "member", false, false)
	got, err := m.svc.ProofPublicKey(ctx, active)
	if err != nil || !bytes.Equal(got, spki) {
		t.Fatalf("ProofPublicKey of an active device: %d bytes, err %v; want its proof_pubkey", len(got), err)
	}
	_, revoked := m.add(spki, "member", true, false)
	_, removed := m.add(spki, "member", false, true)
	for what, id := range map[string]string{"revoked device": revoked, "removed member": removed, "unknown device": idN("01JX", 1)} {
		if key, err := m.svc.ProofPublicKey(ctx, id); err == nil || key != nil {
			t.Fatalf("ProofPublicKey of a %s returned a key", what)
		}
	}
}

// With the real key source, a device revoked after it got its nonce cannot use it.
func TestF07_A2_revokedDeviceThroughMemberServiceFailsClosed(t *testing.T) {
	m := newMemberKeys(t)
	r := newRigKeys(t, nil, m.svc)
	key, spki := newKey(t)
	memberID, deviceID := m.add(spki, "member", false, false)
	d := &device{c: &caller{member: memberID, device: deviceID}, key: key}
	d.c.role.Store(int32(rpc.RoleMember))

	r.mustRun(d, submit, submitParams, r.proofFor(d, r.challenge(d), submitParams, submit), "active device, key from the store")
	p := r.proofFor(d, r.challenge(d), submitParams, submit)
	m.exec(`UPDATE devices SET revoked_at = ? WHERE id = ?`, start.UnixMilli(), deviceID)
	r.mustRefuse(d.c, submit, submitParams, p, "device revoked after auth.challenge")
}
