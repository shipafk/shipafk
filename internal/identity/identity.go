// Package identity holds the server identity (Ed25519 signing key, X25519 Noise key,
// server_id) and the device certificate of PROTOCOL.md section 2.
//
// Private keys never leave this package in the clear: a Server prints only its
// server_id, errors carry no key bytes, and storage goes through a KeyWrapper.
package identity

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/id"
)

const (
	certPrefix  = "device-cert/1\x00" // PROTOCOL 2.4: signed bytes start with this
	relayPrefix = "relay/1\x00"       // PROTOCOL 10.1: relay authentication signed bytes
	certVersion = 0x01
	certSize    = 305
	signedEnd   = 241 // certificate bytes 0 to 240 are signed
	noiseKeyLen = 32
	spkiLen     = 91
	idLen       = 26
)

// p256SPKIPrefix starts every uncompressed P-256 SubjectPublicKeyInfo (PROTOCOL 1); the
// last byte, 0x04, is the point's uncompressed-form tag.
var p256SPKIPrefix = []byte{
	0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02, 0x01,
	0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00, 0x04,
}

var base32Lower = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Server is the server identity: an Ed25519 signing key and an X25519 Noise key.
type Server struct {
	sign  ed25519.PrivateKey
	noise *ecdh.PrivateKey
	id    string
}

// Device holds the certificate fields of one device (PROTOCOL.md section 2.4).
type Device struct {
	ID          string // ASCII ULID, 26 bytes
	NoisePublic []byte // X25519 public key, 32 bytes
	SignPublic  []byte // P-256 SPKI DER, 91 bytes
	ProofPublic []byte // P-256 SPKI DER, 91 bytes
}

// Generate makes a fresh server identity from crypto/rand.
func Generate() (*Server, error) {
	_, sign, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("identity: generate signing key: %w", err)
	}
	noise, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("identity: generate Noise key: %w", err)
	}
	return newServer(sign, noise), nil
}

// FromKeys builds the identity from a 32-byte Ed25519 seed and a 32-byte X25519 private key.
func FromKeys(signSeed, noisePrivate []byte) (*Server, error) {
	if len(signSeed) != ed25519.SeedSize {
		return nil, fmt.Errorf("identity: signing seed is %d bytes, want %d", len(signSeed), ed25519.SeedSize)
	}
	if len(noisePrivate) != noiseKeyLen {
		return nil, fmt.Errorf("identity: Noise private key is %d bytes, want %d", len(noisePrivate), noiseKeyLen)
	}
	noise, err := ecdh.X25519().NewPrivateKey(noisePrivate)
	if err != nil {
		return nil, errors.New("identity: invalid Noise private key")
	}
	return newServer(ed25519.NewKeyFromSeed(signSeed), noise), nil
}

func newServer(sign ed25519.PrivateKey, noise *ecdh.PrivateKey) *Server {
	return &Server{sign: sign, noise: noise, id: ServerID(sign.Public().(ed25519.PublicKey))}
}

// ID returns the server_id (PROTOCOL.md section 2.2).
func (s *Server) ID() string { return s.id }

// SignPublic returns a copy of the Ed25519 public key.
func (s *Server) SignPublic() ed25519.PublicKey { return s.sign.Public().(ed25519.PublicKey) }

// NoisePublic returns a copy of the 32-byte X25519 public key.
func (s *Server) NoisePublic() []byte { return s.noise.PublicKey().Bytes() }

// Format prints only the server_id, whatever the verb, so no print of a Server (or of a
// struct holding one) can reveal a private key.
func (s Server) Format(f fmt.State, _ rune) { fmt.Fprintf(f, "identity.Server{%s}", s.id) }

// IssueCertificate signs the 305-byte device certificate of PROTOCOL.md section 2.4.
func (s *Server) IssueCertificate(d Device) ([]byte, error) {
	if !id.Valid(d.ID) {
		return nil, errors.New("identity: device id is not a ULID")
	}
	if len(d.NoisePublic) != noiseKeyLen {
		return nil, fmt.Errorf("identity: device Noise key is %d bytes, want %d", len(d.NoisePublic), noiseKeyLen)
	}
	if err := checkSPKI("signing", d.SignPublic); err != nil {
		return nil, err
	}
	if err := checkSPKI("proof", d.ProofPublic); err != nil {
		return nil, err
	}
	cert := make([]byte, 0, certSize)
	cert = append(cert, certVersion)
	cert = append(cert, d.ID...)
	cert = append(cert, d.NoisePublic...)
	cert = append(cert, d.SignPublic...)
	cert = append(cert, d.ProofPublic...)
	return append(cert, ed25519.Sign(s.sign, signedBytes(cert))...), nil
}

// SignRelayNonce signs the relay/1 bytes of PROTOCOL.md 10.1: the prefix, then the 32 nonce
// bytes a relay chose. It signs nothing else, so a relay never obtains a certificate or push
// signature (RELAY-AUTH).
func (s *Server) SignRelayNonce(nonce *[32]byte) []byte {
	return ed25519.Sign(s.sign, append([]byte(relayPrefix), nonce[:]...))
}

