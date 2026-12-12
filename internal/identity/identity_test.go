package identity_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
)

// Independent oracle for PROTOCOL.md sections 1, 2.2, 2.4 and 8. It does not import
// protocol/cmd/vectors or the package under test.

const (
	certPrefix = "device-cert/1\x00" // PROTOCOL 2.4 signed-bytes prefix
	certSize   = 305
	signedEnd  = 241 // certificate bytes 0 to 240 are signed
	// p256Prefix starts every 91-byte P-256 SPKI (PROTOCOL 1).
	p256Prefix = "3059301306072a8648ce3d020106082a8648ce3d03010703420004"
)

var serverIDPattern = regexp.MustCompile(`^srv_[a-z2-7]{26}$`)

// label is the vector secret for "<case name>/<key name>" (PROTOCOL 8).
func label(name string) []byte {
	h := sha256.Sum256([]byte(name))
	return h[:]
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex in vector: %v", err)
	}
	return b
}

func oracleServerID(pub []byte) string {
	sum := sha256.Sum256(pub)
	return "srv_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]))
}

// oracleCert builds and signs a certificate by hand with any version byte and key bytes,
// so a test can hand the verifier a well-signed certificate whose content is wrong.
func oracleCert(seed []byte, version byte, id string, noise, sign, proof []byte) []byte {
	body := []byte{version}
	body = append(body, id...)
	body = append(body, noise...)
	body = append(body, sign...)
	body = append(body, proof...)
	msg := append([]byte(certPrefix), body...)
	return append(body, ed25519.Sign(ed25519.NewKeyFromSeed(seed), msg)...)
}

type certVector struct {
	Name, DeviceID                                         string
	ServerSignPublic, NoisePublic, SignPublic, ProofPublic []byte
	Signed, Certificate, Tampered                          []byte
}

