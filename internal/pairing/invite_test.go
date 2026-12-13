package pairing_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/pairing"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// S37: the invite behind `<cli> pair` (ctl pair.invite), on a temp store with an injected
// clock. PAIR-EDGES (adopted): an owner invite when no owner exists, else a device invite
// for the owner; re-running while an owner invite is unused replaces it; owner and device
// invites live 5 minutes.

var start = time.UnixMilli(1765000000000).UTC()

type inviteEnv struct {
	db      *sql.DB
	clk     *clock.Fake
	srv     *identity.Server
	invites *invite.Service
	svc     *pairing.Service
	links   []string // tokens handed to Link, in order
}

func newInviteEnv(t *testing.T) *inviteEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	e := &inviteEnv{db: db, clk: clock.NewFake(start), srv: srv}
	e.invites = invite.New(invite.Config{DB: db, Clock: e.clk})
	e.svc = pairing.New(pairing.Config{DB: db, Invites: e.invites, Server: srv, Link: func(token string) (string, error) {
		e.links = append(e.links, token)
		return "link:" + token, nil
	}})
	return e
}

func (e *inviteEnv) invite(t *testing.T) (pairing.Invitation, string) {
	t.Helper()
	inv, err := e.svc.Invite(context.Background())
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if len(e.links) == 0 {
		t.Fatal("Invite never asked Link for the pairing string")
	}
	token := e.links[len(e.links)-1]
	if inv.URI != "link:"+token {
		t.Fatalf("Invitation.URI is not the string Link built for the new token")
	}
	return inv, token
}

func (e *inviteEnv) redeem(t *testing.T, token string) noise.RejectCode {
	t.Helper()
	code, err := e.invites.Redeem(context.Background(), token)
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	return code
}

func (e *inviteEnv) row(t *testing.T, token string) (kind string, member sql.NullString) {
	t.Helper()
	inviteID, _, _ := strings.Cut(token, ".")
	if err := e.db.QueryRow(`SELECT kind, member_id FROM invites WHERE id = ?`, inviteID).Scan(&kind, &member); err != nil {
		t.Fatalf("invite row of the new token: %v", err)
	}
	return kind, member
}

func (e *inviteEnv) unusedOwnerInvites(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM invites WHERE kind = 'owner' AND used_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *inviteEnv) addOwner(t *testing.T) string {
	t.Helper()
	mid := id.NewGenerator(e.clk.Now).ULID()
	if _, err := e.db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', ?)`,
		mid, e.clk.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	return mid
}

func TestF06_A1_inviteOnFreshServerIsOwnerInviteFor5MinutesWithFingerprint(t *testing.T) {
	e := newInviteEnv(t)
	inv, token := e.invite(t)
	if inv.Kind != invite.KindOwner {
		t.Errorf("Kind %q on a fresh server, want owner", inv.Kind)
	}
	if kind, _ := e.row(t, token); kind != "owner" {
		t.Errorf("stored invite kind %q, want owner", kind)
	}
	if want := e.srv.ID()[:8]; inv.Fingerprint != want || !strings.HasPrefix(inv.Fingerprint, "srv_") {
		t.Errorf("Fingerprint %q, want %q (first 8 characters of server_id incl. srv_)", inv.Fingerprint, want)
	}
	if want := start.Add(5 * time.Minute); !inv.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt %v, want %v (5 minutes on the injected clock)", inv.ExpiresAt, want)
	}
}

func TestF06_A1_secondInviteBeforeUseReplacesTheFirst(t *testing.T) {
	e := newInviteEnv(t)
	_, first := e.invite(t)
	_, second := e.invite(t)
	if first == second {
		t.Fatal("the second pair returned the same token")
	}
	if n := e.unusedOwnerInvites(t); n != 1 {
		t.Errorf("%d unused owner invites after two pairs, want 1 (PAIR-EDGES: replaced)", n)
	}
	if code := e.redeem(t, first); code == "" {
		t.Error("the replaced first token was accepted, want it refused")
	}
	if code := e.redeem(t, second); code != "" {
		t.Errorf("the second token was refused with %q, want accepted", code)
	}
	if code := e.redeem(t, second); code == "" {
		t.Error("the second token was accepted twice, want the burnt token refused")
	}
}

func TestF06_A1_ownerInviteExpiresAfter5MinutesOnInjectedClock(t *testing.T) {
	e := newInviteEnv(t)
	_, stale := e.invite(t)
	e.clk.Advance(5*time.Minute + time.Millisecond)
	if code := e.redeem(t, stale); code != noise.CodePairTokenExpired {
		t.Errorf("token after 5 minutes: code %q, want %q", code, noise.CodePairTokenExpired)
	}
	inv, fresh := e.invite(t)
	if want := e.clk.Now().Add(5 * time.Minute); !inv.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt %v, want %v", inv.ExpiresAt, want)
	}
	e.clk.Advance(5*time.Minute - time.Millisecond)
	if code := e.redeem(t, fresh); code != "" {
		t.Errorf("token just inside 5 minutes: code %q, want accepted", code)
	}
}

func TestF06_A1_inviteWhenOwnerExistsIsDeviceInviteForTheOwner(t *testing.T) {
	e := newInviteEnv(t)
	owner := e.addOwner(t)
	inv, token := e.invite(t)
	if inv.Kind != invite.KindDevice {
		t.Errorf("Kind %q with an owner, want device", inv.Kind)
	}
	kind, member := e.row(t, token)
	if kind != "device" || !member.Valid || member.String != owner {
		t.Errorf("stored invite kind %q member %v, want a device invite for the owner %s", kind, member, owner)
	}
	if want := start.Add(5 * time.Minute); !inv.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt %v, want %v (device invites live 5 minutes)", inv.ExpiresAt, want)
	}
	if inv.Fingerprint != e.srv.ID()[:8] {
		t.Errorf("Fingerprint %q, want %q", inv.Fingerprint, e.srv.ID()[:8])
	}
}

func TestF06_A1_inviteFailsWhenTheStringCannotBeBuilt(t *testing.T) {
	e := newInviteEnv(t)
	boom := errors.New("pairing string over 1,024 bytes")
	svc := pairing.New(pairing.Config{DB: e.db, Invites: e.invites, Server: e.srv, Link: func(string) (string, error) { return "", boom }})
	inv, err := svc.Invite(context.Background())
	if err == nil {
		t.Fatal("Invite succeeded although Link failed")
	}
	if inv.URI != "" {
		t.Error("a failed Invite still returned a pairing string")
	}
}
