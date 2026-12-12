package main

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Section 8 constants of push.json.
const (
	pushFile      = "push.json"
	pushTS        = 1765000000000 // the server_time constant
	pushTTL       = 3600
	pushRegID     = "pr_01J0000000000000000000000G"
	pushFCMToken  = "example-fcm-token"
	pushApproval  = "01J0000000000000000000000F"
	pushSession   = "550e8400-e29b-41d4-a716-446655440000"
	pushInfo      = "push/1" // section 11.2 HPKE info
	pushPlaintext = `{"title":"Approval needed","body":"A session in demo asks to run a command","ids":{"session_id":"` +
		pushSession + `","approval_id":"` + pushApproval + `"}}`
)

// pushVec is a push.json case (section 8); a case omits the members its
// endpoint does not use.
type pushVec struct {
	Name             string `json:"name"`
	Endpoint         string `json:"endpoint"`
	ServerSignPublic string `json:"server_sign_public"`
	ServerID         string `json:"server_id"`
	NoisePublic      string `json:"noise_public,omitempty"`
	SignPublic       string `json:"sign_public,omitempty"`
	DeviceCert       string `json:"device_cert,omitempty"`
	FCMToken         string `json:"fcm_token,omitempty"`
	Platform         string `json:"platform,omitempty"`
	PushRegID        string `json:"push_reg_id,omitempty"`
	By               string `json:"by,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Category         string `json:"category,omitempty"`
	Collapse         string `json:"collapse,omitempty"`
	TTL              int64  `json:"ttl,omitempty"`
	Plaintext        string `json:"plaintext,omitempty"`
	Info             string `json:"info,omitempty"`
	AAD              string `json:"aad,omitempty"`
	Sealed           string `json:"sealed,omitempty"`
	TS               int64  `json:"ts"`
	Signed           string `json:"signed"`
	Sig              string `json:"sig"`
	Request          string `json:"request"`
}

// pushRequest is the JSON body of a section 11 request, members in SPEC 6.5
// order; []byte members encode as Base64 with padding (section 1).
type pushRequest struct {
	ServerSignKey []byte `json:"server_sign_key,omitempty"`
	DeviceCert    []byte `json:"device_cert,omitempty"`
	FCMToken      string `json:"fcm_token,omitempty"`
	Platform      string `json:"platform,omitempty"`
	PushRegID     string `json:"push_reg_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Category      string `json:"category,omitempty"`
	Collapse      string `json:"collapse,omitempty"`
	TTL           int64  `json:"ttl,omitempty"`
	Sealed        []byte `json:"sealed,omitempty"`
	By            string `json:"by,omitempty"`
	TS            int64  `json:"ts"`
	Sig           []byte `json:"sig"`
}

