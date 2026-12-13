package member

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/testkit"
)

type pairingVector struct {
	Name             string   `json:"name"`
	Scheme           string   `json:"scheme"`
	PairToken        string   `json:"pair_token"`
	NoisePublic      string   `json:"noise_public"`
	ServerSignPublic string   `json:"server_sign_public"`
	ServerName       string   `json:"server_name"`
	Relays           []string `json:"relays"`
	Direct           *string  `json:"direct"`
	URI              string   `json:"uri"`
}

func pairingVectors(t *testing.T) []pairingVector {
	t.Helper()
	var f struct {
		Vectors []pairingVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "pairing.json"), &f); err != nil {
		t.Fatalf("pairing.json: %v", err)
	}
	if len(f.Vectors) < 2 {
		t.Fatalf("pairing.json holds %d cases, want full and relay_only", len(f.Vectors))
	}
	return f.Vectors
}

// F-06 Behavior (PROTOCOL 2.5, S33b): PairingURI builds every committed pairing vector
// byte-exact, with the brand scheme in place of the placeholder.
func TestF06_B_pairingURIMatchesCommittedVectors(t *testing.T) {
	for _, v := range pairingVectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			noisePub, err1 := hex.DecodeString(v.NoisePublic)
			signPub, err2 := hex.DecodeString(v.ServerSignPublic)
			if err := errors.Join(err1, err2); err != nil {
				t.Fatalf("vector keys: %v", err)
			}
			direct := ""
			if v.Direct != nil {
				direct = *v.Direct
			}
			got, err := PairingURI(v.PairToken, noisePub, signPub, v.ServerName, v.Relays, direct)
			if err != nil {
				t.Fatalf("PairingURI: %v", err)
			}
			want := brand.URLScheme + strings.TrimPrefix(v.URI, v.Scheme)
			if !strings.HasPrefix(v.URI, v.Scheme+"://") {
				t.Fatalf("vector uri does not start with its scheme %q", v.Scheme)
			}
			if got != want {
				t.Errorf("PairingURI differs from the committed vector (lengths %d and %d)", len(got), len(want))
			}
		})
	}
}

// F-06 Behavior (PROTOCOL 2.5): a pairing string needs a relay or a direct endpoint and
// is at most 1,024 bytes; errors never quote the token.
func TestF06_B_pairingURIRefusesNoEndpointAndOverlong(t *testing.T) {
	v := pairingVectors(t)[0]
	noisePub, _ := hex.DecodeString(v.NoisePublic)
	signPub, _ := hex.DecodeString(v.ServerSignPublic)
	if _, err := PairingURI(v.PairToken, noisePub, signPub, "mac", nil, ""); !errors.Is(err, errNoEndpoint) {
		t.Errorf("no relay and no direct endpoint: %v, want errNoEndpoint", err)
	}
	if _, err := PairingURI(v.PairToken, noisePub, signPub, "mac", nil, "wss://direct.example.invalid"); err != nil {
		t.Errorf("direct endpoint only: %v, want a pairing string", err)
	}
	_, err := PairingURI(v.PairToken, noisePub, signPub, strings.Repeat("&", 400), []string{"wss://relay.example.invalid"}, "")
	if !errors.Is(err, errLongPairing) {
		t.Errorf("a 1,200-byte name: %v, want errLongPairing", err)
	}
	if err != nil && strings.Contains(err.Error(), v.PairToken) {
		t.Error("the overlong error quotes the pairing token")
	}
}

// PROTOCOL 2.5: escape keeps only RFC 3986 unreserved bytes and percent-encodes the rest
// byte by byte with uppercase hex; a space is %20, never +.
func TestF06_B_escapeUnreservedOnlyUppercaseHex(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"AZaz09-._~":      "AZaz09-._~",
		"Büro Mac & co+1": "B%C3%BCro%20Mac%20%26%20co%2B1",
		"wss://r.x:8443/": "wss%3A%2F%2Fr.x%3A8443%2F",
		"a=b?c#d%e":       "a%3Db%3Fc%23d%25e",
		"\x00\x7f\xff":    "%00%7F%FF",
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
}
