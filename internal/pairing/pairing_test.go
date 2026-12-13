package pairing_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/pairing"
)

// S37 (F-06 AC1, CLI half): the PROTOCOL 2.5 pairing string. The committed S09 vectors
// (protocol/vectors/pairing.json, placeholder scheme `example`) are the oracle for the
// production builder and parser; the real scheme is brand.URLScheme.

type pairingVector struct {
	Name        string   `json:"name"`
	Scheme      string   `json:"scheme"`
	PairToken   string   `json:"pair_token"`
	NoisePublic string   `json:"noise_public"`
	SignPublic  string   `json:"server_sign_public"`
	ServerID    string   `json:"server_id"`
	Fingerprint string   `json:"fingerprint"`
	ServerName  string   `json:"server_name"`
	Relays      []string `json:"relays"`
	Direct      *string  `json:"direct"`
	URI         string   `json:"uri"`
}

func (v pairingVector) noise(t *testing.T) []byte { return mustHex(t, v.NoisePublic) }
func (v pairingVector) sign(t *testing.T) []byte  { return mustHex(t, v.SignPublic) }
func (v pairingVector) direct() string {
	if v.Direct == nil {
		return ""
	}
	return *v.Direct
}

// branded is the vector string with the brand scheme in place of the placeholder.
func (v pairingVector) branded(t *testing.T) string {
	t.Helper()
	rest, ok := strings.CutPrefix(v.URI, v.Scheme+"://")
	if !ok {
		t.Fatalf("vector %s: uri does not start with its scheme", v.Name)
	}
	return brand.URLScheme + "://" + rest
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadVectors(t *testing.T) []pairingVector {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "protocol", "vectors", "pairing.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []pairingVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) < 2 {
		t.Fatalf("pairing.json has %d vectors, want the full and relay_only cases", len(f.Vectors))
	}
	return f.Vectors
}

func TestF06_A1_builderReproducesPairingVectorsByteExact(t *testing.T) {
	for _, v := range loadVectors(t) {
		got, err := pairing.URI(v.PairToken, v.noise(t), v.sign(t), v.ServerName, v.Relays, v.direct())
		if err != nil {
			t.Fatalf("vector %s: URI: %v", v.Name, err)
		}
		if want := v.branded(t); got != want {
			t.Errorf("vector %s: built\n%s\nwant\n%s", v.Name, got, want)
		}
		if id := identity.ServerID(ed25519.PublicKey(v.sign(t))); id != v.ServerID || identity.Fingerprint(id) != v.Fingerprint {
			t.Errorf("vector %s: server id %s fingerprint %s, want %s %s", v.Name, id, identity.Fingerprint(id), v.ServerID, v.Fingerprint)
		}
	}
}

func TestF06_A1_parserReadsPairingVectorsBackToTheirMembers(t *testing.T) {
	for _, v := range loadVectors(t) {
		info, err := pairing.Parse(v.branded(t))
		if err != nil {
			t.Fatalf("vector %s: Parse: %v", v.Name, err)
		}
		if info.Token != v.PairToken || string(info.Noise) != string(v.noise(t)) || string(info.Sign) != string(v.sign(t)) ||
			info.Name != v.ServerName || !slices.Equal(info.Relays, v.Relays) || info.Direct != v.direct() {
			t.Errorf("vector %s: parsed token=%q name=%q relays=%q direct=%q (keys equal: %v %v), want the vector members",
				v.Name, info.Token, info.Name, info.Relays, info.Direct,
				string(info.Noise) == string(v.noise(t)), string(info.Sign) == string(v.sign(t)))
		}
	}
}

func TestF06_A1_builderRefusesStringsOver1024BytesAndNoEndpoint(t *testing.T) {
	v := loadVectors(t)[1]
	n, s := v.noise(t), v.sign(t)
	exact := exactLength(t, 1024)
	if len(exact) != 1024 {
		t.Fatalf("built %d bytes, want exactly 1024 (the limit is inclusive)", len(exact))
	}
	short, err := pairing.URI(v.PairToken, n, s, "a", v.Relays, "")
	if err != nil {
		t.Fatal(err)
	}
	over := strings.Repeat("a", 1024-len(short)+2)
	if got, err := pairing.URI(v.PairToken, n, s, over, v.Relays, ""); err == nil {
		t.Errorf("a %d-byte pairing string was built, want an error (PROTOCOL 2.5: at most 1,024 bytes)", len(got))
	}
	if _, err := pairing.URI(v.PairToken, n, s, "mac", nil, ""); err == nil {
		t.Error("a pairing string with neither relay nor direct was built, want an error")
	}
}

