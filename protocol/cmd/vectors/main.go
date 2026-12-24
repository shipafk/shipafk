// Command vectors writes and checks the protocol vector files of PROTOCOL.md
// section 8. With no flag it rewrites protocol/vectors; with --verify it checks
// them. Paths are relative to the working directory.
package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const vectorDir = "protocol/vectors"

var fileNames = []string{"handshake.json", "transport.json", "frames.json", "proof.json", "certificate.json",
	"relay.json", "pairing.json", pushFile, controlFile}

// Section 8 constants.
const (
	idDevice   = "01J0000000000000000000000A"
	idInvite   = "01J0000000000000000000000B"
	idTerminal = "01J0000000000000000000000C"
	idBlob     = "b_01J0000000000000000000000D"
	idProject  = "01J0000000000000000000000E"
	appObject  = `{"platform":"ios","version":"1.0.0","protocol":1}`
)

func main() {
	verify := flag.Bool("verify", false, "check "+vectorDir+" instead of rewriting it")
	flag.Parse()
	run := Generate
	if *verify {
		run = Verify
	}
	if err := run(vectorDir); err != nil {
		fmt.Fprintln(os.Stderr, "vectors:", err)
		os.Exit(1)
	}
	if *verify {
		fmt.Println("vectors: " + pushFile + " sealed is decrypt-only (crypto/hpke takes no fixed ephemeral key): opened, not reproduced")
	}
}

