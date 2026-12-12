package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Slice S11, protocol addendum B: the push wire (PUSH-WIRE, D-52). The answer
// fixes the push domain prefix "push/1" 0x00, Ed25519 by the server signing
// key (P-256 by the device signing key for registrations, SPEC 6.5), HPKE base
// mode DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305 sealed to the
// device Noise key with plaintext JSON {title, body, ids} and an AAD binding
// server_id and the device key, and the additive kind alert|withdraw. The field
// encoding inside the signed bytes is the normative choice of PROTOCOL.md, so
// this oracle checks only what the answer fixes. Keys come from the section 8
// labels of each case: <name>/server_sign, <name>/sign, <name>/noise.

const s11PushFile = "push.json"

var s11Prefix = []byte("push/1\x00")

// s11Vectors reads a vector file as generic JSON objects.
func s11Vectors(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var f struct {
		Vectors []map[string]any `json:"vectors"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("push.json: %v", err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("push.json has no vectors")
	}
	seen := map[string]bool{}
	for i, v := range f.Vectors {
		n, _ := v["name"].(string)
		if n == "" || seen[n] {
			t.Fatalf("push.json vector %d: name %q missing or repeated", i, n)
		}
		seen[n] = true
	}
	return f.Vectors
}

func s11Committed(t *testing.T) []map[string]any {
	t.Helper()
	return s11Vectors(t, readFile(t, filepath.Join("..", "..", "vectors"), s11PushFile))
}

func s11Hex(t *testing.T, v map[string]any, key string) []byte {
	t.Helper()
	s, _ := v[key].(string)
	b, err := hex.DecodeString(s)
	if err != nil || s != strings.ToLower(s) {
		t.Fatalf("vector %v: %s is not lowercase hex", v["name"], key)
	}
	return b
}

// s11Bytes decodes a member written as lowercase hex (section 8) or as
// Base64 with padding (the wire form of sealed, SPEC 6.5).
func s11Bytes(t *testing.T, v map[string]any, key string) []byte {
	t.Helper()
	s, _ := v[key].(string)
	if b, err := hex.DecodeString(s); err == nil && s == strings.ToLower(s) {
		return b
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("vector %v: %s is neither hex nor Base64", v["name"], key)
	}
	return b
}

// s11Signature reports which key signed the case: "ed25519" for the server
// key of <name>/server_sign, "p256" for the device key of <name>/sign, or "".
func s11Signature(name string, signed, sig []byte) string {
	if ed25519.Verify(ed25519.NewKeyFromSeed(secret(name, "server_sign")).Public().(ed25519.PublicKey), signed, sig) {
		return "ed25519"
	}
	d := sha256.Sum256(signed)
	if ecdsa.VerifyASN1(&p256Key(secret(name, "sign")).PublicKey, d[:], sig) {
		return "p256"
	}
	return ""
}

// The S09 files are frozen as well (APPS-FREEZE): S11 adds push.json only.
var s09VectorSHA256 = map[string]string{
	"relay.json":   "6d073639c93714325bf637f5c3860570a20500a14d51b6c1b4eecf4f3a711077",
	"pairing.json": "1786e96592f1ef7661bec33015ddce052fd6d085941b5562cae144269613c182",
}

func TestF02_A1_s09VectorFilesFrozen(t *testing.T) {
	committed := filepath.Join("..", "..", "vectors")
	dir := gen(t)
	for f, want := range s09VectorSHA256 {
		for _, d := range []string{committed, dir} {
			s := sha256.Sum256(readFile(t, d, f))
			if got := hex.EncodeToString(s[:]); got != want {
				t.Errorf("%s in %s changed: sha256 %s, want %s", f, d, got, want)
			}
		}
	}
}

func TestF02_A1_pushVectorGeneratedCommittedAndVerified(t *testing.T) {
	committed := filepath.Join("..", "..", "vectors")
	a, b := gen(t), gen(t)
	x := readFile(t, a, s11PushFile)
	s11Vectors(t, x)
	want, err := os.ReadFile(filepath.Join(committed, s11PushFile))
	if err != nil {
		t.Fatalf("committed vector file missing: %v", err)
	}
	// Deterministic generation must match the committed file byte for byte; a
	// decrypt-only push.json (fresh HPKE ephemeral per run) is checked by Verify.
	if bytes.Equal(x, readFile(t, b, s11PushFile)) && !bytes.Equal(x, want) {
		t.Errorf("protocol/vectors/%s differs from what the generator writes", s11PushFile)
	}
	if err := Verify(committed); err != nil {
		t.Errorf("Verify(protocol/vectors): %v", err)
	}
}

func TestF02_A1_verifyRejectsTamperedPushVector(t *testing.T) {
	dir := gen(t)
	if err := Verify(dir); err != nil {
		t.Fatalf("Verify of the untouched copy: %v", err)
	}
	orig := readFile(t, dir, s11PushFile)
	locs := hexString.FindAllIndex(orig, -1)
	if len(locs) == 0 {
		t.Fatal("push.json has no hex strings")
	}
	for _, loc := range locs {
		for _, pos := range []int{loc[0] + 1, loc[1] - 2} {
			m := slices.Clone(orig)
			m[pos] = nextHex(m[pos])
			if verifyMutated(t, dir, s11PushFile, orig, m) == nil {
				t.Errorf("Verify accepted push.json with a hex digit changed at byte %d", pos)
			}
		}
	}
	if err := os.Remove(filepath.Join(dir, s11PushFile)); err != nil {
		t.Fatal(err)
	}
	if Verify(dir) == nil {
		t.Error("Verify accepted a directory without push.json")
	}
}

// F-08 AC5: the gateway authenticates the server by its signature. Every
// signed string carries the push domain prefix, verifies under the case's
// key, and the three endpoints never share signed bytes.
func TestF08_A5_pushSignedBytesPrefixedAndVerify(t *testing.T) {
	var signed [][]byte
	kinds := map[string]int{}
	for _, v := range s11Committed(t) {
		if _, ok := v["signed"]; !ok {
			continue
		}
		name := v["name"].(string)
		s, sig := s11Hex(t, v, "signed"), s11Hex(t, v, "sig")
		if !bytes.HasPrefix(s, s11Prefix) {
			t.Errorf("%s: signed bytes do not start with \"push/1\" 0x00", name)
		}
		for _, other := range []string{"device-cert/1", "proof/1", "relay/1"} {
			if bytes.HasPrefix(s, append([]byte(other), 0)) {
				t.Errorf("%s: signed bytes use the %s prefix", name, other)
			}
		}
		k := s11Signature(name, s, sig)
		if k == "" {
			t.Errorf("%s: sig verifies under neither <name>/server_sign (Ed25519) nor <name>/sign (P-256)", name)
		}
		kinds[k]++
		bad := slices.Clone(s)
		bad[len(bad)-1] ^= 1
		if s11Signature(name, bad, sig) != "" {
			t.Errorf("%s: sig still verifies after the last signed byte changed", name)
		}
		for _, o := range signed {
			if bytes.Equal(o, s) {
				t.Errorf("%s: signed bytes repeat another case", name)
			}
		}
		signed = append(signed, s)
	}
	// POST /v1/push and DELETE /v1/registrations/{id} by the server key,
	// POST /v1/registrations by the device signing key (SPEC 6.5).
	if len(signed) < 3 || kinds["ed25519"] < 1 || kinds["p256"] < 1 {
		t.Errorf("push.json: %d signed cases (%d Ed25519, %d P-256), want the three endpoints with both key kinds",
			len(signed), kinds["ed25519"], kinds["p256"])
	}
}

// F-08 AC2: a resolved approval withdraws its notification; kind alert and
// kind withdraw are both signed by the server.
func TestF08_A2_pushVectorsCoverAlertAndWithdraw(t *testing.T) {
	var alert, withdraw bool
	for _, v := range s11Committed(t) {
		if _, ok := v["signed"]; !ok {
			continue
		}
		name := v["name"].(string)
		s := s11Hex(t, v, "signed")
		if s11Signature(name, s, s11Hex(t, v, "sig")) != "ed25519" {
			continue
		}
		alert = alert || bytes.Contains(s, []byte("alert"))
		withdraw = withdraw || bytes.Contains(s, []byte("withdraw"))
	}
	if !alert || !withdraw {
		t.Errorf("server-signed push cases: kind alert %v, kind withdraw %v; want both", alert, withdraw)
	}
}

// F-08 AC3: sealed holds no clear text; it opens with HPKE base mode and the
// device Noise key, binds server_id and the device key in the AAD, and holds
// exactly {title, body, ids}.
func TestF08_A3_sealedOpensWithDeviceNoiseKey(t *testing.T) {
	n := 0
	for _, v := range s11Committed(t) {
		if _, ok := v["sealed"]; !ok {
			continue
		}
		n++
		name := v["name"].(string)
		sealed := s11Bytes(t, v, "sealed")
		if len(sealed) <= 32+16 {
			t.Errorf("%s: sealed is %d bytes, too short for enc and a tag", name, len(sealed))
			continue
		}
		aad := s11Hex(t, v, "aad")
		var info []byte
		if _, ok := v["info"]; ok {
			info = s11Hex(t, v, "info")
		}
		noise := secret(name, "noise")
		devPub := x25519Public(noise)
		srv := serverID(ed25519Public(secret(name, "server_sign")))
		if !bytes.Contains(aad, []byte(srv)) {
			t.Errorf("%s: aad does not bind server_id %s", name, srv)
		}
		if !bytes.Contains(aad, devPub) && !bytes.Contains(aad, []byte(hx(devPub))) &&
			!bytes.Contains(aad, []byte(base64.StdEncoding.EncodeToString(devPub))) {
			t.Errorf("%s: aad does not bind the device Noise public key", name)
		}
		priv, err := ecdh.X25519().NewPrivateKey(noise)
		if err != nil {
			t.Fatal(err)
		}
		k, err := hpke.NewDHKEMPrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		r, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info)
		if err != nil {
			t.Errorf("%s: HPKE setup with enc = first 32 sealed bytes: %v", name, err)
			continue
		}
		pt, err := r.Open(aad, sealed[32:])
		if err != nil {
			t.Errorf("%s: sealed does not open with the device Noise key and the stated aad", name)
			continue
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(pt, &body); err != nil {
			t.Errorf("%s: plaintext is not a JSON object", name)
			continue
		}
		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range body {
				if !yield(k) {
					return
				}
			}
		})
		if !slices.Equal(keys, []string{"body", "ids", "title"}) {
			t.Errorf("%s: plaintext members %v, want exactly title, body, ids", name, keys)
		}
		var clear struct{ Title, Body string }
		if err := json.Unmarshal(pt, &clear); err != nil || clear.Title == "" || clear.Body == "" {
			t.Errorf("%s: title and body must be non-empty strings", name)
		}
		for _, s := range []string{clear.Title, clear.Body} {
			if s == "" {
				continue
			}
			if bytes.Contains(sealed, []byte(s)) {
				t.Errorf("%s: sealed carries the plaintext in clear", name)
			}
			if _, ok := v["signed"]; ok && bytes.Contains(s11Hex(t, v, "signed"), []byte(s)) {
				t.Errorf("%s: the signed request carries the plaintext in clear", name)
			}
		}
		if r2, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info); err == nil {
			if _, err := r2.Open(append(slices.Clone(aad), 0), sealed[32:]); err == nil {
				t.Errorf("%s: sealed opens under a different aad", name)
			}
		}
	}
	if n == 0 {
		t.Error("push.json has no sealed case")
	}
}
