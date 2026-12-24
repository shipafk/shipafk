package invite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

var tokenRe = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}\.[a-z2-7]{26}$`)

func sha256Sum(b []byte) []byte { s := sha256.Sum256(b); return s[:] }

const (
	ttlShort  = 5 * time.Minute // owner and device invites (SPEC 3.5, PAIR-EDGES)
	ttlMember = 24 * time.Hour  // member invites (PROTOCOL 5, PAIR-EDGES)
)

// F-06 AC3: a pairing code older than 5 minutes is refused with pair_token_expired over
// a real handshake, and no device row is created.
func TestF06_A3_expiredTokenPairTokenExpiredNoDeviceRow(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	e.clk.Advance(ttlShort + time.Millisecond)
	if got := e.handshake(c.Token); got != noise.CodePairTokenExpired {
		t.Fatalf("expired token: code %q, want %q", got, noise.CodePairTokenExpired)
	}
	if n := e.count("devices"); n != 0 {
		t.Fatalf("devices rows = %d, want 0", n)
	}
	if r := e.row(c.ID); r.usedAt.Valid {
		t.Fatal("an expired invite was marked used")
	}
}

// F-06 AC3: an already used pairing code is refused with pair_token_expired; the first
// accepted handshake sets used_at on the injected clock.
func TestF06_A3_usedTokenPairTokenExpired(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	e.clk.Advance(time.Minute)
	if got := e.handshake(c.Token); got != "" {
		t.Fatalf("first use: code %q, want accept", got)
	}
	r := e.row(c.ID)
	if !r.usedAt.Valid || r.usedAt.Int64 != e.clk.Now().UnixMilli() {
		t.Fatalf("used_at = %v, want %d", r.usedAt, e.clk.Now().UnixMilli())
	}
	if got := e.handshake(c.Token); got != noise.CodePairTokenExpired {
		t.Fatalf("second use: code %q, want %q", got, noise.CodePairTokenExpired)
	}
	if n := e.count("devices"); n != 0 {
		t.Fatalf("devices rows = %d, want 0", n)
	}
}

// F-06 AC3 boundary: owner and device invites live 5 minutes, member invites 24 hours
// (PAIR-EDGES); just inside the TTL accepts, just past it is pair_token_expired.
func TestF06_A3_ttlBoundaryPerKind(t *testing.T) {
	for _, tc := range []struct {
		kind Kind
		ttl  time.Duration
	}{{KindOwner, ttlShort}, {KindDevice, ttlShort}, {KindMember, ttlMember}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			e := newEnv(t)
			req := Request{Kind: tc.kind}
			switch tc.kind {
			case KindDevice:
				m := e.addMember("owner", false)
				req.MemberID, req.CreatedBy = m, m
			case KindMember:
				req.Role, req.ProjectIDs, req.CreatedBy = "admin", []string{}, e.addMember("owner", false)
			}
			// A second live owner invite would REPLACE the first (PAIR-EDGES), so the owner
			// case creates the one that must expire in a store of its own.
			e2 := e
			if tc.kind == KindOwner {
				e2 = newEnv(t)
			}
			in, out := e.create(req), e2.create(req)
			want := start.Add(tc.ttl).UnixMilli()
			if in.ExpiresAt.UnixMilli() != want || e.row(in.ID).expiresAt != want {
				t.Fatalf("expires_at = %d (row %d), want %d", in.ExpiresAt.UnixMilli(), e.row(in.ID).expiresAt, want)
			}
			e.clk.Advance(tc.ttl - time.Millisecond)
			if got := e.handshake(in.Token); got != "" {
				t.Fatalf("1 ms before expiry: code %q, want accept", got)
			}
			if e2 == e {
				e.clk.Advance(2 * time.Millisecond)
			} else {
				e2.clk.Advance(tc.ttl + time.Millisecond)
			}
			if got := e2.handshake(out.Token); got != noise.CodePairTokenExpired {
				t.Fatalf("1 ms after expiry: code %q, want %q", got, noise.CodePairTokenExpired)
			}
		})
	}
}

// F-32: an owner or device invite may ask for one hour. It ends then, and not before.
func TestF32_requestTTLOfOneHourForOwnerAndDeviceInvites(t *testing.T) {
	for _, kind := range []Kind{KindOwner, KindDevice} {
		t.Run(string(kind), func(t *testing.T) {
			newInvite := func() (*env, Created) {
				e := newEnv(t)
				req := Request{Kind: kind, TTL: time.Hour}
				if kind == KindDevice {
					req.MemberID = e.addMember("owner", false)
				}
				return e, e.create(req)
			}
			e, c := newInvite()
			want := start.Add(time.Hour).UnixMilli()
			if c.ExpiresAt.UnixMilli() != want || e.row(c.ID).expiresAt != want {
				t.Fatalf("expires_at = %d (row %d), want %d", c.ExpiresAt.UnixMilli(), e.row(c.ID).expiresAt, want)
			}
			e.clk.Advance(time.Hour - time.Millisecond)
			if got := e.handshake(c.Token); got != "" {
				t.Fatalf("1 ms before expiry: code %q, want accept", got)
			}
			late, out := newInvite()
			late.clk.Advance(time.Hour + time.Millisecond)
			if got := late.handshake(out.Token); got != noise.CodePairTokenExpired {
				t.Fatalf("1 ms after expiry: code %q, want %q", got, noise.CodePairTokenExpired)
			}
		})
	}
}

// F-32: a lifetime below zero or over one hour is refused, and a member invite takes none.
// Nothing is stored.
func TestF32_requestTTLRefused(t *testing.T) {
	e := newEnv(t)
	m := e.addMember("owner", false)
	for name, r := range map[string]Request{
		"negative owner":    {Kind: KindOwner, TTL: -time.Second},
		"negative device":   {Kind: KindDevice, MemberID: m, TTL: -time.Second},
		"long owner":        {Kind: KindOwner, TTL: time.Hour + time.Millisecond},
		"long device":       {Kind: KindDevice, MemberID: m, TTL: time.Hour + time.Millisecond},
		"member one minute": {Kind: KindMember, Role: "member", CreatedBy: m, TTL: time.Minute},
		"member 24 hours":   {Kind: KindMember, Role: "member", CreatedBy: m, TTL: 24 * time.Hour},
		"member below zero": {Kind: KindMember, Role: "member", CreatedBy: m, TTL: -time.Second},
	} {
		if _, err := e.svc.Create(context.Background(), r); err == nil {
			t.Errorf("%s: Create accepted the request", name)
		}
	}
	if n := e.count("invites"); n != 0 {
		t.Errorf("invites rows = %d, want 0", n)
	}
}

// PROTOCOL 3.7 order: the secret is checked before expiry and use, so a wrong secret on an
// expired or used invite is pair_token_invalid and counts as a failure.
func TestF06_A3_wrongSecretOnExpiredOrUsedInviteIsInvalid(t *testing.T) {
	e := newEnv(t)
	m := e.addMember("owner", false)
	used, expired := e.owner(), e.create(Request{Kind: KindDevice, MemberID: m, CreatedBy: m})
	if got := e.handshake(used.Token); got != "" {
		t.Fatalf("first use: code %q, want accept", got)
	}
	e.clk.Advance(ttlShort + time.Millisecond)
	for name, c := range map[string]Created{"used": used, "expired": expired} {
		if got := e.handshake(wrongToken(t, c.Token)); got != noise.CodePairTokenInvalid {
			t.Fatalf("%s invite, wrong secret: code %q, want %q", name, got, noise.CodePairTokenInvalid)
		}
		if f := e.row(c.ID).failed; f != 1 {
			t.Fatalf("%s invite: failed = %d, want 1", name, f)
		}
	}
}

// Unknown invites and malformed tokens are pair_token_invalid without an error, and leave
// the real invite usable; a well-formed unknown id gives the same code as a wrong secret.
func TestF06_A3_unknownInviteAndMalformedTokensInvalid(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	_, sec, _ := strings.Cut(c.Token, ".")
	unknown := e.ids.ULID() + "." + sec
	for name, tok := range map[string]string{
		"unknown invite":   unknown,
		"empty":            "",
		"no dot":           c.ID + sec,
		"upper secret":     c.ID + "." + strings.ToUpper(sec),
		"short secret":     c.ID + "." + sec[:25],
		"long secret":      c.ID + "." + sec + "a",
		"lower invite id":  strings.ToLower(c.ID) + "." + sec,
		"padded secret":    c.Token + "======",
		"bad alphabet":     c.ID + "." + sec[:25] + "1",
		"trailing newline": c.Token + "\n",
	} {
		code, err := e.svc.Redeem(context.Background(), tok)
		if err != nil || code != noise.CodePairTokenInvalid {
			t.Fatalf("%s: code %q err %v, want %q", name, code, err, noise.CodePairTokenInvalid)
		}
	}
	if got := e.handshake(c.Token); got != "" {
		t.Fatalf("right token after malformed attempts: code %q, want accept", got)
	}
}

// The secret decoder is strict: the last base32 character of a 16-byte secret carries two
// pad bits, and a token with non-zero pad bits is not the right secret.
func TestF06_A3_nonCanonicalSecretPadBitsInvalid(t *testing.T) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	e := newEnv(t)
	c := e.owner()
	last := strings.IndexByte(alphabet, c.Token[len(c.Token)-1])
	if last < 0 || last&3 != 0 {
		t.Fatal("Create returned a secret with non-zero pad bits")
	}
	for _, pad := range []int{1, 2, 3} {
		tok := c.Token[:len(c.Token)-1] + string(alphabet[last|pad])
		code, err := e.svc.Redeem(context.Background(), tok)
		if err != nil || code != noise.CodePairTokenInvalid {
			t.Fatalf("pad bits %d: code %q err %v, want %q", pad, code, err, noise.CodePairTokenInvalid)
		}
	}
	if r := e.row(c.ID); r.usedAt.Valid {
		t.Fatal("a non-canonical secret burned the invite")
	}
	if got := e.handshake(c.Token); got != "" {
		t.Fatalf("canonical token afterwards: code %q, want accept", got)
	}
}

// Single use under a race: concurrent redemptions of one token, exactly one wins.
func TestF06_A3_concurrentRedemptionExactlyOneWins(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	const n = 8
	codes := make([]noise.RejectCode, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], errs[i] = e.svc.Redeem(context.Background(), c.Token)
		}()
	}
	wg.Wait()
	wins := 0
	for i := range n {
		switch {
		case errs[i] != nil:
			t.Fatalf("redeem %d: %v", i, errs[i])
		case codes[i] == "":
			wins++
		case codes[i] != noise.CodePairTokenExpired:
			t.Fatalf("redeem %d: code %q, want accept or %q", i, codes[i], noise.CodePairTokenExpired)
		}
	}
	if wins != 1 {
		t.Fatalf("%d redemptions accepted, want exactly 1", wins)
	}
	if !e.row(c.ID).usedAt.Valid {
		t.Fatal("used_at not set after the winning redemption")
	}
}

// A revoked invite is refused with a pairing reject code.
func TestF06_A3_revokedInviteRefused(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	if err := e.svc.Revoke(context.Background(), c.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := e.handshake(c.Token); got != noise.CodePairTokenInvalid && got != noise.CodePairTokenExpired {
		t.Fatalf("revoked invite: code %q, want a pairing reject", got)
	}
}

// PAIR-EDGES: a new owner invite replaces an unused one.
func TestF06_A3_newOwnerInviteReplacesUnusedOne(t *testing.T) {
	e := newEnv(t)
	old, cur := e.owner(), e.owner()
	if got := e.handshake(old.Token); got != noise.CodePairTokenInvalid && got != noise.CodePairTokenExpired {
		t.Fatalf("replaced owner invite: code %q, want a pairing reject", got)
	}
	if got := e.handshake(cur.Token); got != "" {
		t.Fatalf("current owner invite: code %q, want accept", got)
	}
}

// SPEC 3.5 and PROTOCOL 3.7: the token is <invite_id>.<128-bit secret>, the secret comes
// from crypto/rand, only SHA-256 of the 16 secret bytes is stored, and the plaintext is
// returned once: never in the database files nor in List.
func TestF06_A3_createStoresOnlyHashOfRandomSecret(t *testing.T) {
	e := newEnv(t)
	seen := map[string]bool{}
	var all []Created
	for range 50 {
		c := e.owner()
		all = append(all, c)
		if !tokenRe.MatchString(c.Token) || inviteID(c.Token) != c.ID || !id.Valid(c.ID) {
			t.Fatal("token is not <invite ULID>.<26 lowercase base32 chars> naming the invite")
		}
		if seen[c.Token] {
			t.Fatal("two invites got the same token")
		}
		seen[c.Token] = true
	}
	c := all[len(all)-1]
	_, sec, _ := strings.Cut(c.Token, ".")
	raw, err := b32.DecodeString(strings.ToUpper(sec))
	if err != nil || len(raw) != 16 {
		t.Fatal("secret is not 16 bytes of base32")
	}
	if !bytes.Equal(e.row(c.ID).hash, sha256Sum(raw)) {
		t.Fatal("token_hash is not SHA-256 of the 16 secret bytes")
	}
	list, err := e.svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	e.secrets.AssertAbsent(t, "List result", []byte(fmt.Sprintf("%+v", list)))
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(e.path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, raw) || bytes.Contains(b, []byte(sec)) || bytes.Contains(b, []byte(c.Token)) {
			t.Fatalf("database file %q holds the plaintext secret", "state.db"+suffix)
		}
	}
	e.open()
}

// The invite row binds kind, role, member and projects; List reports them. Requests the
// invites table cannot hold are refused and store nothing.
func TestF06_A3_inviteBindsKindRoleAndMember(t *testing.T) {
	e := newEnv(t)
	owner := e.addMember("owner", false)
	proj := e.ids.ULID()
	mem := e.create(Request{Kind: KindMember, Role: "viewer", ProjectIDs: []string{proj}, CreatedBy: owner})
	dev := e.create(Request{Kind: KindDevice, MemberID: owner, CreatedBy: owner})
	r := e.row(mem.ID)
	if r.kind != "member" || r.role.String != "viewer" || r.memberID.Valid || r.createdBy.String != owner || r.projectIDs != `["`+proj+`"]` {
		t.Fatalf("member invite row = kind %q role %v member %v by %v projects %s", r.kind, r.role, r.memberID, r.createdBy, r.projectIDs)
	}
	r = e.row(dev.ID)
	if r.kind != "device" || r.role.Valid || r.memberID.String != owner || r.createdBy.String != owner {
		t.Fatalf("device invite row = kind %q role %v member %v by %v", r.kind, r.role, r.memberID, r.createdBy)
	}
	list, err := e.svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]Invite{}
	for _, in := range list {
		got[in.ID] = in
	}
	if m := got[mem.ID]; m.Kind != KindMember || m.Role != "viewer" || len(m.ProjectIDs) != 1 || m.ProjectIDs[0] != proj || m.CreatedBy != owner {
		t.Fatalf("List member invite = %+v", m)
	}
	if d := got[dev.ID]; d.Kind != KindDevice || d.MemberID != owner || !d.ExpiresAt.Equal(dev.ExpiresAt) || d.Failed != 0 || !d.UsedAt.IsZero() {
		t.Fatalf("List device invite = %+v", d)
	}
	before := e.count("invites")
	for name, bad := range map[string]Request{
		"member without role": {Kind: KindMember, CreatedBy: owner},
		"member role owner":   {Kind: KindMember, Role: "owner", CreatedBy: owner},
		"device no member":    {Kind: KindDevice, CreatedBy: owner},
		"owner with role":     {Kind: KindOwner, Role: "admin"},
		"unknown kind":        {Kind: "guest"},
	} {
		if _, err := e.svc.Create(context.Background(), bad); err == nil {
			t.Fatalf("%s: Create succeeded", name)
		}
	}
	if n := e.count("invites"); n != before {
		t.Fatalf("refused requests stored %d rows", n-before)
	}
}

// SPEC 8.2 and PAIR-EDGES: 25 active members per server and 10 active devices per member,
// checked at invite creation; removed members and revoked devices do not count.
func TestF06_A3_limitsCheckedAtCreation(t *testing.T) {
	e := newEnv(t)
	owner := e.addMember("owner", false)
	for range 23 {
		e.addMember("member", false)
	}
	e.addMember("viewer", true)
	member := Request{Kind: KindMember, Role: "member", ProjectIDs: []string{}, CreatedBy: owner}
	e.create(member) // 24 active members
	last := e.addMember("member", false)
	if _, err := e.svc.Create(context.Background(), member); !errors.Is(err, ErrLimit) {
		t.Fatalf("member invite at 25 active members: err %v, want ErrLimit", err)
	}
	if _, err := e.db.Exec(`UPDATE members SET removed_at = ? WHERE id = ?`, start.UnixMilli(), last); err != nil {
		t.Fatal(err)
	}
	e.create(member)

	device := Request{Kind: KindDevice, MemberID: owner, CreatedBy: owner}
	for range 9 {
		e.addDevice(owner, false)
	}
	e.addDevice(owner, true)
	e.create(device) // 9 active devices
	e.addDevice(owner, false)
	if _, err := e.svc.Create(context.Background(), device); !errors.Is(err, ErrLimit) {
		t.Fatalf("device invite at 10 active devices: err %v, want ErrLimit", err)
	}
}

// F-06 AC4: five wrong tokens against one invite each give pair_token_invalid and add one
// to invites.failed; a sixth attempt with the right token is refused (pair_token_expired)
// and does not burn the invite.
func TestF06_A4_fiveWrongThenRightTokenRefused(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	for i := 1; i <= 5; i++ {
		if got := e.handshake(wrongToken(t, c.Token)); got != noise.CodePairTokenInvalid {
			t.Fatalf("wrong token %d: code %q, want %q", i, got, noise.CodePairTokenInvalid)
		}
		if f := e.row(c.ID).failed; f != i {
			t.Fatalf("after %d wrong tokens failed = %d", i, f)
		}
	}
	if got := e.handshake(c.Token); got != noise.CodePairTokenExpired {
		t.Fatalf("right token after 5 failures: code %q, want %q", got, noise.CodePairTokenExpired)
	}
	if r := e.row(c.ID); r.usedAt.Valid || r.failed != 5 {
		t.Fatalf("after the refused right token: used %v failed %d, want unused and 5", r.usedAt.Valid, r.failed)
	}
}

// Boundary of AC4: four failures still let the right token in.
func TestF06_A4_fourWrongThenRightAccepted(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	for range 4 {
		if got := e.handshake(wrongToken(t, c.Token)); got != noise.CodePairTokenInvalid {
			t.Fatalf("wrong token: code %q", got)
		}
	}
	if got := e.handshake(c.Token); got != "" {
		t.Fatalf("right token after 4 failures: code %q, want accept", got)
	}
}

// AC4 counts per invite: failures against one invite do not lock another.
func TestF06_A4_failuresCountPerInvite(t *testing.T) {
	e := newEnv(t)
	owner := e.addMember("owner", false)
	a := e.create(Request{Kind: KindDevice, MemberID: owner, CreatedBy: owner})
	b := e.create(Request{Kind: KindDevice, MemberID: owner, CreatedBy: owner})
	for range 5 {
		if code, err := e.svc.Redeem(context.Background(), wrongToken(t, a.Token)); err != nil || code != noise.CodePairTokenInvalid {
			t.Fatalf("wrong token: code %q err %v", code, err)
		}
	}
	if f := e.row(b.ID).failed; f != 0 {
		t.Fatalf("other invite failed = %d, want 0", f)
	}
	if got := e.handshake(b.Token); got != "" {
		t.Fatalf("other invite: code %q, want accept", got)
	}
}

// AC4 lockout is persisted: a restart of the store does not reset it.
func TestF06_A4_lockoutSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	for range 5 {
		if code, err := e.svc.Redeem(context.Background(), wrongToken(t, c.Token)); err != nil || code != noise.CodePairTokenInvalid {
			t.Fatalf("wrong token: code %q err %v", code, err)
		}
	}
	e.restart()
	if got := e.handshake(c.Token); got != noise.CodePairTokenExpired {
		t.Fatalf("right token after restart: code %q, want %q", got, noise.CodePairTokenExpired)
	}
}

// AC4 under concurrency: parallel wrong attempts keep invites.failed exact.
func TestF06_A4_concurrentWrongAttemptsCountExactly(t *testing.T) {
	e := newEnv(t)
	c := e.owner()
	const n = 20
	wrong := make([]string, n)
	for i := range wrong {
		wrong[i] = wrongToken(t, c.Token)
	}
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, err := e.svc.Redeem(context.Background(), wrong[i])
			if err == nil && code != noise.CodePairTokenInvalid {
				err = fmt.Errorf("code %q, want %q", code, noise.CodePairTokenInvalid)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("wrong token: %v", err)
		}
	}
	if f := e.row(c.ID).failed; f != n {
		t.Fatalf("failed = %d after %d concurrent wrong tokens", f, n)
	}
	if code, err := e.svc.Redeem(context.Background(), c.Token); err != nil || code != noise.CodePairTokenExpired {
		t.Fatalf("right token: code %q err %v, want %q", code, err, noise.CodePairTokenExpired)
	}
}

// AC4 reviewer focus: the hash comparison is constant-time (crypto/subtle), never a
// short-circuiting byte comparison.
func TestF06_A4_secretCompareIsConstantTime(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var src []byte
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src = append(src, b...)
	}
	if !bytes.Contains(src, []byte("subtle.ConstantTimeCompare(")) {
		t.Fatal("the package does not compare the token hash with subtle.ConstantTimeCompare")
	}
	for _, bad := range []string{"bytes.Equal(", "bytes.Compare(", "reflect.DeepEqual("} {
		if bytes.Contains(src, []byte(bad)) {
			t.Fatalf("the package uses %s; hashes must be compared in constant time", bad)
		}
	}
}
