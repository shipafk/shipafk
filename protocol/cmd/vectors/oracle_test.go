package main

// Independent oracle for the C4 tests (F-02, PROTOCOL.md sections 2, 3, 6.3, 8).
// It re-derives every secret, key, id and byte string from the section 8 labels
// and constants, and decrypts Noise_IK messages with its own few lines of the
// Noise state machine. It never calls Generate, Verify, Encode or Decode, and it
// uses the standard library plus golang.org/x/crypto/chacha20poly1305 only.
// Helpers panic on programmer error; the tests report real failures.

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"golang.org/x/crypto/chacha20poly1305"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func sha(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// secret is SHA-256 of the ASCII label "<case>/<key>" (section 8).
func secret(caseName, key string) []byte { return sha([]byte(caseName + "/" + key)) }

func hx(b []byte) string { return hex.EncodeToString(b) }

// counting returns n bytes where byte i is i mod 256 (section 8).
func counting(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// frameBytes is the section 4.1 layout: type, channel uint32 big-endian, payload.
func frameBytes(typ byte, channel uint32, payload []byte) []byte {
	b := []byte{typ}
	b = binary.BigEndian.AppendUint32(b, channel)
	return append(b, payload...)
}

// base32lower is RFC 4648 section 6 in lowercase without padding (section 1).
func base32lower(b []byte) string {
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// serverID is section 2.2: srv_ + base32 of the first 16 bytes of SHA-256(pub).
func serverID(signPub []byte) string { return "srv_" + base32lower(sha(signPub)[:16]) }

// prologue is section 3.2: <slug>/1 followed by the server id.
func prologue(srvID string) []byte { return []byte(brand.Slug + "/1" + srvID) }

func ed25519Public(seed []byte) []byte {
	return []byte(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
}

func x25519Public(priv []byte) []byte {
	return must(ecdh.X25519().NewPrivateKey(priv)).PublicKey().Bytes()
}

func p256Key(scalar []byte) *ecdsa.PrivateKey {
	return must(ecdsa.ParseRawPrivateKey(elliptic.P256(), scalar))
}

// spki is the 91-byte SubjectPublicKeyInfo DER of the key's public half.
func spki(k *ecdsa.PrivateKey) []byte { return must(x509.MarshalPKIXPublicKey(&k.PublicKey)) }

// proofSigned is the section 6.3 signed bytes.
func proofSigned(nonce, params []byte, method string) []byte {
	return slices.Concat([]byte("proof/1"), []byte{0}, nonce, sha(params), []byte(method))
}

// certBody is certificate bytes 0 to 240 (section 2.4).
func certBody(deviceID string, noisePub, signSPKI, proofSPKI []byte) []byte {
	return slices.Concat([]byte{1}, []byte(deviceID), noisePub, signSPKI, proofSPKI)
}

func certSigned(body []byte) []byte {
	return slices.Concat([]byte("device-cert/1"), []byte{0}, body)
}

func buildCert(serverSeed, body []byte) []byte {
	return append(slices.Clone(body), ed25519.Sign(ed25519.NewKeyFromSeed(serverSeed), certSigned(body))...)
}

// verifyCert applies the section 2.4 verifier rules.
func verifyCert(cert, serverPub []byte) error {
	if len(cert) != 305 {
		return fmt.Errorf("length %d", len(cert))
	}
	if cert[0] != 1 {
		return errors.New("version")
	}
	for _, off := range []int{59, 150} {
		k, err := x509.ParsePKIXPublicKey(cert[off : off+91])
		if err != nil {
			return err
		}
		if pk, ok := k.(*ecdsa.PublicKey); !ok || pk.Curve != elliptic.P256() {
			return errors.New("key is not P-256")
		}
	}
	if !ed25519.Verify(serverPub, certSigned(cert[:241]), cert[241:]) {
		return errors.New("bad signature")
	}
	return nil
}

// --- Noise_IK_25519_ChaChaPoly_SHA256, decrypt side only ---

func hmacSHA(key []byte, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

// hkdf2 is the Noise HKDF with two outputs.
func hkdf2(ck, ikm []byte) ([]byte, []byte) {
	tk := hmacSHA(ck, ikm)
	o1 := hmacSHA(tk, []byte{1})
	return o1, hmacSHA(tk, o1, []byte{2})
}

func nonce12(n uint64) []byte { return binary.LittleEndian.AppendUint64(make([]byte, 4), n) }

func aeadOpen(k []byte, n uint64, ad, ct []byte) ([]byte, error) {
	return must(chacha20poly1305.New(k)).Open(nil, nonce12(n), ct, ad)
}

func aeadSeal(k []byte, n uint64, ad, pt []byte) []byte {
	return must(chacha20poly1305.New(k)).Seal(nil, nonce12(n), pt, ad)
}

type symState struct {
	h, ck, k []byte
	n        uint64
}

func newSym(pro, responderStatic []byte) *symState {
	name := []byte("Noise_IK_25519_ChaChaPoly_SHA256")
	h := make([]byte, 32)
	if len(name) > 32 {
		h = sha(name)
	} else {
		copy(h, name)
	}
	s := &symState{h: h, ck: slices.Clone(h)}
	s.mixHash(pro)
	s.mixHash(responderStatic) // IK pre-message: <- s
	return s
}

func (s *symState) mixHash(d []byte) { s.h = sha(s.h, d) }

func (s *symState) mixKey(ikm []byte) { s.ck, s.k = hkdf2(s.ck, ikm); s.n = 0 }

func (s *symState) decryptAndHash(ct []byte) ([]byte, error) {
	pt := ct
	if s.k != nil {
		var err error
		if pt, err = aeadOpen(s.k, s.n, s.h, ct); err != nil {
			return nil, err
		}
		s.n++
	}
	s.mixHash(ct)
	return pt, nil
}

func dh(priv, pub []byte) []byte {
	return must(must(ecdh.X25519().NewPrivateKey(priv)).ECDH(must(ecdh.X25519().NewPublicKey(pub))))
}

// hsKeys holds the four private keys of one handshake case.
type hsKeys struct{ is, ie, rs, re []byte }

// hsOpened is what one side learns by decrypting message 1 and message 2.
type hsOpened struct {
	p1, p2 []byte
	hash   []byte
	c1, c2 []byte // c1 protects initiator to responder, c2 responder to initiator
	err    error
}

// openHandshake decrypts m1 and m2 from the initiator's or the responder's side.
// Both sides must end with the same payloads, hash and transport keys.
func openHandshake(initiator bool, pro []byte, k hsKeys, m1, m2 []byte) hsOpened {
	var r hsOpened
	if len(m1) < 96 || len(m2) < 48 {
		r.err = errors.New("message too short")
		return r
	}
	rsPub := x25519Public(k.rs)
	s := newSym(pro, rsPub)
	ie, re := m1[:32], m2[:32]
	s.mixHash(ie)
	if initiator {
		s.mixKey(dh(k.ie, rsPub)) // es
	} else {
		s.mixKey(dh(k.rs, ie))
	}
	isPub, err := s.decryptAndHash(m1[32:80])
	if err != nil {
		r.err = err
		return r
	}
	if initiator {
		s.mixKey(dh(k.is, rsPub)) // ss
	} else {
		s.mixKey(dh(k.rs, isPub))
	}
	if r.p1, err = s.decryptAndHash(m1[80:]); err != nil {
		r.err = err
		return r
	}
	s.mixHash(re)
	if initiator {
		s.mixKey(dh(k.ie, re)) // ee
		s.mixKey(dh(k.is, re)) // se
	} else {
		s.mixKey(dh(k.re, ie))
		s.mixKey(dh(k.re, isPub))
	}
	if r.p2, err = s.decryptAndHash(m2[32:]); err != nil {
		r.err = err
		return r
	}
	r.hash = s.h
	r.c1, r.c2 = hkdf2(s.ck, nil)
	return r
}
