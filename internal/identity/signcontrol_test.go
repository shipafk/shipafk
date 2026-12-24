package identity_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
)

// m32s13Framed is prefix followed by each field as a 4-byte big-endian length and its bytes.
func m32s13Framed(prefix string, fields ...string) []byte {
	b := []byte(prefix)
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func TestF32_signControlMatchesTheReportVectors(t *testing.T) {
	var f struct {
		Vectors []struct {
			Name             string `json:"name"`
			ServerSignPublic string `json:"server_sign_public"`
			Signed           string `json:"signed"`
			Sig              string `json:"sig"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "control.json"), &f); err != nil {
		t.Fatalf("control.json: %v", err)
	}
	checked := 0
	for _, v := range f.Vectors {
		if v.Name != "report" && v.Name != "report_revoked" {
			continue
		}
		checked++
		srv, err := identity.FromKeys(label(v.Name+"/server_sign"), label(v.Name+"/server_noise"))
		if err != nil {
			t.Fatalf("FromKeys: %v", err)
		}
		if !bytes.Equal(srv.SignPublic(), unhex(t, v.ServerSignPublic)) {
			t.Fatalf("%s: the public key is not server_sign_public", v.Name)
		}
		sig, err := srv.SignControl(unhex(t, v.Signed))
		if err != nil {
			t.Fatalf("%s: SignControl: %v", v.Name, err)
		}
		if !bytes.Equal(sig, unhex(t, v.Sig)) {
			t.Errorf("%s: the signature is not the vector's", v.Name)
		}
	}
	if checked != 2 {
		t.Fatalf("checked %d report cases, want 2", checked)
	}
}

func TestF32_signControlRefusesEverythingElse(t *testing.T) {
	srv, err := identity.FromKeys(label("m32s13/server_sign"), label("m32s13/server_noise"))
	if err != nil {
		t.Fatalf("FromKeys: %v", err)
	}
	const prefix = "control/1\x00"
	good := m32s13Framed(prefix, "POST /v1/server/report", "srv")
	if _, err := srv.SignControl(good); err != nil {
		t.Fatalf("well-formed control/1 bytes refused: %v", err)
	}
	for name, in := range map[string][]byte{
		"push/1":                  m32s13Framed("push/1\x00", "POST /v1/push", "x"),
		"relay/1":                 append([]byte("relay/1\x00"), bytes.Repeat([]byte{1}, 32)...),
		"device-cert/1":           append([]byte("device-cert/1\x00"), bytes.Repeat([]byte{1}, 241)...),
		"proof/1":                 m32s13Framed("proof/1\x00", "method", "params"),
		"empty":                   {},
		"prefix without 0x00":     m32s13Framed("control/1", "POST /v1/server/report"),
		"prefix alone":            []byte(prefix),
		"control/10":              m32s13Framed("control/10\x00", "POST /v1/server/report"),
		"truncated length":        append([]byte(prefix), 0, 0, 0),
		"truncated field":         good[:len(good)-1],
		"trailing bytes":          append(bytes.Clone(good), 0),
		"prefix not at the start": append([]byte{0}, good...),
	} {
		t.Run(name, func(t *testing.T) {
			sig, err := srv.SignControl(in)
			if err == nil || sig != nil {
				t.Errorf("SignControl gave %d signature bytes and error %v, want none and an error", len(sig), err)
			}
		})
	}
}