// VerifyCertificate checks a 305-byte device certificate against the server signing key
// and returns its fields. It rejects any other length, a version other than 0x01, a
// malformed key and a bad signature (PROTOCOL.md section 2.4).
func VerifyCertificate(signPublic ed25519.PublicKey, cert []byte) (Device, error) {
	if len(signPublic) != ed25519.PublicKeySize {
		return Device{}, fmt.Errorf("identity: server signing key is %d bytes, want %d", len(signPublic), ed25519.PublicKeySize)
	}
	if len(cert) != certSize {
		return Device{}, fmt.Errorf("identity: certificate is %d bytes, want %d", len(cert), certSize)
	}
	if cert[0] != certVersion {
		return Device{}, fmt.Errorf("identity: certificate version %d, want %d", cert[0], certVersion)
	}
	if !ed25519.Verify(signPublic, signedBytes(cert[:signedEnd]), cert[signedEnd:]) {
		return Device{}, errors.New("identity: certificate signature does not verify")
	}
	const noiseAt, signAt, proofAt = 1 + idLen, 1 + idLen + noiseKeyLen, 1 + idLen + noiseKeyLen + spkiLen
	d := Device{
		ID:          string(cert[1:noiseAt]),
		NoisePublic: bytes.Clone(cert[noiseAt:signAt]),
		SignPublic:  bytes.Clone(cert[signAt:proofAt]),
		ProofPublic: bytes.Clone(cert[proofAt:signedEnd]),
	}
	if err := checkSPKI("signing", d.SignPublic); err != nil {
		return Device{}, err
	}
	if err := checkSPKI("proof", d.ProofPublic); err != nil {
		return Device{}, err
	}
	return d, nil
}

// ServerID derives server_id from the Ed25519 public key (PROTOCOL.md section 2.2). It
// returns "" for a key that is not 32 bytes, which matches no server_id.
func ServerID(signPublic ed25519.PublicKey) string {
	if len(signPublic) != ed25519.PublicKeySize {
		return ""
	}
	sum := sha256.Sum256(signPublic)
	return "srv_" + base32Lower.EncodeToString(sum[:16])
}

// Fingerprint is the first 8 characters of server_id, srv_ included (SPEC F-06 edge cases).
func Fingerprint(serverID string) string { return serverID[:min(8, len(serverID))] }

// checkSPKI accepts only a 91-byte uncompressed P-256 SPKI whose point is on the curve
// (PROTOCOL.md section 1). which names the key in the error.
func checkSPKI(which string, spki []byte) error {
	if len(spki) != spkiLen || subtle.ConstantTimeCompare(spki[:len(p256SPKIPrefix)], p256SPKIPrefix) != 1 {
		return fmt.Errorf("identity: device %s key is not a 91-byte P-256 SPKI", which)
	}
	if _, err := ecdh.P256().NewPublicKey(spki[len(p256SPKIPrefix)-1:]); err != nil {
		return fmt.Errorf("identity: device %s key is not a P-256 point", which)
	}
	return nil
}

func signedBytes(body []byte) []byte {
	return append([]byte(certPrefix), body...)
}

// KeyWrapper encrypts private key bytes for storage under keys/ (SPEC 3.6). The secret
// store implements it, so this package does not depend on it. The implementation binds
// purpose to the blob, so one key's blob cannot stand in for another's.
type KeyWrapper interface {
	Wrap(purpose string, key []byte) ([]byte, error)
	Unwrap(purpose string, blob []byte) ([]byte, error)
}

// Purposes this package passes to a KeyWrapper.
const (
	PurposeSign  = "identity/server_sign"  // the 32-byte Ed25519 seed
	PurposeNoise = "identity/server_noise" // the 32-byte X25519 private key
)

// Wrap returns the Ed25519 seed and the X25519 private key, each wrapped by w. This is
// the only way the private keys leave the package.
func (s *Server) Wrap(w KeyWrapper) (sign, noise []byte, err error) {
	seed := s.sign.Seed()
	defer clear(seed)
	priv := s.noise.Bytes()
	defer clear(priv)
	if sign, err = w.Wrap(PurposeSign, seed); err != nil {
		return nil, nil, fmt.Errorf("identity: wrap signing key: %w", err)
	}
	if noise, err = w.Wrap(PurposeNoise, priv); err != nil {
		return nil, nil, fmt.Errorf("identity: wrap Noise key: %w", err)
	}
	return sign, noise, nil
}

// Unwrap rebuilds a server identity from the two blobs Wrap made.
func Unwrap(w KeyWrapper, sign, noise []byte) (*Server, error) {
	seed, err := w.Unwrap(PurposeSign, sign)
	if err != nil {
		return nil, fmt.Errorf("identity: unwrap signing key: %w", err)
	}
	defer clear(seed)
	priv, err := w.Unwrap(PurposeNoise, noise)
	if err != nil {
		return nil, fmt.Errorf("identity: unwrap Noise key: %w", err)
	}
	defer clear(priv)
	return FromKeys(seed, priv)
}
