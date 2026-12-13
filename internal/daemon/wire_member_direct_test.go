package daemon_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/pairing"
)

// S51 (F-04 Behavior "The pairing string carries the direct URL"; PROTOCOL 2.5; D-57 (b)):
// the direct= member of device.invite's invite_uri is wss://<direct_domain> in every
// mode; without direct_domain there is no direct= (relay only). The 1,024-byte limit
// still applies. config.json is read at call time, so each case rewrites it.
func TestF04_A1_inviteUriCarriesDirectUrlFromDirectDomain(t *testing.T) {
	r, _ := startMembers(t)
	o := r.owner(t)
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for _, f := range []string{cert, key} {
		if err := os.WriteFile(f, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const domain = "direct.example.invalid"
	const want = "wss://" + domain
	cases := []struct {
		name   string
		cfg    map[string]any
		direct string
		relay  bool
	}{
		{"domain alone (ACME)", map[string]any{"direct_domain": domain}, want, true},
		{"domain with certificate files", map[string]any{"direct_domain": domain, "tls_cert_file": cert, "tls_key_file": key}, want, true},
		{"behind proxy with domain", map[string]any{"behind_proxy": true, "behind_proxy_port": 9443, "direct_domain": domain}, want, true},
		{"domain and no relay", map[string]any{"direct_domain": domain, "relay_url": ""}, want, false},
		{"certificate files without domain", map[string]any{"tls_cert_file": cert, "tls_key_file": key}, "", true},
		{"behind proxy without domain", map[string]any{"behind_proxy": true}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(r.l.Config, b, 0o600); err != nil {
				t.Fatal(err)
			}
			var out struct {
				InviteURI string `json:"invite_uri"`
			}
			if err := json.Unmarshal(mustCall(t, o.c(), "device.invite", map[string]any{}), &out); err != nil {
				t.Fatal(err)
			}
			r.secrets.Add(t, "invite uri", out.InviteURI)
			if n := len(out.InviteURI); n > 1024 {
				t.Errorf("invite_uri is %d bytes, want at most 1,024 (PAIR-URI)", n)
			}
			info, err := pairing.Parse(out.InviteURI)
			if err != nil {
				t.Fatalf("invite_uri does not parse with pairing.Parse: %v", err)
			}
			r.secrets.Add(t, "pair token", info.Token)
			if info.Direct != tc.direct {
				t.Errorf("direct = %q, want %q", info.Direct, tc.direct)
			}
			if got := len(info.Relays) > 0; got != tc.relay {
				t.Errorf("relay present = %v, want %v", got, tc.relay)
			}
		})
	}
}
