package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Slice S09, protocol addendum A: relay control and accept authentication
// (relay.json) and the pairing string (pairing.json). The oracle below is
// independent of the generator: it rebuilds every byte from the section 8
// labels and the constants of this file.

var newVectorFiles = []string{"relay.json", "pairing.json"}

// allVectorFiles is every file Generate writes: up to S11 (push.json, s11_test.go), and
// control.json (control_test.go).
var allVectorFiles = slices.Concat(vectorFiles, newVectorFiles, []string{s11PushFile, "control.json"})

// The five M0 files at commit ad6f22a. They never change (APPS-FREEZE).
var frozenVectorSHA256 = map[string]string{
	"handshake.json":   "808f88165f2fe58fa09bfd3e0c169aca099b31bc84670c44340ecef3b25f516e",
	"transport.json":   "75796e57386f291acbf2d63b3246fa57468378c9634e14de3e7dd600959cc870",
	"frames.json":      "5b5eaecd0b12cf3d4f5c31c49ad628ad76b6ac9d1a42512babbd9294e08b8758",
	"proof.json":       "e2a0bd23ef91427286361439f67439dc2a21efbff12fc6bab81292415b4bcf95",
	"certificate.json": "f93c5577f0f9dc457bb8589ec21e118441480c6ea9a741d07d92043e502d16e6",
}

// Relay authentication (RELAY-AUTH): Ed25519 over ASCII "relay/1", one 0x00
// byte, then the 32-byte relay nonce. The same bytes for GET /v1/server and
// GET /v1/server/accept/{conn}.
const oRelayPrefix = "relay/1"

// Prefixes of the other Ed25519 and ECDSA signed byte strings in the protocol.
var oOtherPrefixes = []string{"device-cert/1", "proof/1", "push/1"}

func oRelaySigned(nonce []byte) []byte {
	return slices.Concat([]byte(oRelayPrefix), []byte{0}, nonce)
}

type oRelayVec struct {
	Name             string `json:"name"`
	ServerSignPublic string `json:"server_sign_public"`
	ServerID         string `json:"server_id"`
	Nonce            string `json:"nonce"`
	Signed           string `json:"signed"`
	Sig              string `json:"sig"`
}

var oRelayKeyList = []string{"name", "server_sign_public", "server_id", "nonce", "signed", "sig"}

// Pairing string (PAIR-URI): placeholder scheme "example" in vectors and
// fixtures (the real scheme is brand.URLScheme at run time).
const oPairScheme = "example"

type oPairVec struct {
	Name             string   `json:"name"`
	Scheme           string   `json:"scheme"`
	PairToken        string   `json:"pair_token"`
	NoisePublic      string   `json:"noise_public"`
	ServerSignPublic string   `json:"server_sign_public"`
	ServerID         string   `json:"server_id"`
	Fingerprint      string   `json:"fingerprint"`
	ServerName       string   `json:"server_name"`
	Relays           []string `json:"relays"`
	Direct           *string  `json:"direct"`
	URI              string   `json:"uri"`
}

var oPairKeyList = []string{"name", "scheme", "pair_token", "noise_public", "server_sign_public",
	"server_id", "fingerprint", "server_name", "relays", "direct", "uri"}

// The two pairing cases, in file order. Server name "full" exercises space,
// '&', '+' and a two-byte UTF-8 character.
var oPairCases = []struct {
	name, serverName string
	relays           []string
	direct           string // "" means null
}{
	{"full", "Büro Mac & co+1",
		[]string{"wss://relay-1.example.invalid", "wss://relay-2.example.invalid"},
		"wss://direct.example.invalid:8443"},
	{"relay_only", "mac", []string{"wss://relay.example.invalid"}, ""},
}

