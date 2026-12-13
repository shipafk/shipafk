// Package pairing is the PROTOCOL 2.5 pairing string, its terminal QR code and the invite
// `<cli> pair` prints (F-06). The string carries the one-time pairing secret: it is shown
// to the user once and never logged or stored.
package pairing

import (
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"rsc.io/qr"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/member"
)

const (
	maxLen    = 1024 // PROTOCOL 2.5 QR size limit, inclusive
	keyLen    = 32
	keyB64Len = 43 // 32 bytes of unpadded base64url
	quiet     = 4  // QR quiet zone in modules on every side
)

var tokenPattern = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}\.[a-z2-7]{26}$`) // PROTOCOL 3.7

// Info is a parsed PROTOCOL 2.5 pairing string.
type Info struct {
	Token  string
	Noise  []byte
	Sign   []byte
	Name   string
	Relays []string
	Direct string
}

// URI builds the PROTOCOL 2.5 pairing string with the brand URL scheme. It is the one
// builder device.invite and member.invite use as well (member.PairingURI).
func URI(token string, noisePub, signPub []byte, name string, relays []string, direct string) (string, error) {
	return member.PairingURI(token, noisePub, signPub, name, relays, direct)
}

// Parse parses a PROTOCOL 2.5 pairing string with the brand URL scheme and rejects it
// exactly as section 2.5 lists. Errors never quote the string or any of its values.
func Parse(s string) (Info, error) {
	if len(s) > maxLen {
		return Info{}, errors.New("pairing: the string is longer than 1,024 bytes")
	}
	query, ok := strings.CutPrefix(s, brand.URLScheme+"://pair?")
	if !ok || strings.ContainsRune(query, '#') {
		return Info{}, errors.New("pairing: not a pairing string of this product")
	}
	var info Info
	seen := map[string]bool{}
	for part := range strings.SplitSeq(query, "&") {
		k, v, _ := strings.Cut(part, "=")
		var err error
		switch k {
		case "token", "name", "relay", "direct":
			v, err = url.PathUnescape(v)
		case "noise", "sign":
		default:
			continue // unknown parameters are additive
		}
		if err != nil {
			return Info{}, errors.New("pairing: parameter " + k + " is not percent-encoded")
		}
		if k != "relay" && seen[k] {
			return Info{}, errors.New("pairing: parameter " + k + " is repeated")
		}
		seen[k] = true
		switch k {
		case "token":
			info.Token = v
		case "noise":
			info.Noise, err = decodeKey(v)
		case "sign":
			info.Sign, err = decodeKey(v)
		case "name":
			info.Name = v
		case "relay":
			info.Relays = append(info.Relays, v)
		case "direct":
			info.Direct = v
		}
		if err != nil {
			return Info{}, errors.New("pairing: parameter " + k + " is not 32 bytes of unpadded base64url")
		}
	}
	for _, k := range []string{"token", "noise", "sign", "name"} {
		if !seen[k] {
			return Info{}, errors.New("pairing: parameter " + k + " is missing")
		}
	}
	if !tokenPattern.MatchString(info.Token) {
		return Info{}, errors.New("pairing: the token does not match the pair_token pattern")
	}
	if len(info.Relays) == 0 && info.Direct == "" {
		return Info{}, errors.New("pairing: the string names neither a relay nor a direct endpoint")
	}
	return info, nil
}

// decodeKey decodes a 32-byte key in unpadded base64url; the length check first also
// refuses the line breaks the decoder would skip.
func decodeKey(v string) ([]byte, error) {
	if len(v) != keyB64Len {
		return nil, errors.New("bad key length")
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(v)
	if err != nil || len(b) != keyLen {
		return nil, errors.New("bad key")
	}
	return b, nil
}

// QR renders s as a terminal QR code at level M with a 4-module quiet zone, two module
// rows per line in half-block characters. Light modules are the ink, so the code reads
// dark on light on the usual dark terminal background.
func QR(s string) (string, error) {
	code, err := qr.Encode(s, qr.M)
	if err != nil {
		return "", err
	}
	n := code.Size + 2*quiet
	// The padding row below an odd module count carries no ink.
	light := func(x, y int) bool { return y < n && !code.Black(x-quiet, y-quiet) }
	var b strings.Builder
	for y := 0; y < n; y += 2 {
		for x := range n {
			switch top, bottom := light(x, y), light(x, y+1); {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}
