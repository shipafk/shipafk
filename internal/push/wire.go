package push

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"

	"github.com/shipafk/shipafk/internal/identity"
)

// Wire format of the push gateway requests (PROTOCOL.md 11.1) and the sealed payload (11.2).

const (
	MaxPlaintext = 2048 // bytes of the sealed JSON {title, body, ids}
	MaxSealed    = 2096 // enc 32 + MaxPlaintext + tag 16

	signedPrefix = "push/1\x00"
	sealInfo     = "push/1"
	pushPath     = "/v1/push"
	regPath      = "/v1/registrations/"
	kindAlert    = "alert"
	kindWithdraw = "withdraw"
)

// PushRequest holds the fields of POST /v1/push (PROTOCOL.md 11.1). TS is Unix ms.
type PushRequest struct {
	PushRegID string
	Kind      string
	Category  string
	Collapse  string
	TTL       uint64
	Sealed    []byte
	TS        uint64
}

// signed is the push/1 prefix followed by each field as a 4-byte big-endian length and its
// bytes.
func signed(fields ...[]byte) []byte {
	b := []byte(signedPrefix)
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// kind is the value in effect: a request without kind is an alert (PROTOCOL.md 11.3).
func (r PushRequest) kind() string {
	if r.Kind == "" {
		return kindAlert
	}
	return r.Kind
}

// PushSignedBytes are the push/1 signed bytes of a POST /v1/push.
func PushSignedBytes(r PushRequest) []byte {
	return signed([]byte("POST "+pushPath), []byte(r.PushRegID), []byte(r.kind()), []byte(r.Category),
		[]byte(r.Collapse), u64(r.TTL), r.Sealed, u64(r.TS))
}

// DeleteSignedBytes are the push/1 signed bytes of a DELETE /v1/registrations/{id}.
func DeleteSignedBytes(pushRegID, by string, ts uint64) []byte {
	return signed([]byte("DELETE "+regPath+pushRegID), []byte(by), u64(ts))
}

// PushBody is the signed JSON body of a POST /v1/push; a withdraw has no sealed member.
func PushBody(srv *identity.Server, r PushRequest) ([]byte, error) {
	sig, err := srv.SignPush(PushSignedBytes(r))
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		PushRegID string `json:"push_reg_id"`
		Kind      string `json:"kind"`
		Category  string `json:"category"`
		Collapse  string `json:"collapse"`
		TTL       uint64 `json:"ttl"`
		Sealed    []byte `json:"sealed,omitempty"`
		TS        uint64 `json:"ts"`
		Sig       []byte `json:"sig"`
	}{r.PushRegID, r.kind(), r.Category, r.Collapse, r.TTL, r.Sealed, r.TS, sig})
}

// DeleteBody is the server-signed JSON body of a DELETE /v1/registrations/{id}.
func DeleteBody(srv *identity.Server, pushRegID string, ts uint64) ([]byte, error) {
	sig, err := srv.SignPush(DeleteSignedBytes(pushRegID, "server", ts))
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		By  string `json:"by"`
		TS  uint64 `json:"ts"`
		Sig []byte `json:"sig"`
	}{"server", ts, sig})
}

// Seal encrypts plaintext to a device Noise public key: HPKE base mode, DHKEM(X25519,
// HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, info push/1, AAD server_id then the device
// key; the result is enc followed by the ciphertext and tag (PROTOCOL.md 11.2).
func Seal(serverID string, deviceNoisePublic, plaintext []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, errors.New("push: plaintext over 2,048 bytes")
	}
	pub, err := ecdh.X25519().NewPublicKey(deviceNoisePublic)
	if err != nil {
		return nil, errors.New("push: the device Noise key is not an X25519 public key")
	}
	pk, err := hpke.NewDHKEMPublicKey(pub)
	if err != nil {
		return nil, err
	}
	enc, s, err := hpke.NewSender(pk, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte(sealInfo))
	if err != nil {
		return nil, err
	}
	ct, err := s.Seal(append([]byte(serverID), deviceNoisePublic...), plaintext)
	if err != nil {
		return nil, err
	}
	return append(enc, ct...), nil
}

type payload struct {
	Title string            `json:"title"`
	Body  string            `json:"body"`
	IDs   map[string]string `json:"ids"`
}

// encode marshals p without HTML escaping, which only inflates the size. Strings and a
// string map always marshal, so there is no error.
func encode(p payload) []byte {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	_ = e.Encode(p)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// plaintext is the JSON {title, body, ids} of c, with body shortened at a UTF-8 boundary
// until it fits MaxPlaintext (PROTOCOL.md 11.2).
func plaintext(c Content) ([]byte, error) {
	p := payload{Title: c.Title, Body: c.Body, IDs: c.IDs}
	if p.IDs == nil {
		p.IDs = map[string]string{}
	}
	if b := encode(p); len(b) <= MaxPlaintext {
		return b, nil
	}
	p.Body = ""
	if len(encode(p)) > MaxPlaintext {
		return nil, errors.New("push: title and ids exceed 2,048 bytes")
	}
	var cuts []int // byte offset of every rune start: the prefixes that end at a boundary
	for i := range c.Body {
		cuts = append(cuts, i)
	}
	// The encoded size grows with the prefix; cuts[0] (empty) fits, the whole body does not.
	k := sort.Search(len(cuts), func(k int) bool {
		p.Body = c.Body[:cuts[k]]
		return len(encode(p)) > MaxPlaintext
	})
	p.Body = c.Body[:cuts[k-1]]
	return encode(p), nil
}
