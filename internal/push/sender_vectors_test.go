package push_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/push"
)

// S41 vector tests: the production request builder and signer reproduce the committed
// push.json byte for byte (Ed25519 is deterministic), the sealer produces payloads that
// open with the 11.2 parameters, and the committed sealed vector opens with the test's
// own HPKE oracle (standard library crypto/hpke).

type pushVector struct {
	Name             string `json:"name"`
	Endpoint         string `json:"endpoint"`
	ServerSignPublic string `json:"server_sign_public"`
	ServerID         string `json:"server_id"`
	NoisePublic      string `json:"noise_public"`
	PushRegID        string `json:"push_reg_id"`
	By               string `json:"by"`
	Kind             string `json:"kind"`
	Category         string `json:"category"`
	Collapse         string `json:"collapse"`
	TTL              uint64 `json:"ttl"`
	Plaintext        string `json:"plaintext"`
	Info             string `json:"info"`
	AAD              string `json:"aad"`
	Sealed           string `json:"sealed"`
	TS               uint64 `json:"ts"`
	Signed           string `json:"signed"`
	Sig              string `json:"sig"`
	Request          string `json:"request"`
}

func loadPushVectors(t *testing.T) map[string]pushVector {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "protocol", "vectors", "push.json"))
	if err != nil {
		t.Fatalf("read push.json: %v", err)
	}
	var f struct {
		Vectors []pushVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse push.json: %v", err)
	}
	m := map[string]pushVector{}
	for _, v := range f.Vectors {
		m[v.Name] = v
	}
	return m
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex: %v", err)
	}
	return b
}

// label is SHA-256 of "<case>/<key>" (PROTOCOL.md section 8).
func label(c, key string) []byte {
	h := sha256.Sum256([]byte(c + "/" + key))
	return h[:]
}

// vectorServer is the server identity of a vector case: its Ed25519 seed from the label;
// the Noise key is unused by push and comes from another label.
func vectorServer(t *testing.T, v pushVector) *identity.Server {
	t.Helper()
	srv, err := identity.FromKeys(label(v.Name, "server_sign"), label(v.Name, "unused_noise"))
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if hex.EncodeToString(srv.SignPublic()) != v.ServerSignPublic {
		t.Fatalf("%s: server key does not match the vector", v.Name)
	}
	if srv.ID() != v.ServerID {
		t.Fatalf("%s: server id %s, want %s", v.Name, srv.ID(), v.ServerID)
	}
	return srv
}

// openSealed is the test's HPKE oracle (PROTOCOL.md 11.2).
func openSealed(t *testing.T, devNoisePrivate *ecdh.PrivateKey, serverID string, sealed []byte) ([]byte, error) {
	t.Helper()
	k, err := hpke.NewDHKEMPrivateKey(devNoisePrivate)
	if err != nil {
		t.Fatalf("hpke key: %v", err)
	}
	if len(sealed) < 32 {
		return nil, os.ErrInvalid
	}
	r, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte("push/1"))
	if err != nil {
		return nil, err
	}
	aad := append([]byte(serverID), devNoisePrivate.PublicKey().Bytes()...)
	return r.Open(aad, sealed[32:])
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatalf("body is not one JSON object: %v", err)
	}
	return m
}

func TestF08_A3_vectorPushSignedBytesAndSignaturesReproduce(t *testing.T) {
	vs := loadPushVectors(t)
	for _, name := range []string{"push_alert", "push_withdraw"} {
		v := vs[name]
		srv := vectorServer(t, v)
		var sealed []byte
		if v.Sealed != "" {
			sealed = unhex(t, v.Sealed)
		}
		r := push.PushRequest{PushRegID: v.PushRegID, Kind: v.Kind, Category: v.Category, Collapse: v.Collapse, TTL: v.TTL, Sealed: sealed, TS: v.TS}
		if got := hex.EncodeToString(push.PushSignedBytes(r)); got != v.Signed {
			t.Errorf("%s: signed bytes differ from push.json", name)
		}
		body, err := push.PushBody(srv, r)
		if err != nil {
			t.Fatalf("%s: PushBody: %v", name, err)
		}
		got, want := decodeBody(t, body), decodeBody(t, []byte(v.Request))
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Errorf("%s: body members differ from the vector request:\n got %s\nwant %s", name, gotJSON, wantJSON)
		}
		sig, _ := base64.StdEncoding.DecodeString(stringOf(got["sig"]))
		if hex.EncodeToString(sig) != v.Sig {
			t.Errorf("%s: signature differs from push.json", name)
		}
	}
}