// readPush returns the cases of dir/push.json by name.
func readPush(dir string) (map[string]pushVec, error) {
	raw, err := os.ReadFile(filepath.Join(dir, pushFile))
	if err != nil {
		return nil, err
	}
	var f struct {
		Vectors []pushVec `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", pushFile, err)
	}
	m := map[string]pushVec{}
	for _, v := range f.Vectors {
		m[v.Name] = v
	}
	return m, nil
}

// pushVectors builds push.json. HPKE sealing and ECDSA are randomised, so a
// case keeps the sealed value and P-256 signature of prev while they still
// open and verify; otherwise fresh makes new ones (Generate) and !fresh fails
// (Verify).
func pushVectors(prev map[string]pushVec, fresh bool) ([]pushVec, error) {
	reg, err := pushRegister(prev["register"], fresh)
	if err != nil {
		return nil, err
	}
	out := []pushVec{reg}
	for _, c := range []struct{ name, kind string }{{"push_alert", "alert"}, {"push_withdraw", "withdraw"}} {
		v, err := pushSend(c.name, c.kind, prev[c.name], fresh)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	for _, c := range []struct{ name, by string }{{"delete_by_server", "server"}, {"delete_by_device", "device"}} {
		v, err := pushDelete(c.name, c.by, prev[c.name], fresh)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// pushSigned is the section 11.1 signed bytes: "push/1", 0x00, then each field
// as a 4-byte big-endian length followed by its bytes.
func pushSigned(fields ...[]byte) []byte {
	b := []byte("push/1\x00")
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func be64(n int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(n)) }

// pushServer starts a case with its server signing key.
func pushServer(name, endpoint string) (ed25519.PrivateKey, pushVec) {
	k := ed25519.NewKeyFromSeed(label(name, "server_sign"))
	pub := k.Public().(ed25519.PublicKey)
	return k, pushVec{Name: name, Endpoint: endpoint, ServerSignPublic: hexOf(pub), ServerID: serverIDOf(pub), TS: pushTS}
}

// finish records the signed bytes, the signature and the request body.
func (v *pushVec) finish(signed, sig []byte, req pushRequest) error {
	req.TS, req.Sig = v.TS, sig
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	v.Signed, v.Sig, v.Request = hexOf(signed), hexOf(sig), string(b)
	return nil
}

// p256Sig keeps the earlier signature if it verifies over signed, else signs
// with RFC 6979 (nil random) when fresh.
func p256Sig(name, prevSig string, fresh bool, k *ecdsa.PrivateKey, signed []byte) ([]byte, error) {
	d := sha256.Sum256(signed)
	if old, err := hex.DecodeString(prevSig); err == nil && ecdsa.VerifyASN1(&k.PublicKey, d[:], old) {
		return old, nil
	}
	if !fresh {
		return nil, fmt.Errorf("%s %s: sig does not verify", pushFile, name)
	}
	return k.Sign(nil, d[:], crypto.SHA256)
}

// sealFor keeps the earlier sealed value if it opens to pt, else seals pt to
// the device Noise key when fresh (section 11.2).
func sealFor(name, prevSealed string, fresh bool, noise *ecdh.PrivateKey, info, aad, pt []byte) ([]byte, error) {
	k, err := hpke.NewDHKEMPrivateKey(noise)
	if err != nil {
		return nil, err
	}
	opens := func(sealed []byte) bool {
		if len(sealed) <= 32 {
			return false
		}
		r, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info)
		if err != nil {
			return false
		}
		got, err := r.Open(aad, sealed[32:])
		return err == nil && bytes.Equal(got, pt)
	}
	if old, err := hex.DecodeString(prevSealed); err == nil && opens(old) {
		return old, nil
	}
	if !fresh {
		return nil, fmt.Errorf("%s %s: sealed does not open to the plaintext", pushFile, name)
	}
	pk, err := hpke.NewDHKEMPublicKey(noise.PublicKey())
	if err != nil {
		return nil, err
	}
	enc, s, err := hpke.NewSender(pk, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info)
	if err != nil {
		return nil, err
	}
	ct, err := s.Seal(aad, pt)
	if err != nil {
		return nil, err
	}
	sealed := slices.Concat(enc, ct)
	if !opens(sealed) {
		return nil, fmt.Errorf("%s %s: fresh sealed value does not open", pushFile, name)
	}
	return sealed, nil
}

// pushRegister builds POST /v1/registrations, signed by the device signing key.
func pushRegister(prev pushVec, fresh bool) (pushVec, error) {
	const name = "register"
	server, v := pushServer(name, "POST /v1/registrations")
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
	serverPub := server.Public().(ed25519.PublicKey)
	v.SignPublic, v.DeviceCert, v.FCMToken, v.Platform = hexOf(signPub), cv.Certificate, pushFCMToken, "ios"
	signed := pushSigned([]byte(v.Endpoint), serverPub, cert, []byte(v.FCMToken), []byte(v.Platform), be64(v.TS))
	sig, err := p256Sig(name, prev.Sig, fresh, k, signed)
	if err != nil {
		return v, err
	}
	return v, v.finish(signed, sig, pushRequest{ServerSignKey: serverPub, DeviceCert: cert, FCMToken: v.FCMToken, Platform: v.Platform})
}

// pushSend builds POST /v1/push of the given kind, signed by the server key;
// only kind alert carries sealed.
func pushSend(name, kind string, prev pushVec, fresh bool) (pushVec, error) {
	server, v := pushServer(name, "POST /v1/push")
	v.PushRegID, v.Kind, v.Category, v.Collapse, v.TTL = pushRegID, kind, "approval", pushApproval, pushTTL
	var sealed []byte
	if kind == "alert" {
		noise, err := ecdh.X25519().NewPrivateKey(label(name, "noise"))
		if err != nil {
			return v, err
		}
		devPub := noise.PublicKey().Bytes()
		info, aad, pt := []byte(pushInfo), slices.Concat([]byte(v.ServerID), devPub), []byte(pushPlaintext)
		if sealed, err = sealFor(name, prev.Sealed, fresh, noise, info, aad, pt); err != nil {
			return v, err
		}
		v.NoisePublic, v.Plaintext, v.Info, v.AAD, v.Sealed = hexOf(devPub), hexOf(pt), hexOf(info), hexOf(aad), hexOf(sealed)
	}
	signed := pushSigned([]byte(v.Endpoint), []byte(v.PushRegID), []byte(kind), []byte(v.Category), []byte(v.Collapse),
		be64(v.TTL), sealed, be64(v.TS))
	return v, v.finish(signed, ed25519.Sign(server, signed), pushRequest{PushRegID: v.PushRegID, Kind: kind,
		Category: v.Category, Collapse: v.Collapse, TTL: v.TTL, Sealed: sealed})
}

// pushDelete builds DELETE /v1/registrations/{id}, signed by the server key or
// by the device signing key as by says.
func pushDelete(name, by string, prev pushVec, fresh bool) (pushVec, error) {
	server, v := pushServer(name, "DELETE /v1/registrations/"+pushRegID)
	v.PushRegID, v.By = pushRegID, by
	signed := pushSigned([]byte(v.Endpoint), []byte(by), be64(v.TS))
	sig := ed25519.Sign(server, signed)
	if by == "device" {
		k, signPub, err := p256Public(name, "sign")
		if err != nil {
			return v, err
		}
		v.SignPublic = hexOf(signPub)
		if sig, err = p256Sig(name, prev.Sig, fresh, k, signed); err != nil {
			return v, err
		}
	}
	return v, v.finish(signed, sig, pushRequest{By: by})
}
