package proof_test

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

func TestF07_A2_challengeIssues32ByteNonceWithExpiresIn60(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleViewer) // auth.challenge is x-min-role viewer
	seen := map[string]bool{}
	for i := range 3 {
		a := r.serve(d.c, "auth.challenge", `{}`, nil)
		if a.Error != nil {
			t.Fatalf("auth.challenge %d: refused with %d %q", i, a.Error.Code, a.code())
		}
		var res map[string]json.RawMessage
		if err := json.Unmarshal(a.Result, &res); err != nil || len(res) != 2 {
			t.Fatalf("auth.challenge result must hold exactly nonce and expires_in, got %d members (%v)", len(res), err)
		}
		var nonce string
		var expires int64
		if json.Unmarshal(res["nonce"], &nonce) != nil || json.Unmarshal(res["expires_in"], &expires) != nil {
			t.Fatal("auth.challenge result members have the wrong types")
		}
		if !regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`).MatchString(nonce) {
			t.Fatal("nonce is not Base64 of 32 bytes with padding")
		}
		if b, err := base64.StdEncoding.Strict().DecodeString(nonce); err != nil || len(b) != 32 {
			t.Fatalf("nonce does not strictly decode to 32 bytes (%d, %v)", len(b), err)
		}
		if expires != 60 {
			t.Fatalf("expires_in = %d, want 60 (seconds)", expires)
		}
		if seen[nonce] {
			t.Fatal("auth.challenge issued the same nonce twice")
		}
		seen[nonce] = true
	}
}

func TestF07_A2_challengeRandFailureIssuesNoNonce(t *testing.T) {
	first := bytes.Repeat([]byte{7}, 32)
	r := newRig(t, &failAfter{data: first})
	d := r.newDevice(rpc.RoleMember)
	if n := r.challenge(d); !bytes.Equal(n, first) {
		t.Fatal("auth.challenge did not take its nonce from Config.Rand")
	}
	a := r.serve(d.c, "auth.challenge", `{}`, nil)
	if a.Error == nil || a.Result != nil {
		t.Fatal("auth.challenge answered a nonce although the random source failed")
	}
}

// failAfter yields data once, then fails every read.
type failAfter struct{ data []byte }

func (f *failAfter) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, errors.New("entropy exhausted")
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestF07_A2_validProofRunsHandler(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "valid proof, server-scoped method")
	n = r.challenge(d)
	r.mustRun(d, reveal, revealAllowed, r.proofFor(d, n, revealAllowed, reveal), "valid proof, project-scoped method")
}

func TestF07_A2_missingProof(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, nil, "no proof member")
	r.mustRefuse(d.c, reveal, revealAllowed, nil, "no proof member, project method")
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "the issued nonce after proofless calls")
}

func TestF07_A2_reusedProof(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	p := r.proofFor(d, r.challenge(d), submitParams, submit)
	r.mustRun(d, submit, submitParams, p, "first use")
	r.mustRefuse(d.c, submit, submitParams, p, "same proof replayed at once")
	r.clk.Advance(time.Second)
	r.mustRefuse(d.c, submit, submitParams, p, "same proof replayed 1 s later")
}

func TestF07_A2_proofForDifferentParams(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	other := strings.Replace(submitParams, `"abc"`, `"abd"`, 1)
	n := r.challenge(d)
	r.mustRefuse(d.c, submit, other, r.proofFor(d, n, submitParams, submit), "proof signed for other params")

	// The hash is over the raw bytes as received, never a re-serialization.
	spaced := `{ "id": "github", "method": "token", "values": {"token": "abc"}, "scope": "server" }`
	n = r.challenge(d)
	r.mustRefuse(d.c, submit, spaced, r.proofFor(d, n, submitParams, submit), "compact text signed, spaced text sent")
	n = r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, spaced, submit), "spaced text signed, compact text sent")
	n = r.challenge(d)
	r.mustRun(d, submit, spaced, r.proofFor(d, n, spaced, submit), "spaced text signed and sent byte for byte")
}

func TestF07_A2_wrongMethodName(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, submitParams, reveal), "proof signed for another method")
	n = r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, submitParams, submit+"x"), "proof signed for a longer method name")
	n = r.challenge(d)
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "control: right method")
}

func TestF07_A2_expiredOver60s(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	p := r.proofFor(d, n, submitParams, submit)
	r.clk.Advance(60*time.Second + time.Millisecond)
	r.mustRefuse(d.c, submit, submitParams, p, "nonce issued 60.001 s ago")

	n = r.challenge(d)
	p = r.proofFor(d, n, submitParams, submit)
	r.clk.Advance(60 * time.Second)
	r.mustRun(d, submit, submitParams, p, "nonce issued exactly 60 s ago (at most 60 s)")
}

func TestF07_A2_otherDeviceNonce(t *testing.T) {
	r := newRig(t, nil)
	a, b := r.newDevice(rpc.RoleMember), r.newDevice(rpc.RoleMember)
	na := r.challenge(a)
	r.mustRefuse(b.c, submit, submitParams, r.proofFor(b, na, submitParams, submit), "B signs A's nonce with B's key")
	na2 := r.challenge(a)
	r.mustRefuse(b.c, submit, submitParams, r.proofFor(a, na2, submitParams, submit), "A's proof sent on B's connection")
	nb := r.challenge(b)
	r.mustRun(b, submit, submitParams, r.proofFor(b, nb, submitParams, submit), "control: B with its own nonce")
}

func TestF07_A2_badSignature(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	stranger, _ := newKey(t)

	n := r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofSig(n, signWith(t, stranger, n, submitParams, submit)), "signed by a key that is not the device's")

	n = r.challenge(d)
	der := signWith(t, d.key, n, submitParams, submit)
	var rs struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &rs); err != nil {
		t.Fatal(err)
	}
	raw := append(rs.R.FillBytes(make([]byte, 32)), rs.S.FillBytes(make([]byte, 32))...)
	r.mustRefuse(d.c, submit, submitParams, r.proofSig(n, raw), "raw r||s instead of DER")

	n = r.challenge(d)
	flipped := signWith(t, d.key, n, submitParams, submit)
	flipped[len(flipped)-1] ^= 0x01
	r.mustRefuse(d.c, submit, submitParams, r.proofSig(n, flipped), "DER signature with a flipped byte")

	n = r.challenge(d)
	base := signWith(t, d.key, n, submitParams, submit)
	for len(base) > 71 { // a 73-byte signature would be refused by the schema (96 Base64 characters) before the proof step
		base = signWith(t, d.key, n, submitParams, submit)
	}
	trailing := append(base, 0x00)
	r.mustRefuse(d.c, submit, submitParams, r.proofSig(n, trailing), "DER signature with trailing bytes")

	// Strict Base64: the same 32 nonce bytes written with non-zero pad bits.
	n = r.challenge(d)
	enc := []byte(b64(n))
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	enc[42] = alphabet[strings.IndexByte(alphabet, enc[42])^1]
	if got, err := base64.StdEncoding.DecodeString(string(enc)); err != nil || !bytes.Equal(got, n) {
		t.Fatal("test setup: the non-canonical nonce must decode leniently to the same bytes")
	}
	sig := r.secrets.Add(t, "signature", b64(signWith(t, d.key, n, submitParams, submit)))
	r.mustRefuse(d.c, submit, submitParams, proofJSON(string(enc), sig), "nonce in non-canonical Base64")

	n = r.challenge(d)
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "control: good signature")
}

func TestF07_A2_highSAccepted(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	var rs struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(signWith(t, d.key, n, submitParams, submit), &rs); err != nil {
		t.Fatal(err)
	}
	order := elliptic.P256().Params().N
	if rs.S.Cmp(new(big.Int).Rsh(order, 1)) <= 0 {
		rs.S.Sub(order, rs.S) // make it high-S; (r, n-s) verifies as well
	}
	high, err := asn1.Marshal(rs)
	if err != nil {
		t.Fatal(err)
	}
	r.mustRun(d, submit, submitParams, r.proofSig(n, high), "high-S DER signature")
}

func TestF07_A2_nonceConsumedOnFailedVerify(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	stranger, _ := newKey(t)
	n := r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofSig(n, signWith(t, stranger, n, submitParams, submit)), "wrong signature")
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, submitParams, submit), "valid signature over the nonce a failed proof consumed")
	n = r.challenge(d)
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, submitParams+" ", submit), "signature over other params")
	r.mustRefuse(d.c, submit, submitParams, r.proofFor(d, n, submitParams, submit), "valid signature after a params mismatch consumed the nonce")
	n = r.challenge(d)
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "control: fresh nonce")
}

func TestF07_A2_earlierStepFailureLeavesNonceUnused(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)

	// Step 4: params fail the schema.
	bad := `{"id":"github","method":"token","values":{},"scope":"nowhere"}`
	n := r.challenge(d)
	r.mustFailWith(d, submit, bad, r.proofFor(d, n, bad, submit), -32602, "invalid_argument", "schema failure with a valid proof")
	r.mustRun(d, submit, submitParams, r.proofFor(d, n, submitParams, submit), "nonce after a schema failure")

	// Step 5: access denied.
	n = r.challenge(d)
	r.mustFailWith(d, reveal, revealDenied, r.proofFor(d, n, revealDenied, reveal), -32000, "permission_denied", "access failure with a valid proof")
	r.mustRun(d, reveal, revealAllowed, r.proofFor(d, n, revealAllowed, reveal), "nonce after an access failure")

	// Step 3: role too low; the router reads the role on every request.
	v := r.newDevice(rpc.RoleViewer)
	n = r.challenge(v)
	p := r.proofFor(v, n, submitParams, submit)
	r.mustFailWith(v, submit, submitParams, p, -32000, "permission_denied", "viewer calling a member method")
	v.c.role.Store(int32(rpc.RoleMember))
	r.mustRun(v, submit, submitParams, p, "same proof once the role allows the call")
}

func TestF07_A2_concurrentSingleUse(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	for round := range 10 {
		p := r.proofFor(d, r.challenge(d), submitParams, submit)
		before := r.ran.Load()
		const racers = 16
		codes := make([]string, racers)
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := range racers {
			wg.Go(func() {
				<-gate
				codes[i] = r.serve(d.c, submit, submitParams, p).code()
			})
		}
		close(gate)
		wg.Wait()
		wins := 0
		for _, c := range codes {
			switch c {
			case "":
				wins++
			case "proof_required":
			default:
				t.Fatalf("round %d: unexpected refusal %q", round, c)
			}
		}
		if wins != 1 || r.ran.Load() != before+1 {
			t.Fatalf("round %d: %d requests won with one nonce and the handler ran %d times, want exactly 1", round, wins, r.ran.Load()-before)
		}
	}
}

func TestF07_A2_concurrentDevicesAreIndependent(t *testing.T) {
	r := newRig(t, nil)
	devs := make([]*device, 8)
	proofs := make([][][]byte, len(devs))
	for i := range devs {
		devs[i] = r.newDevice(rpc.RoleMember)
		for range 8 {
			proofs[i] = append(proofs[i], r.proofFor(devs[i], r.challenge(devs[i]), submitParams, submit))
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := 0
	for i, d := range devs {
		for _, p := range proofs[i] {
			wg.Go(func() {
				if r.serve(d.c, submit, submitParams, p).code() != "" {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	if failed != 0 || r.ran.Load() != 64 {
		t.Fatalf("%d of 64 concurrent valid proofs of 8 devices failed (handler ran %d times)", failed, r.ran.Load())
	}
}

func TestF07_A2_revokedOrUnknownDeviceKeyFailsClosed(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	p := r.proofFor(d, r.challenge(d), submitParams, submit)
	r.keys.remove(d.c.device)
	r.mustRefuse(d.c, submit, submitParams, p, "device has no active proof key (revoked or removed)")

	e := r.newDevice(rpc.RoleMember)
	p = r.proofFor(e, r.challenge(e), submitParams, submit)
	r.keys.set(e.c.device, []byte("not an SPKI"))
	r.mustRefuse(e.c, submit, submitParams, p, "stored proof key is not a P-256 SPKI")

	f := r.newDevice(rpc.RoleMember)
	p = r.proofFor(f, r.challenge(f), submitParams, submit)
	r.mustRun(f, submit, submitParams, p, "control: active device")
}

func TestF07_A2_principalWithoutDeviceFailsClosed(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	n := r.challenge(d)
	p := r.proofFor(d, n, submitParams, submit)
	info, _ := rpc.Lookup(submit)
	req := func(pr rpc.Principal) *rpc.Request {
		return &rpc.Request{ID: 1, Method: submit, Info: info, Params: json.RawMessage(submitParams), Proof: p, Principal: pr}
	}
	if err := r.svc.CheckProof(context.Background(), req(plain{})); err == nil {
		t.Fatal("CheckProof accepted a principal that names no device")
	}
	if err := r.svc.CheckProof(context.Background(), req(d.c)); err != nil {
		t.Fatalf("control: CheckProof refused a valid proof of the device: %v", err)
	}
}

func TestF07_A2_perDeviceCapKeepsNewestAndDropsExpiredFirst(t *testing.T) {
	r := newRig(t, nil)
	a := r.newDevice(rpc.RoleMember)
	var ps [][]byte
	for range 16 + 1 {
		ps = append(ps, r.proofFor(a, r.challenge(a), submitParams, submit))
	}
	r.mustRun(a, submit, submitParams, ps[16], "newest nonce over the per-device cap")
	ok := 1
	for _, p := range ps[:16] {
		if r.serve(a.c, submit, submitParams, p).code() == "" {
			ok++
		}
	}
	if ok > 16 {
		t.Fatalf("%d nonces of one device were usable, want at most the per-device cap of 16", ok)
	}

	// An expired nonce is dropped before any fresh one.
	b := r.newDevice(rpc.RoleMember)
	r.challenge(b)
	r.clk.Advance(61 * time.Second)
	ps = ps[:0]
	for range 16 {
		ps = append(ps, r.proofFor(b, r.challenge(b), submitParams, submit))
	}
	for i, p := range ps {
		r.mustRun(b, submit, submitParams, p, "fresh nonce "+string(rune('a'+i))+" after an expired one")
	}

	// The cap is per device: one device's nonces never evict another's.
	c, e := r.newDevice(rpc.RoleMember), r.newDevice(rpc.RoleMember)
	pc := r.proofFor(c, r.challenge(c), submitParams, submit)
	for range 40 {
		r.challenge(e)
	}
	r.mustRun(c, submit, submitParams, pc, "nonce of a device while another device floods auth.challenge")
}

func TestF07_A2_handlerNeverRunsNothingChanged(t *testing.T) {
	r := newRig(t, nil)
	d, other := r.newDevice(rpc.RoleMember), r.newDevice(rpc.RoleMember)
	garbage := make([]byte, 70)
	if _, err := rand.Read(garbage); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	refuse := func(c rpc.Principal, params string, p []byte, what string) {
		msgs = append(msgs, string(mustMarshal(t, r.mustRefuse(c, submit, params, p, what).Error)))
	}
	refuse(d.c, submitParams, nil, "no proof")
	n := r.challenge(d)
	refuse(d.c, submitParams, r.proofSig(n, garbage), "random signature bytes")
	unissued := bytes.Repeat([]byte{0x5a}, 32)
	refuse(d.c, submitParams, r.proofFor(d, unissued, submitParams, submit), "nonce never issued")
	n = r.challenge(d)
	refuse(d.c, strings.Replace(submitParams, `"abc"`, `"abd"`, 1), r.proofFor(d, n, submitParams, submit), "other params")
	n = r.challenge(other)
	refuse(d.c, submitParams, r.proofFor(d, n, submitParams, submit), "nonce of another device")
	n = r.challenge(d)
	p := r.proofFor(d, n, submitParams, submit)
	r.clk.Advance(2 * time.Minute)
	refuse(d.c, submitParams, p, "expired nonce")
	if r.ran.Load() != 0 {
		t.Fatalf("handler ran %d times across refused proofs", r.ran.Load())
	}
	for _, m := range msgs[1:] {
		if m != msgs[0] {
			t.Fatal("refusals differ between failure kinds; the error must not tell which part of the proof failed")
		}
	}
	r.mustRun(d, submit, submitParams, r.proofFor(d, r.challenge(d), submitParams, submit), "control: valid proof")
}

func TestF07_A2_noSecretsInCheckErrors(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	stranger, _ := newKey(t)
	info, _ := rpc.Lookup(submit)
	n := r.challenge(d)
	bad := r.proofSig(n, signWith(t, stranger, n, submitParams, submit))
	err := r.svc.CheckProof(context.Background(), &rpc.Request{ID: 1, Method: submit, Info: info, Params: json.RawMessage(submitParams), Proof: bad, Principal: d.c})
	if err == nil {
		t.Fatal("CheckProof accepted a signature of another key")
	}
	r.secrets.AssertAbsent(t, "CheckProof error", []byte(err.Error()))
	n = r.challenge(d)
	good := r.proofFor(d, n, submitParams, submit)
	if err := r.svc.CheckProof(context.Background(), &rpc.Request{ID: 2, Method: submit, Info: info, Params: json.RawMessage(submitParams), Proof: good, Principal: d.c}); err != nil {
		t.Fatalf("control: CheckProof refused a valid proof: %v", err)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