func TestF08_A3_vectorDeleteByServerSignedBytesAndSignatureReproduce(t *testing.T) {
	v := loadPushVectors(t)["delete_by_server"]
	srv := vectorServer(t, v)
	if got := hex.EncodeToString(push.DeleteSignedBytes(v.PushRegID, "server", v.TS)); got != v.Signed {
		t.Errorf("delete signed bytes differ from push.json")
	}
	// The device form shares the encoding; only the by field differs.
	dv := loadPushVectors(t)["delete_by_device"]
	if got := hex.EncodeToString(push.DeleteSignedBytes(dv.PushRegID, "device", dv.TS)); got != dv.Signed {
		t.Errorf("delete_by_device signed bytes differ from push.json")
	}
	body, err := push.DeleteBody(srv, v.PushRegID, v.TS)
	if err != nil {
		t.Fatalf("DeleteBody: %v", err)
	}
	got := decodeBody(t, body)
	if len(got) != 3 || got["by"] != "server" || stringOf(got["ts"]) != "1765000000000" {
		t.Errorf("delete body = %s, want exactly by=server, ts, sig", body)
	}
	sig, _ := base64.StdEncoding.DecodeString(stringOf(got["sig"]))
	if hex.EncodeToString(sig) != v.Sig {
		t.Errorf("delete signature differs from push.json")
	}
}

func TestF08_A3_vectorSealedOpensAndSealerMatchesParameters(t *testing.T) {
	v := loadPushVectors(t)["push_alert"]
	priv, err := ecdh.X25519().NewPrivateKey(label(v.Name, "noise"))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(priv.PublicKey().Bytes()) != v.NoisePublic {
		t.Fatal("noise key does not match the vector")
	}
	if v.Info != hex.EncodeToString([]byte("push/1")) || v.AAD != hex.EncodeToString([]byte(v.ServerID))+v.NoisePublic {
		t.Fatal("vector info or aad do not follow PROTOCOL.md 11.2")
	}
	pt, err := openSealed(t, priv, v.ServerID, unhex(t, v.Sealed))
	if err != nil || hex.EncodeToString(pt) != v.Plaintext {
		t.Fatalf("committed sealed vector does not open to its plaintext: %v", err)
	}
	sealed, err := push.Seal(v.ServerID, priv.PublicKey().Bytes(), unhex(t, v.Plaintext))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if len(sealed) != 32+len(pt)+16 {
		t.Errorf("sealed is %d bytes, want enc 32 + plaintext %d + tag 16", len(sealed), len(pt))
	}
	got, err := openSealed(t, priv, v.ServerID, sealed)
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("production sealed payload does not open with info push/1 and the 11.2 AAD: %v", err)
	}
	// AAD binds the server: another server id must not open it.
	if _, err := openSealed(t, priv, "srv_aaaaaaaaaaaaaaaaaaaaaaaaaa", sealed); err == nil {
		t.Error("sealed opened under another server_id")
	}
	if _, err := push.Seal(v.ServerID, priv.PublicKey().Bytes(), bytes.Repeat([]byte("a"), push.MaxPlaintext+1)); err == nil {
		t.Error("Seal accepted a plaintext over 2,048 bytes")
	}
}

// The identity method behind the push signer signs only push/1 bytes, so a push request
// builder bug or a caller cannot obtain relay/1 or device-cert/1 signatures.
func TestF08_A3_pushSignerDomainSeparation(t *testing.T) {
	srv, err := identity.FromKeys(label("sep", "server_sign"), label("sep", "noise"))
	if err != nil {
		t.Fatal(err)
	}
	ok := append([]byte("push/1\x00"), 0, 0, 0, 1, 'x')
	sig, err := srv.SignPush(ok)
	if err != nil || !ed25519.Verify(srv.SignPublic(), ok, sig) {
		t.Fatalf("SignPush refused or mis-signed push/1 bytes: %v", err)
	}
	nonce := bytes.Repeat([]byte{7}, 32)
	for name, b := range map[string][]byte{
		"relay/1":           append([]byte("relay/1\x00"), nonce...),
		"device-cert/1":     append([]byte("device-cert/1\x00"), bytes.Repeat([]byte{1}, 241)...),
		"proof/1":           append([]byte("proof/1\x00"), nonce...),
		"push/1 no 0x00":    []byte("push/1"),
		"push/10":           []byte("push/10\x00abc"),
		"empty":             nil,
		"prefix later":      append([]byte("x"), ok...),
		"push/2":            []byte("push/2\x00abc"),
		"upper case PUSH/1": []byte("PUSH/1\x00abc"),
	} {
		if sig, err := srv.SignPush(b); err == nil || sig != nil {
			t.Errorf("SignPush signed %s bytes", name)
		}
	}
	// The relay signer's bytes never verify as a push signature over the same nonce.
	var n [32]byte
	copy(n[:], nonce)
	if ed25519.Verify(srv.SignPublic(), append([]byte("push/1\x00"), nonce...), srv.SignRelayNonce(&n)) {
		t.Error("a relay signature verifies as push bytes")
	}
}

func stringOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}