// Generate writes the vector files into dir, byte for byte the same on
// every run. push.json keeps the sealed values of the push.json already in
// dir while they open; into an empty dir it seals afresh (section 11.2).
func Generate(dir string) error {
	prev, _ := readPush(dir)           // absent or unreadable: seal afresh
	prevControl, _ := readControl(dir) // absent or unreadable: sign afresh
	files, err := build(func(k *ecdsa.PrivateKey, digest []byte) ([]byte, error) {
		return k.Sign(nil, digest, crypto.SHA256) // nil random: RFC 6979, deterministic
	}, prev, prevControl, true)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range fileNames {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Verify recomputes every vector from the section 8 labels and constants,
// decrypting each Noise message on both sides and requiring every negative
// frame case to fail Decode with its action, and requires the files in dir to
// equal the result byte for byte. The proof signature, the P-256 push and
// control signatures and the push sealed value are verified or opened, not
// reproduced.
func Verify(dir string) error {
	prev, err := readPush(dir)
	if err != nil {
		return err
	}
	prevControl, err := readControl(dir)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "proof.json"))
	if err != nil {
		return err
	}
	var pf struct {
		Vectors []struct {
			Sig string `json:"sig"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &pf); err != nil {
		return fmt.Errorf("proof.json: %w", err)
	}
	if len(pf.Vectors) != 1 {
		return errors.New("proof.json: want exactly one vector")
	}
	fileSig := pf.Vectors[0].Sig
	want, err := build(func(k *ecdsa.PrivateKey, digest []byte) ([]byte, error) {
		sig, err := hex.DecodeString(fileSig)
		if err != nil || hexOf(sig) != fileSig || !ecdsa.VerifyASN1(&k.PublicKey, digest, sig) {
			return nil, errors.New("proof.json: sig does not verify")
		}
		return sig, nil
	}, prev, prevControl, false)
	if err != nil {
		return err
	}
	for _, name := range fileNames {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want[name]) {
			return fmt.Errorf("%s differs from the recomputed vectors", name)
		}
	}
	return nil
}

// signer returns the DER ECDSA signature for the proof vector.
type signer func(k *ecdsa.PrivateKey, digest []byte) ([]byte, error)

// build computes the vector files, keyed by name; prev and fresh go to
// pushVectors, prevControl and fresh to controlVectors.
func build(sign signer, prev map[string]pushVec, prevControl map[string]controlVec, fresh bool) (map[string][]byte, error) {
	hs, tx, err := noiseVectors()
	if err != nil {
		return nil, err
	}
	fr, err := frameVectors()
	if err != nil {
		return nil, err
	}
	pr, err := proofVector(sign)
	if err != nil {
		return nil, err
	}
	ce, err := certVector("device")
	if err != nil {
		return nil, err
	}
	pa, err := pairingVectors()
	if err != nil {
		return nil, err
	}
	pu, err := pushVectors(prev, fresh)
	if err != nil {
		return nil, err
	}
	co, err := controlVectors(prevControl, fresh)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for name, vs := range map[string]any{
		"handshake.json": hs, "transport.json": tx, "frames.json": fr,
		"proof.json": []proofVec{pr}, "certificate.json": []certVec{ce},
		"relay.json": []relayVec{relayVector()}, "pairing.json": pa, pushFile: pu,
		controlFile: co,
	} {
		// No HTML escaping, so '&' in a pairing string stays literal; the
		// five M0 files contain no '<', '>' or '&' and are unchanged by it.
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			Vectors any `json:"vectors"`
		}{vs}); err != nil {
			return nil, err
		}
		out[name] = b.Bytes()
	}
	return out, nil
}

// label is the section 8 secret: SHA-256 of the ASCII label "<case>/<key>".
func label(caseName, key string) []byte {
	s := sha256.Sum256([]byte(caseName + "/" + key))
	return s[:]
}

func hexOf(b []byte) string { return hex.EncodeToString(b) }

// base32Lower is section 1 base32: lowercase, no padding.
func base32Lower(b []byte) string {
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// serverIDOf is section 2.2.
func serverIDOf(signPub []byte) string {
	s := sha256.Sum256(signPub)
	return "srv_" + base32Lower(s[:16])
}

// p256Public is the SPKI DER (section 1) of the P-256 key whose scalar is the
// label's secret, with the key itself.
func p256Public(caseName, key string) (*ecdsa.PrivateKey, []byte, error) {
	k, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), label(caseName, key))
	if err != nil {
		return nil, nil, fmt.Errorf("%s/%s: %w", caseName, key, err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil || len(der) != 91 {
		return nil, nil, fmt.Errorf("%s/%s: SPKI encoding failed", caseName, key)
	}
	return k, der, nil
}

// proofVec is the proof.json case (section 8).
type proofVec struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	ParamsHex   string `json:"params_hex"`
	Nonce       string `json:"nonce"`
	ProofPublic string `json:"proof_public"`
	Signed      string `json:"signed"`
	Sig         string `json:"sig"`
}

// proofVector builds the section 6.3 signed bytes for case env_reveal.
func proofVector(sign signer) (proofVec, error) {
	const method = "env.reveal"
	params := []byte(`{"project_id":"` + idProject + `","path":".env","key":"DATABASE_URL"}`)
	nonce := label("env_reveal", "nonce")
	k, pub, err := p256Public("env_reveal", "proof")
	if err != nil {
		return proofVec{}, err
	}
	ph := sha256.Sum256(params)
	signed := slices.Concat([]byte("proof/1"), []byte{0}, nonce, ph[:], []byte(method))
	digest := sha256.Sum256(signed)
	sig, err := sign(k, digest[:])
	if err != nil {
		return proofVec{}, err
	}
	return proofVec{"env_reveal", method, hexOf(params), hexOf(nonce), hexOf(pub), hexOf(signed), hexOf(sig)}, nil
}

// certVec is the certificate.json case (section 8).
type certVec struct {
	Name             string `json:"name"`
	ServerSignPublic string `json:"server_sign_public"`
	DeviceID         string `json:"device_id"`
	NoisePublic      string `json:"noise_public"`
	SignPublic       string `json:"sign_public"`
	ProofPublic      string `json:"proof_public"`
	Signed           string `json:"signed"`
	Certificate      string `json:"certificate"`
	Tampered         string `json:"tampered"`
}

// certVector builds the section 2.4 device certificate with the keys of the
// named case (certificate.json uses case device).
func certVector(name string) (certVec, error) {
	server := ed25519.NewKeyFromSeed(label(name, "server_sign"))
	serverPub := server.Public().(ed25519.PublicKey)
	noiseKey, err := x25519Key(name, "noise")
	if err != nil {
		return certVec{}, err
	}
	_, signPub, err := p256Public(name, "sign")
	if err != nil {
		return certVec{}, err
	}
	_, proofPub, err := p256Public(name, "proof")
	if err != nil {
		return certVec{}, err
	}
	body := slices.Concat([]byte{1}, []byte(idDevice), noiseKey.Public, signPub, proofPub)
	signedOf := func(body []byte) []byte { return slices.Concat([]byte("device-cert/1"), []byte{0}, body) }
	signed := signedOf(body)
	cert := slices.Concat(body, ed25519.Sign(server, signed))
	tampered := slices.Clone(cert)
	tampered[27] ^= 0x01
	if len(cert) != 305 || ed25519.Verify(serverPub, signedOf(tampered[:241]), tampered[241:]) {
		return certVec{}, errors.New("certificate: wrong length, or the tampered copy verifies")
	}
	return certVec{name, hexOf(serverPub), idDevice, hexOf(noiseKey.Public), hexOf(signPub), hexOf(proofPub),
		hexOf(signed), hexOf(cert), hexOf(tampered)}, nil
}
