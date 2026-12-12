package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// relayVec is the relay.json case (section 8).
type relayVec struct {
	Name             string `json:"name"`
	ServerSignPublic string `json:"server_sign_public"`
	ServerID         string `json:"server_id"`
	Nonce            string `json:"nonce"`
	Signed           string `json:"signed"`
	Sig              string `json:"sig"`
}

// relayVector builds the section 10.1 signed bytes for case relay_auth.
func relayVector() relayVec {
	server := ed25519.NewKeyFromSeed(label("relay_auth", "server_sign"))
	pub := server.Public().(ed25519.PublicKey)
	nonce := label("relay_auth", "nonce")
	signed := slices.Concat([]byte("relay/1"), []byte{0}, nonce)
	return relayVec{"relay_auth", hexOf(pub), serverIDOf(pub), hexOf(nonce), hexOf(signed), hexOf(ed25519.Sign(server, signed))}
}

// pairVec is a pairing.json case (section 8).
type pairVec struct {
	Name             string   `json:"name"`
	Scheme           string   `json:"scheme"`
	PairToken        string   `json:"pair_token"`
	NoisePublic      string   `json:"noise_public"`
	ServerSignPublic string   `json:"server_sign_public"`
	ServerID         string   `json:"server_id"`
	Fingerprint      string   `json:"fingerprint"`
	ServerName       string   `json:"server_name"`
	Relays           []string `json:"relays"`
	Direct           *string  `json:"direct"`
	URI              string   `json:"uri"`
}

const (
	pairScheme = "example" // placeholder; the real scheme is brand.URLScheme (section 2.5)
	pairMax    = 1024      // section 2.5 size limit in bytes
)

// The section 8 pairing cases, in file order; direct "" means null.
var pairCases = []struct {
	name, serverName string
	relays           []string
	direct           string
}{
	{"full", "Büro Mac & co+1",
		[]string{"wss://relay-1.example.invalid", "wss://relay-2.example.invalid"},
		"wss://direct.example.invalid:8443"},
	{"relay_only", "mac", []string{"wss://relay.example.invalid"}, ""},
}

// pct is section 2.5 percent-encoding: every byte outside A-Z a-z 0-9 - . _ ~
// as %XX with uppercase hex. QueryEscape does exactly that except that it
// writes a space as '+', and it escapes every literal '+', so each '+' left
// in its output is a space.
func pct(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// pairingVectors builds the section 2.5 pairing strings.
func pairingVectors() ([]pairVec, error) {
	var out []pairVec
	for _, c := range pairCases {
		noiseKey, err := x25519Key(c.name, "noise")
		if err != nil {
			return nil, err
		}
		signPub := ed25519.NewKeyFromSeed(label(c.name, "server_sign")).Public().(ed25519.PublicKey)
		token := idInvite + "." + base32Lower(label(c.name, "pair_secret")[:16])
		q := []string{"token=" + pct(token), "noise=" + b64url(noiseKey.Public), "sign=" + b64url(signPub), "name=" + pct(c.serverName)}
		for _, r := range c.relays {
			q = append(q, "relay="+pct(r))
		}
		var direct *string
		if c.direct != "" {
			direct = &c.direct
			q = append(q, "direct="+pct(c.direct))
		}
		uri := pairScheme + "://pair?" + strings.Join(q, "&")
		if len(uri) > pairMax {
			return nil, fmt.Errorf("pairing case %s: %d bytes, over the %d-byte limit", c.name, len(uri), pairMax)
		}
		id := serverIDOf(signPub)
		out = append(out, pairVec{c.name, pairScheme, token, hexOf(noiseKey.Public), hexOf(signPub), id, id[:8],
			c.serverName, c.relays, direct, uri})
	}
	return out, nil
}
