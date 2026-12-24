package main

// Tests for control.json (PROTOCOL.md section 12). The signed bytes are rebuilt
// here field by field, without the functions of control.go.

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

type m32Vec struct {
	Name             string   `json:"name"`
	Endpoint         string   `json:"endpoint"`
	ServerSignPublic string   `json:"server_sign_public"`
	ServerID         string   `json:"server_id"`
	SignPublic       string   `json:"sign_public"`
	DeviceCert       string   `json:"device_cert"`
	Revoked          []string `json:"revoked"`
	TS               int64    `json:"ts"`
	Signed           string   `json:"signed"`
	Sig              string   `json:"sig"`
	Request          string   `json:"request"`
}

// m32Field is one field: its length as 4 bytes big-endian, then its bytes.
func m32Field(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

func m32Load(t *testing.T) map[string]m32Vec {
	t.Helper()
	var f struct {
		Vectors []m32Vec `json:"vectors"`
	}
	if err := json.Unmarshal(readFile(t, gen(t), "control.json"), &f); err != nil {
		t.Fatal(err)
	}
	var names []string
	out := map[string]m32Vec{}
	for _, v := range f.Vectors {
		names = append(names, v.Name)
		out[v.Name] = v
	}
	if want := []string{"wake", "report", "report_revoked"}; !slices.Equal(names, want) {
		t.Fatalf("control.json cases %v, want %v", names, want)
	}
	return out
}

func TestF32_controlWakeVector(t *testing.T) {
	v := m32Load(t)["wake"]
	seed := secret("wake", "server_sign")
	srvID := serverID(ed25519Public(seed))
	signKey := p256Key(secret("wake", "sign"))
	cert := buildCert(seed, certBody(deviceID, x25519Public(secret("wake", "noise")),
		spki(signKey), spki(p256Key(secret("wake", "proof")))))
	if len(cert) != 305 {
		t.Fatalf("oracle certificate is %d bytes, want 305", len(cert))
	}
	eq(t, "endpoint", v.Endpoint, "POST /v1/wake")
	eq(t, "server_sign_public", v.ServerSignPublic, hx(ed25519Public(seed)))
	eq(t, "server_id", v.ServerID, srvID)
	eq(t, "sign_public", v.SignPublic, hx(spki(signKey)))
	eq(t, "device_cert", v.DeviceCert, hx(cert))
	if v.TS != 1765000000000 || v.Revoked != nil {
		t.Errorf("ts %d, revoked %v; want the server_time constant and no revoked", v.TS, v.Revoked)
	}
	signed := slices.Concat([]byte("control/1"), []byte{0},
		m32Field([]byte("POST /v1/wake")),
		m32Field([]byte(srvID)),
		m32Field(cert),
		m32Field(binary.BigEndian.AppendUint64(nil, 1765000000000)))
	eq(t, "signed", v.Signed, hx(signed))
	sig := unhex(t, v.Sig)
	d := sha256.Sum256(signed)
	if !ecdsa.VerifyASN1(&signKey.PublicKey, d[:], sig) {
		t.Error("sig does not verify over the rebuilt bytes")
	}
	m32Request(t, v.Request, map[string]any{
		"server_id": srvID, "device_cert": base64.StdEncoding.EncodeToString(cert),
		"ts": float64(1765000000000), "sig": base64.StdEncoding.EncodeToString(sig),
	})
}

func TestF32_controlReportVectors(t *testing.T) {
	vs := m32Load(t)
	for _, c := range []struct {
		name    string
		revoked []string
		joined  string
	}{
		{"report", []string{}, ""},
		{"report_revoked", []string{deviceID, inviteID}, deviceID + "," + inviteID},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := vs[c.name]
			seed := secret(c.name, "server_sign")
			srvID := serverID(ed25519Public(seed))
			eq(t, "endpoint", v.Endpoint, "POST /v1/server/report")
			eq(t, "server_sign_public", v.ServerSignPublic, hx(ed25519Public(seed)))
			eq(t, "server_id", v.ServerID, srvID)
			if v.TS != 1765000000000 || v.Revoked == nil || !slices.Equal(v.Revoked, c.revoked) ||
				v.DeviceCert != "" || v.SignPublic != "" {
				t.Errorf("vector = %+v, want revoked %v present and no device members", v, c.revoked)
			}
			signed := slices.Concat([]byte("control/1"), []byte{0},
				m32Field([]byte("POST /v1/server/report")),
				m32Field([]byte(srvID)),
				m32Field([]byte(c.joined)),
				m32Field(binary.BigEndian.AppendUint64(nil, 1765000000000)))
			eq(t, "signed", v.Signed, hx(signed))
			sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), signed)
			eq(t, "sig", v.Sig, hx(sig))
			revoked := []any{}
			for _, id := range c.revoked {
				revoked = append(revoked, id)
			}
			m32Request(t, v.Request, map[string]any{
				"server_id": srvID, "revoked": revoked,
				"ts": float64(1765000000000), "sig": base64.StdEncoding.EncodeToString(sig),
			})
		})
	}
}

// m32Request compares the request body member by member; member order is free.
func m32Request(t *testing.T, got string, want map[string]any) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("request: %v", err)
	}
	g, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "request", string(g), string(w))
}

// control/1 bytes are never bytes of another kind.
func TestF32_controlPrefixIsDistinct(t *testing.T) {
	for name, v := range m32Load(t) {
		signed := unhex(t, v.Signed)
		if !strings.HasPrefix(string(signed), "control/1\x00") {
			t.Errorf("%s: signed bytes do not start with control/1 and 0x00", name)
		}
	}
}