// oPct is RFC 3986 percent-encoding of every UTF-8 byte outside the unreserved
// set A-Z a-z 0-9 - . _ ~, with uppercase hex digits.
func oPct(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// oB64url is RFC 4648 section 5 without padding.
func oB64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// oPairURI is the oracle pairing string: parameters in the order token, noise,
// sign, name, relay (once per URL, in list order), direct (only when set).
func oPairURI(token string, noisePub, signPub []byte, name string, relays []string, direct string) string {
	q := []string{"token=" + oPct(token), "noise=" + oB64url(noisePub), "sign=" + oB64url(signPub), "name=" + oPct(name)}
	for _, r := range relays {
		q = append(q, "relay="+oPct(r))
	}
	if direct != "" {
		q = append(q, "direct="+oPct(direct))
	}
	return oPairScheme + "://pair?" + strings.Join(q, "&")
}

func TestF02_A1_existingVectorFilesFrozen(t *testing.T) {
	committed := filepath.Join("..", "..", "vectors")
	dir := gen(t)
	for _, f := range vectorFiles {
		for _, d := range []string{committed, dir} {
			s := sha256.Sum256(readFile(t, d, f))
			if got := hex.EncodeToString(s[:]); got != frozenVectorSHA256[f] {
				t.Errorf("%s in %s changed: sha256 %s, want %s", f, d, got, frozenVectorSHA256[f])
			}
		}
	}
}

func TestF02_A1_generateWritesExactlyEightFiles(t *testing.T) {
	entries, err := os.ReadDir(gen(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(allVectorFiles))) {
		t.Fatalf("Generate wrote %v, want exactly %v", names, allVectorFiles)
	}
}

func TestF02_A1_newVectorsCommittedAndDeterministic(t *testing.T) {
	committed := filepath.Join("..", "..", "vectors")
	a, b := gen(t), gen(t)
	for _, f := range newVectorFiles {
		x := readFile(t, a, f)
		if len(x) == 0 || !bytes.Equal(x, readFile(t, b, f)) {
			t.Errorf("%s differs between two runs (or is empty)", f)
		}
		want, err := os.ReadFile(filepath.Join(committed, f))
		if err != nil {
			t.Errorf("committed vector file missing: %v", err)
			continue
		}
		if !bytes.Equal(x, want) {
			t.Errorf("protocol/vectors/%s differs from what the generator writes", f)
		}
	}
	if err := Verify(committed); err != nil {
		t.Errorf("Verify(protocol/vectors): %v", err)
	}
}

func TestF03_A1_relayVectorMatchesOracle(t *testing.T) {
	vs := loadVectors[oRelayVec](t, gen(t), "relay.json", oRelayKeyList...)
	if len(vs) != 1 || vs[0].Name != "relay_auth" {
		t.Fatalf("relay.json: want exactly one case named relay_auth, got %d", len(vs))
	}
	v := vs[0]
	pub := ed25519Public(secret("relay_auth", "server_sign"))
	nonce := secret("relay_auth", "nonce")
	signed := oRelaySigned(nonce)
	eq(t, "server_sign_public", v.ServerSignPublic, hx(pub))
	eq(t, "server_id", v.ServerID, serverID(pub))
	eq(t, "nonce", v.Nonce, hx(nonce))
	eq(t, "signed", v.Signed, hx(signed))
	priv := ed25519.NewKeyFromSeed(secret("relay_auth", "server_sign"))
	eq(t, "sig", v.Sig, hx(ed25519.Sign(priv, signed)))
	if !ed25519.Verify(pub, unhex(t, v.Signed), unhex(t, v.Sig)) {
		t.Error("sig does not verify over signed with server_sign_public")
	}
}

// Domain separation: the relay prefix is distinct from the certificate, proof
// and push prefixes, the nonce is exactly 32 bytes, and the relay signature
// verifies over nothing but the relay signed bytes.
func TestF03_A1_relayAuthDomainSeparated(t *testing.T) {
	vs := loadVectors[oRelayVec](t, gen(t), "relay.json", oRelayKeyList...)
	if len(vs) != 1 {
		t.Fatalf("relay.json: want one case, got %d", len(vs))
	}
	v := vs[0]
	signed, sig, pub, nonce := unhex(t, v.Signed), unhex(t, v.Sig), unhex(t, v.ServerSignPublic), unhex(t, v.Nonce)
	if len(nonce) != 32 {
		t.Fatalf("nonce is %d bytes, want 32", len(nonce))
	}
	eq(t, "signed prefix", hx(signed[:8]), "72656c61792f3100")
	if len(signed) != len(oRelayPrefix)+1+32 {
		t.Errorf("signed is %d bytes, want %d", len(signed), len(oRelayPrefix)+1+32)
	}
	rp := oRelayPrefix + "\x00"
	for _, o := range oOtherPrefixes {
		op := o + "\x00"
		if strings.HasPrefix(rp, op) || strings.HasPrefix(op, rp) {
			t.Errorf("relay prefix %q overlaps %q", oRelayPrefix, o)
		}
		if ed25519.Verify(pub, slices.Concat([]byte(o), []byte{0}, nonce), sig) {
			t.Errorf("relay sig verifies under the %q prefix", o)
		}
	}
	if ed25519.Verify(pub, nonce, sig) {
		t.Error("relay sig verifies over the bare nonce")
	}
	if len(sig) != 64 || len(pub) != 32 {
		t.Errorf("sig %d bytes, pubkey %d bytes; want 64 and 32", len(sig), len(pub))
	}
}

func TestF06_A1_pairingVectorsMatchOracle(t *testing.T) {
	vs := loadVectors[oPairVec](t, gen(t), "pairing.json", oPairKeyList...)
	if len(vs) != len(oPairCases) {
		t.Fatalf("pairing.json: %d cases, want %d", len(vs), len(oPairCases))
	}
	for i, c := range oPairCases {
		v := vs[i]
		eq(t, "name", v.Name, c.name)
		noisePub := x25519Public(secret(c.name, "noise"))
		signPub := ed25519Public(secret(c.name, "server_sign"))
		token := inviteID + "." + base32lower(secret(c.name, "pair_secret")[:16])
		id := serverID(signPub)
		eq(t, c.name+" scheme", v.Scheme, oPairScheme)
		eq(t, c.name+" pair_token", v.PairToken, token)
		eq(t, c.name+" noise_public", v.NoisePublic, hx(noisePub))
		eq(t, c.name+" server_sign_public", v.ServerSignPublic, hx(signPub))
		eq(t, c.name+" server_id", v.ServerID, id)
		eq(t, c.name+" fingerprint", v.Fingerprint, id[:8])
		eq(t, c.name+" server_name", v.ServerName, c.serverName)
		if !slices.Equal(v.Relays, c.relays) {
			t.Errorf("%s relays = %v, want %v", c.name, v.Relays, c.relays)
		}
		switch {
		case c.direct == "" && v.Direct != nil:
			t.Errorf("%s direct = %q, want null", c.name, *v.Direct)
		case c.direct != "" && (v.Direct == nil || *v.Direct != c.direct):
			t.Errorf("%s direct = %v, want %q", c.name, v.Direct, c.direct)
		}
		eq(t, c.name+" uri", v.URI, oPairURI(token, noisePub, signPub, c.serverName, c.relays, c.direct))
	}
}

// A generic URL parser reads every field back; the app derives server_id
// from the Ed25519 key (SHA-256(key)[:16]) and the fingerprint from server_id.
func TestF06_A1_pairingURIParsesBackToFields(t *testing.T) {
	for _, v := range loadVectors[oPairVec](t, gen(t), "pairing.json", oPairKeyList...) {
		u, err := url.Parse(v.URI)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if u.Scheme != oPairScheme || u.Host != "pair" || u.Path != "" || u.Fragment != "" {
			t.Errorf("%s: scheme %q host %q path %q fragment %q", v.Name, u.Scheme, u.Host, u.Path, u.Fragment)
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		want := []string{"token", "noise", "sign", "name", "relay"}
		if v.Direct != nil {
			want = append(want, "direct")
		}
		var got []string
		for k := range q {
			got = append(got, k)
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: query keys %v, want %v", v.Name, got, want)
		}
		eq(t, v.Name+" token", q.Get("token"), v.PairToken)
		eq(t, v.Name+" name", q.Get("name"), v.ServerName)
		if !slices.Equal(q["relay"], v.Relays) {
			t.Errorf("%s: relay list %v, want %v", v.Name, q["relay"], v.Relays)
		}
		if v.Direct != nil {
			eq(t, v.Name+" direct", q.Get("direct"), *v.Direct)
		}
		for _, k := range [][2]string{{"noise", v.NoisePublic}, {"sign", v.ServerSignPublic}} {
			raw, err := base64.RawURLEncoding.Strict().DecodeString(q.Get(k[0]))
			if err != nil || len(raw) != 32 {
				t.Errorf("%s: %s is not 32 bytes of unpadded base64url", v.Name, k[0])
				continue
			}
			eq(t, v.Name+" "+k[0], hx(raw), k[1])
		}
		sign, _ := base64.RawURLEncoding.DecodeString(q.Get("sign"))
		sum := sha256.Sum256(sign)
		eq(t, v.Name+" server_id from sign", "srv_"+base32lower(sum[:16]), v.ServerID)
		if !strings.HasPrefix(v.Fingerprint, "srv_") || len(v.Fingerprint) != 8 {
			t.Errorf("%s: fingerprint %q is not the first 8 characters of server_id", v.Name, v.Fingerprint)
		}
		for _, c := range []byte(v.URI) {
			if !(c > 0x20 && c < 0x7f) || strings.IndexByte(`"<>\^`+"`{|} #+", c) >= 0 {
				t.Errorf("%s: uri carries byte %q that must be percent-encoded", v.Name, c)
				break
			}
		}
	}
}

// Every byte of the new files is covered by Verify: flipping bytes spread over
// the file, any hex digit, or one character of a pairing string fails it, and
// so does a missing file.
func TestF02_A1_verifyRejectsTamperedNewVectors(t *testing.T) {
	for _, f := range newVectorFiles {
		t.Run(f, func(t *testing.T) {
			dir := gen(t)
			if err := Verify(dir); err != nil {
				t.Fatalf("Verify of the untouched copy: %v", err)
			}
			orig := readFile(t, dir, f)
			n := len(orig)
			for _, off := range []int{0, n / 5, 2 * n / 5, 3 * n / 5, 4 * n / 5, n - 1} {
				m := slices.Clone(orig)
				m[off] ^= 1
				if verifyMutated(t, dir, f, orig, m) == nil {
					t.Errorf("Verify accepted %s with byte %d flipped", f, off)
				}
			}
			for _, loc := range hexString.FindAllIndex(orig, -1) {
				for _, pos := range []int{loc[0] + 1, loc[1] - 2} {
					m := slices.Clone(orig)
					m[pos] = nextHex(m[pos])
					if verifyMutated(t, dir, f, orig, m) == nil {
						t.Errorf("Verify accepted %s with a hex digit changed at byte %d", f, pos)
					}
				}
			}
			for _, sub := range [][2]string{{"relay-2.example", "relay-3.example"}, {"relay=wss", "relaz=wss"}, {"%26", "%2A"}} {
				if f != "pairing.json" {
					break
				}
				if !bytes.Contains(orig, []byte(sub[0])) {
					t.Fatalf("pairing.json has no %q", sub[0])
				}
				m := bytes.Replace(orig, []byte(sub[0]), []byte(sub[1]), 1)
				if verifyMutated(t, dir, f, orig, m) == nil {
					t.Errorf("Verify accepted pairing.json with %q replaced by %q", sub[0], sub[1])
				}
			}
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
			if Verify(dir) == nil {
				t.Errorf("Verify accepted a directory without %s", f)
			}
		})
	}
}
