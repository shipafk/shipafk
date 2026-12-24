package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Section 12 constants of control.json.
const (
	controlFile = "control.json"
	controlTS   = 1765000000000 // the server_time constant
)

// controlVec is a control.json case (section 12); a case omits the members its
// endpoint does not use. Revoked is nil for a wake and present, also when
// empty, for a report.
type controlVec struct {
	Name             string   `json:"name"`
	Endpoint         string   `json:"endpoint"`
	ServerSignPublic string   `json:"server_sign_public"`
	ServerID         string   `json:"server_id"`
	SignPublic       string   `json:"sign_public,omitempty"`
	DeviceCert       string   `json:"device_cert,omitempty"`
	Revoked          []string `json:"revoked,omitzero"`
	TS               int64    `json:"ts"`
	Signed           string   `json:"signed"`
	Sig              string   `json:"sig"`
	Request          string   `json:"request"`
}

// wakeRequest is the JSON body of POST /v1/wake; []byte members encode as
// Base64 with padding (section 1).
type wakeRequest struct {
	ServerID   string `json:"server_id"`
	DeviceCert []byte `json:"device_cert"`
	TS         int64  `json:"ts"`
	Sig        []byte `json:"sig"`
}

// reportRequest is the JSON body of POST /v1/server/report.
type reportRequest struct {
	ServerID string   `json:"server_id"`
	Revoked  []string `json:"revoked"`
	TS       int64    `json:"ts"`
	Sig      []byte   `json:"sig"`
}

// readControl returns the cases of dir/control.json by name.
func readControl(dir string) (map[string]controlVec, error) {
	raw, err := os.ReadFile(filepath.Join(dir, controlFile))
	if err != nil {
		return nil, err
	}
	var f struct {
		Vectors []controlVec `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", controlFile, err)
	}
	m := map[string]controlVec{}
	for _, v := range f.Vectors {
		m[v.Name] = v
	}
	return m, nil
}

// controlVectors builds control.json. A P-256 signature of prev is kept while it
// verifies; otherwise fresh signs anew (Generate) and !fresh fails (Verify).
func controlVectors(prev map[string]controlVec, fresh bool) ([]controlVec, error) {
	wake, err := controlWake(prev["wake"], fresh)
	if err != nil {
		return nil, err
	}
	out := []controlVec{wake}
	for _, c := range []struct {
		name    string
		revoked []string
	}{
		{"report", []string{}},
		{"report_revoked", []string{idDevice, idInvite}},
	} {
		v, err := controlReport(c.name, c.revoked)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// controlSigned is the section 12 signed bytes: "control/1", 0x00, then each
// field as a 4-byte big-endian length followed by its bytes.
func controlSigned(fields ...[]byte) []byte {
	b := []byte("control/1\x00")
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// controlServer starts a case with its server signing key.
func controlServer(name, endpoint string) (ed25519.PrivateKey, controlVec) {
	k := ed25519.NewKeyFromSeed(label(name, "server_sign"))
	pub := k.Public().(ed25519.PublicKey)
	return k, controlVec{Name: name, Endpoint: endpoint, ServerSignPublic: hexOf(pub), ServerID: serverIDOf(pub), TS: controlTS}
}

// finish records the signed bytes, the signature and the request body.
func (v *controlVec) finish(signed, sig []byte, req any) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	v.Signed, v.Sig, v.Request = hexOf(signed), hexOf(sig), string(b)
	return nil
}

// controlWake builds POST /v1/wake, signed by the device signing key.
func controlWake(prev controlVec, fresh bool) (controlVec, error) {
	const name = "wake"
	_, v := controlServer(name, "POST /v1/wake")
	cv, err := certVector(name)
	if err != nil {
		return v, err
	}
	cert, err := hex.DecodeString(cv.Certificate)
	if err != nil {
		return v, err
	}
	k, signPub, err := p256Public(name, "sign")
	if err != nil {
		return v, err
	}
	v.SignPublic, v.DeviceCert = hexOf(signPub), cv.Certificate
	signed := controlSigned([]byte(v.Endpoint), []byte(v.ServerID), cert, be64(v.TS))
	digest := sha256.Sum256(signed)
	sig, err := hex.DecodeString(prev.Sig)
	if err != nil || !ecdsa.VerifyASN1(&k.PublicKey, digest[:], sig) {
		if !fresh {
			return v, fmt.Errorf("%s %s: sig does not verify", controlFile, name)
		}
		// nil random: RFC 6979, deterministic.
		if sig, err = k.Sign(nil, digest[:], crypto.SHA256); err != nil {
			return v, err
		}
	}
	return v, v.finish(signed, sig, wakeRequest{ServerID: v.ServerID, DeviceCert: cert, TS: v.TS, Sig: sig})
}

// controlReport builds POST /v1/server/report, signed by the server key.
func controlReport(name string, revoked []string) (controlVec, error) {
	server, v := controlServer(name, "POST /v1/server/report")
	v.Revoked = revoked
	signed := controlSigned([]byte(v.Endpoint), []byte(v.ServerID), []byte(strings.Join(revoked, ",")), be64(v.TS))
	sig := ed25519.Sign(server, signed)
	return v, v.finish(signed, sig, reportRequest{ServerID: v.ServerID, Revoked: revoked, TS: v.TS, Sig: sig})
}