// exactLength builds a valid relay_only pairing string of exactly size bytes by padding
// the server name.
func exactLength(t *testing.T, size int) string {
	t.Helper()
	v := loadVectors(t)[1]
	short, err := pairing.URI(v.PairToken, v.noise(t), v.sign(t), "a", v.Relays, "")
	if err != nil {
		t.Fatalf("URI: %v", err)
	}
	s, err := pairing.URI(v.PairToken, v.noise(t), v.sign(t), strings.Repeat("a", size-len(short)+1), v.Relays, "")
	if err != nil {
		t.Fatalf("URI of %d bytes: %v", size, err)
	}
	return s
}

func TestF06_A1_parserRejectsMalformedPairingStrings(t *testing.T) {
	v := loadVectors(t)[1]
	b64 := base64.RawURLEncoding.EncodeToString
	tok, noise, sign := v.PairToken, b64(v.noise(t)), b64(v.sign(t))
	relay := "&relay=" + strings.NewReplacer(":", "%3A", "/", "%2F").Replace(v.Relays[0])
	head := brand.URLScheme + "://pair?"
	base := head + "token=" + tok + "&noise=" + noise + "&sign=" + sign + "&name=mac" + relay
	if _, err := pairing.Parse(base); err != nil {
		t.Fatalf("the well-formed control string is rejected: %v", err)
	}
	if info, err := pairing.Parse(base + "&future=1"); err != nil || info.Token != tok {
		t.Errorf("an unknown parameter must be ignored (additive): err %v", err)
	}
	cases := map[string]string{
		"other scheme":      "x" + brand.URLScheme + "://pair?" + strings.TrimPrefix(base, head),
		"other host":        brand.URLScheme + "://pairs?" + strings.TrimPrefix(base, head),
		"path":              brand.URLScheme + "://pair/x?" + strings.TrimPrefix(base, head),
		"port":              brand.URLScheme + "://pair:80?" + strings.TrimPrefix(base, head),
		"user":              brand.URLScheme + "://u@pair?" + strings.TrimPrefix(base, head),
		"fragment":          base + "#f",
		"no token":          head + "noise=" + noise + "&sign=" + sign + "&name=mac" + relay,
		"no noise":          head + "token=" + tok + "&sign=" + sign + "&name=mac" + relay,
		"no sign":           head + "token=" + tok + "&noise=" + noise + "&name=mac" + relay,
		"no name":           head + "token=" + tok + "&noise=" + noise + "&sign=" + sign + relay,
		"repeated token":    base + "&token=" + tok,
		"repeated noise":    base + "&noise=" + noise,
		"repeated sign":     base + "&sign=" + sign,
		"repeated name":     base + "&name=mac",
		"repeated direct":   base + "&direct=wss%3A%2F%2Fa.example.invalid&direct=wss%3A%2F%2Fb.example.invalid",
		"no endpoint":       head + "token=" + tok + "&noise=" + noise + "&sign=" + sign + "&name=mac",
		"token pattern":     strings.Replace(base, "token="+tok, "token=abc", 1),
		"noise 31 bytes":    strings.Replace(base, "noise="+noise, "noise="+b64(v.noise(t)[:31]), 1),
		"noise padded":      strings.Replace(base, "noise="+noise, "noise="+base64.URLEncoding.EncodeToString(v.noise(t)), 1),
		"sign 33 bytes":     strings.Replace(base, "sign="+sign, "sign="+b64(append(v.sign(t), 0)), 1),
		"over 1,024 bytes":  base + "&future=" + strings.Repeat("a", 1024),
		"empty":             "",
		"not a pairing uri": "https://pair?token=" + tok,
	}
	for name, s := range cases {
		if _, err := pairing.Parse(s); err == nil {
			t.Errorf("%s: Parse accepted %q, want an error (PROTOCOL 2.5)", name, s)
		}
	}
}

func TestF06_A1_parseRoundTripsAnExact1024ByteString(t *testing.T) {
	s := exactLength(t, 1024)
	info, err := pairing.Parse(s)
	if err != nil {
		t.Fatalf("Parse of a 1,024-byte string: %v", err)
	}
	again, err := pairing.URI(info.Token, info.Noise, info.Sign, info.Name, info.Relays, info.Direct)
	if err != nil || again != s {
		t.Errorf("rebuilding the parsed 1,024-byte string gave %d bytes (err %v), want the same string", len(again), err)
	}
}