func loadCertVector(t *testing.T) certVector {
	t.Helper()
	var f struct {
		Vectors []map[string]string `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "certificate.json"), &f); err != nil {
		t.Fatalf("certificate.json: %v", err)
	}
	if len(f.Vectors) != 1 || f.Vectors[0]["name"] != "device" {
		t.Fatalf("certificate.json: want one case named device")
	}
	m := f.Vectors[0]
	return certVector{
		Name:             m["name"],
		DeviceID:         m["device_id"],
		ServerSignPublic: unhex(t, m["server_sign_public"]),
		NoisePublic:      unhex(t, m["noise_public"]),
		SignPublic:       unhex(t, m["sign_public"]),
		ProofPublic:      unhex(t, m["proof_public"]),
		Signed:           unhex(t, m["signed"]),
		Certificate:      unhex(t, m["certificate"]),
		Tampered:         unhex(t, m["tampered"]),
	}
}

type handshakeVector struct {
	Name             string `json:"name"`
	ServerSignPublic string `json:"server_sign_public"`
	ServerID         string `json:"server_id"`
	RespStatic       string `json:"resp_static"`
	InitRemoteStatic string `json:"init_remote_static"`
}

func loadHandshakeVectors(t *testing.T) []handshakeVector {
	t.Helper()
	var f struct {
		Vectors []handshakeVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "handshake.json"), &f); err != nil {
		t.Fatalf("handshake.json: %v", err)
	}
	if len(f.Vectors) != 4 {
		t.Fatalf("handshake.json: want 4 cases, got %d", len(f.Vectors))
	}
	return f.Vectors
}

func (v certVector) device() identity.Device {
	return identity.Device{ID: v.DeviceID, NoisePublic: v.NoisePublic, SignPublic: v.SignPublic, ProofPublic: v.ProofPublic}
}

// vectorServer is the certificate.json server. Its Noise key plays no part in a
// certificate, so any 32 bytes do.
func vectorServer(t *testing.T) *identity.Server {
	t.Helper()
	srv, err := identity.FromKeys(label("device/server_sign"), label("device/server_noise"))
	if err != nil {
		t.Fatalf("FromKeys: %v", err)
	}
	return srv
}

func mustVerify(t *testing.T, pub ed25519.PublicKey, cert []byte) identity.Device {
	t.Helper()
	d, err := identity.VerifyCertificate(pub, cert)
	if err != nil {
		t.Fatalf("VerifyCertificate rejects a valid certificate: %v", err)
	}
	return d
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// F-02 AC1 (certificate leg): the Go implementation reproduces certificate.json byte for
// byte, verifies "certificate" and rejects "tampered".
func TestF02_A1_certificateVectorDeviceValidTamperedFails(t *testing.T) {
	v := loadCertVector(t)
	seed := label("device/server_sign")

	// Oracle sanity: the vector follows PROTOCOL 2.4 and 8.
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	if !bytes.Equal(pub, v.ServerSignPublic) {
		t.Fatal("oracle: server_sign_public is not the key of label device/server_sign")
	}
	if !bytes.Equal(v.Signed, append([]byte(certPrefix), v.Certificate[:signedEnd]...)) {
		t.Fatal("oracle: signed is not prefix || 0x00 || certificate[0:241]")
	}
	if !ed25519.Verify(pub, v.Signed, v.Certificate[signedEnd:]) {
		t.Fatal("oracle: certificate signature does not verify over signed")
	}
	if !bytes.Equal(oracleCert(seed, 0x01, v.DeviceID, v.NoisePublic, v.SignPublic, v.ProofPublic), v.Certificate) {
		t.Fatal("oracle: hand-built certificate differs from the vector")
	}
	wantTampered := bytes.Clone(v.Certificate)
	wantTampered[27] ^= 0x01
	if !bytes.Equal(v.Tampered, wantTampered) {
		t.Fatal("oracle: tampered is not certificate with byte 27 XOR 0x01")
	}

	srv := vectorServer(t)
	if !bytes.Equal(srv.SignPublic(), v.ServerSignPublic) {
		t.Errorf("SignPublic differs from server_sign_public")
	}
	cert, err := srv.IssueCertificate(v.device())
	if err != nil {
		t.Fatalf("IssueCertificate: %v", err)
	}
	if len(cert) != certSize {
		t.Fatalf("certificate is %d bytes, want %d", len(cert), certSize)
	}
	if !bytes.Equal(cert, v.Certificate) {
		t.Errorf("issued certificate differs from certificate.json at offset %d", firstDiff(cert, v.Certificate))
	}

	got := mustVerify(t, v.ServerSignPublic, v.Certificate)
	if got.ID != v.DeviceID || !bytes.Equal(got.NoisePublic, v.NoisePublic) ||
		!bytes.Equal(got.SignPublic, v.SignPublic) || !bytes.Equal(got.ProofPublic, v.ProofPublic) {
		t.Errorf("VerifyCertificate returned fields that differ from the vector")
	}

	if _, err := identity.VerifyCertificate(v.ServerSignPublic, v.Tampered); err == nil {
		t.Error("VerifyCertificate accepts the tampered certificate")
	}
	other := ed25519.NewKeyFromSeed(label("device/other_server")).Public().(ed25519.PublicKey)
	if _, err := identity.VerifyCertificate(other, v.Certificate); err == nil {
		t.Error("VerifyCertificate accepts the certificate under another server's key")
	}
}

// F-02 AC1 (identity leg): server keys from the vector labels give the vector's public
// keys and server_id (PROTOCOL 2.2, 8).
func TestF02_A1_serverIdFromVectorKeys(t *testing.T) {
	// PROTOCOL 2.2 example: RFC 8032 test 1 public key.
	rfc := []byte{
		0xd7, 0x5a, 0x98, 0x01, 0x82, 0xb1, 0x0a, 0xb7, 0xd5, 0x4b, 0xfe, 0xd3, 0xc9, 0x64, 0x07, 0x3a,
		0x0e, 0xe1, 0x72, 0xf3, 0xda, 0xa6, 0x23, 0x25, 0xaf, 0x02, 0x1a, 0x68, 0xf7, 0x07, 0x51, 0x1a,
	}
	if got, want := identity.ServerID(rfc), "srv_eh7ddx5bksrgcytl7bkai36se4"; got != want {
		t.Errorf("ServerID(RFC 8032 test 1) = %q, want %q", got, want)
	}

	for _, v := range loadHandshakeVectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			seed := label(v.Name + "/server_sign")
			noise := label(v.Name + "/resp_static")
			if hex.EncodeToString(noise) != v.RespStatic {
				t.Fatal("oracle: resp_static is not the key of its label")
			}
			wantPub := unhex(t, v.ServerSignPublic)
			if oracleServerID(wantPub) != v.ServerID {
				t.Fatal("oracle: server_id does not derive from server_sign_public")
			}

			if got := identity.ServerID(wantPub); got != v.ServerID {
				t.Errorf("ServerID(server_sign_public) = %q, want %q", got, v.ServerID)
			}
			srv, err := identity.FromKeys(seed, noise)
			if err != nil {
				t.Fatalf("FromKeys: %v", err)
			}
			if !bytes.Equal(srv.SignPublic(), wantPub) {
				t.Error("SignPublic differs from server_sign_public")
			}
			if srv.ID() != v.ServerID {
				t.Errorf("ID() = %q, want %q", srv.ID(), v.ServerID)
			}
			if !bytes.Equal(srv.NoisePublic(), unhex(t, v.InitRemoteStatic)) {
				t.Error("NoisePublic differs from init_remote_static")
			}
		})
	}
}

// Every single-bit change anywhere in the 305 bytes must fail verification (S08 reviewer
// focus; PROTOCOL 2.4).
func TestF06_B_everyBitFlipOfCertificateFailsVerify(t *testing.T) {
	v := loadCertVector(t)
	mustVerify(t, v.ServerSignPublic, v.Certificate)

	accepted := 0
	for i := range v.Certificate {
		for bit := range 8 {
			c := bytes.Clone(v.Certificate)
			c[i] ^= 1 << bit
			if _, err := identity.VerifyCertificate(v.ServerSignPublic, c); err == nil {
				accepted++
				if accepted <= 5 {
					t.Errorf("flip of byte %d bit %d verifies", i, bit)
				}
			}
		}
	}
	if accepted > 0 {
		t.Errorf("%d of %d single-bit flips verify", accepted, len(v.Certificate)*8)
	}
}

// Device signing and proof keys are P-256 SPKI DER, uncompressed, exactly 91 bytes with
// the fixed prefix (PROTOCOL 1); issue and verify both refuse anything else.
func TestF06_B_spkiNotP256Or91BytesRejected(t *testing.T) {
	v := loadCertVector(t)
	seed := label("device/server_sign")
	srv := vectorServer(t)
	if _, err := srv.IssueCertificate(v.device()); err != nil {
		t.Fatalf("IssueCertificate rejects the vector device: %v", err)
	}
	mustVerify(t, v.ServerSignPublic, oracleCert(seed, 0x01, v.DeviceID, v.NoisePublic, v.SignPublic, v.ProofPublic))

	valid := v.SignPublic
	if !strings.HasPrefix(hex.EncodeToString(valid), p256Prefix) || len(valid) != 91 {
		t.Fatal("oracle: vector sign_public is not a 91-byte P-256 SPKI")
	}

	p384, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384SPKI, err := x509.MarshalPKIXPublicKey(p384.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSPKI, err := x509.MarshalPKIXPublicKey(edPub)
	if err != nil {
		t.Fatal(err)
	}
	// Compressed P-256 point in a 59-byte SPKI.
	point := valid[26:] // 0x04 || X || Y
	compressed := append(unhex(t, "3039301306072a8648ce3d020106082a8648ce3d030107032200"), 0x02|(point[64]&1))
	compressed = append(compressed, point[1:33]...)

	offCurve := bytes.Clone(valid)
	offCurve[90] ^= 0x01
	if _, err := ecdh.P256().NewPublicKey(offCurve[26:]); err == nil {
		t.Fatal("oracle: off-curve case is on the curve")
	}
	overP := append(bytes.Clone(valid[:27]), bytes.Repeat([]byte{0xff}, 64)...)

	type badKey struct {
		name string
		spki []byte
	}
	notNinetyOne := []badKey{
		{"empty", nil},
		{"90 bytes", bytes.Clone(valid[:90])},
		{"92 bytes", append(bytes.Clone(valid), 0x00)},
		{"P-384", p384SPKI},
		{"Ed25519", edSPKI},
		{"P-256 compressed", compressed},
	}
	ninetyOne := []badKey{
		{"point not on curve", offCurve},
		{"coordinates not below p", overP},
	}
	for i := range len(p256Prefix) / 2 {
		b := bytes.Clone(valid)
		b[i] ^= 0x01
		ninetyOne = append(ninetyOne, badKey{fmt.Sprintf("prefix byte %d changed", i), b})
	}

	for _, k := range append(notNinetyOne, ninetyOne...) {
		d := v.device()
		d.SignPublic = k.spki
		if _, err := srv.IssueCertificate(d); err == nil {
			t.Errorf("IssueCertificate accepts signing key %s", k.name)
		}
		d = v.device()
		d.ProofPublic = k.spki
		if _, err := srv.IssueCertificate(d); err == nil {
			t.Errorf("IssueCertificate accepts proof key %s", k.name)
		}
	}
	for _, k := range ninetyOne {
		c := oracleCert(seed, 0x01, v.DeviceID, v.NoisePublic, k.spki, v.ProofPublic)
		if _, err := identity.VerifyCertificate(v.ServerSignPublic, c); err == nil {
			t.Errorf("VerifyCertificate accepts a signed certificate whose signing key is %s", k.name)
		}
		c = oracleCert(seed, 0x01, v.DeviceID, v.NoisePublic, v.SignPublic, k.spki)
		if _, err := identity.VerifyCertificate(v.ServerSignPublic, c); err == nil {
			t.Errorf("VerifyCertificate accepts a signed certificate whose proof key is %s", k.name)
		}
	}
}

// A verifier rejects any length other than 305 and a version other than 0x01, even when
// the signature is good; issuing refuses fields that do not fit the layout (PROTOCOL 2.4).
func TestF06_B_certificateWrongLengthOrVersionRejected(t *testing.T) {
	v := loadCertVector(t)
	seed := label("device/server_sign")
	mustVerify(t, v.ServerSignPublic, v.Certificate)

	for _, c := range [][]byte{nil, v.Certificate[:signedEnd], v.Certificate[:certSize-1], append(bytes.Clone(v.Certificate), 0x00)} {
		if _, err := identity.VerifyCertificate(v.ServerSignPublic, c); err == nil {
			t.Errorf("VerifyCertificate accepts a %d-byte certificate", len(c))
		}
	}
	for _, ver := range []byte{0x00, 0x02, 0xff} {
		c := oracleCert(seed, ver, v.DeviceID, v.NoisePublic, v.SignPublic, v.ProofPublic)
		if _, err := identity.VerifyCertificate(v.ServerSignPublic, c); err == nil {
			t.Errorf("VerifyCertificate accepts version 0x%02x", ver)
		}
	}
	for _, pub := range [][]byte{nil, v.ServerSignPublic[:31], append(bytes.Clone(v.ServerSignPublic), 0x00)} {
		if _, err := identity.VerifyCertificate(pub, v.Certificate); err == nil {
			t.Errorf("VerifyCertificate accepts a %d-byte server key", len(pub))
		}
	}

	srv := vectorServer(t)
	if _, err := srv.IssueCertificate(v.device()); err != nil {
		t.Fatalf("IssueCertificate rejects the vector device: %v", err)
	}
	for _, id := range []string{"", v.DeviceID[:25], v.DeviceID + "A"} {
		d := v.device()
		d.ID = id
		if _, err := srv.IssueCertificate(d); err == nil {
			t.Errorf("IssueCertificate accepts a %d-byte device id", len(id))
		}
	}
	for _, n := range [][]byte{nil, v.NoisePublic[:31], append(bytes.Clone(v.NoisePublic), 0x00)} {
		d := v.device()
		d.NoisePublic = n
		if _, err := srv.IssueCertificate(d); err == nil {
			t.Errorf("IssueCertificate accepts a %d-byte Noise key", len(n))
		}
	}
}

// F-06 edge case: the fingerprint is the first 8 characters of server_id, srv_ included.
func TestF06_B_fingerprintIsFirst8CharsOfServerId(t *testing.T) {
	if got := identity.Fingerprint("srv_eh7ddx5bksrgcytl7bkai36se4"); got != "srv_eh7d" {
		t.Errorf("Fingerprint(PROTOCOL 2.2 example) = %q, want %q", got, "srv_eh7d")
	}
	for _, v := range loadHandshakeVectors(t) {
		if got := identity.Fingerprint(v.ServerID); got != v.ServerID[:8] {
			t.Errorf("%s: Fingerprint = %q, want %q", v.Name, got, v.ServerID[:8])
		}
	}
	srv, err := identity.FromKeys(label("accept/server_sign"), label("accept/resp_static"))
	if err != nil {
		t.Fatalf("FromKeys: %v", err)
	}
	if got := identity.Fingerprint(srv.ID()); got != "srv_hsaw" {
		t.Errorf("Fingerprint(accept server) = %q, want %q", got, "srv_hsaw")
	}
}

// Key generation (S08 notes): fresh keys every time, a well-formed server_id, and
// certificates that verify only under their own server's key.
func TestF06_B_generateMakesFreshWellFormedKeys(t *testing.T) {
	a, err := identity.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	b, err := identity.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if bytes.Equal(a.SignPublic(), b.SignPublic()) || bytes.Equal(a.NoisePublic(), b.NoisePublic()) || a.ID() == b.ID() {
		t.Error("two Generate calls share a key or server_id")
	}
	if len(a.SignPublic()) != ed25519.PublicKeySize || len(a.NoisePublic()) != 32 {
		t.Errorf("key sizes %d and %d, want 32 and 32", len(a.SignPublic()), len(a.NoisePublic()))
	}
	if !serverIDPattern.MatchString(a.ID()) || a.ID() != oracleServerID(a.SignPublic()) || identity.ServerID(a.SignPublic()) != a.ID() {
		t.Errorf("ID() = %q does not derive from SignPublic per PROTOCOL 2.2", a.ID())
	}

	spki := func() []byte {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(k.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	noise, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d := identity.Device{ID: "01J0000000000000000000000Z", NoisePublic: noise.PublicKey().Bytes(), SignPublic: spki(), ProofPublic: spki()}
	cert, err := a.IssueCertificate(d)
	if err != nil {
		t.Fatalf("IssueCertificate: %v", err)
	}
	if len(cert) != certSize {
		t.Fatalf("certificate is %d bytes, want %d", len(cert), certSize)
	}
	if got := mustVerify(t, a.SignPublic(), cert); got.ID != d.ID || !bytes.Equal(got.SignPublic, d.SignPublic) {
		t.Error("VerifyCertificate returned fields that differ from the issued device")
	}
	if _, err := identity.VerifyCertificate(b.SignPublic(), cert); err == nil {
		t.Error("certificate of server a verifies under server b's key")
	}
}

// Private keys never reach a print of the identity or an error (S08 reviewer focus,
// SPEC 8.3).
func TestF06_B_privateKeysNeverPrinted(t *testing.T) {
	seed := label("print/server_sign")
	noise := label("print/noise")
	priv := ed25519.NewKeyFromSeed(seed)
	secrets := testkit.NewSecrets()
	secrets.Add(t, "server sign seed", string(seed))
	secrets.Add(t, "server sign seed prefix", string(seed[:31]))
	secrets.Add(t, "server sign private key", string(priv))
	secrets.Add(t, "server noise private key", string(noise))
	secrets.Add(t, "server noise private key prefix", string(noise[:31]))

	// The shapes fmt gives a byte slice or array inside a struct: decimal list and Go
	// literal, plus upper-case hex, which the registry does not cover.
	var shapes []string
	for _, k := range [][]byte{seed, noise} {
		shapes = append(shapes,
			strings.TrimSuffix(fmt.Sprint(k), "]"),
			strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%#v", k), "[]byte{"), "}"),
			strings.ToUpper(hex.EncodeToString(k)))
	}
	check := func(where, out string) {
		t.Helper()
		secrets.AssertAbsent(t, where, []byte(out))
		for _, s := range shapes {
			if strings.Contains(out, s) {
				t.Errorf("%s prints a private key", where)
				return
			}
		}
	}

	srv, err := identity.FromKeys(seed, noise)
	if err != nil {
		t.Fatalf("FromKeys: %v", err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X"} {
		check("fmt "+verb, fmt.Sprintf(verb, srv))
	}

	if _, err := identity.FromKeys(seed[:31], noise); err == nil {
		t.Error("FromKeys accepts a 31-byte Ed25519 seed")
	} else {
		check("FromKeys error (short seed)", err.Error())
	}
	if _, err := identity.FromKeys(seed, noise[:31]); err == nil {
		t.Error("FromKeys accepts a 31-byte X25519 private key")
	} else {
		check("FromKeys error (short Noise key)", err.Error())
	}
	if _, err := srv.IssueCertificate(identity.Device{}); err == nil {
		t.Error("IssueCertificate accepts an empty device")
	} else {
		check("IssueCertificate error", err.Error())
	}
}
