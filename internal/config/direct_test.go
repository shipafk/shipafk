package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/config"
)

// writeConfig writes body as config.json in a fresh directory and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// D-54: the six direct-mode keys load and survive a Save.
func TestF04_A1_configDirectKeysLoadAndRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		body string
		want map[string]any
	}{
		{"acme domain", `{"direct_domain":"direct.example.invalid","acme_directory_url":"https://acme.example.invalid/directory"}`,
			map[string]any{"direct_domain": "direct.example.invalid", "acme_directory_url": "https://acme.example.invalid/directory"}},
		{"tls files", `{"tls_cert_file":"/srv/tls/cert.pem","tls_key_file":"/srv/tls/key.pem"}`,
			map[string]any{"tls_cert_file": "/srv/tls/cert.pem", "tls_key_file": "/srv/tls/key.pem"}},
		{"behind proxy with public domain", `{"behind_proxy":true,"behind_proxy_port":8443,"direct_domain":"direct.example.invalid"}`,
			map[string]any{"behind_proxy": true, "behind_proxy_port": float64(8443), "direct_domain": "direct.example.invalid"}},
		{"port bounds", `{"behind_proxy":true,"behind_proxy_port":65535}`,
			map[string]any{"behind_proxy": true, "behind_proxy_port": float64(65535)}},
		{"lowest port", `{"behind_proxy":true,"behind_proxy_port":1}`,
			map[string]any{"behind_proxy": true, "behind_proxy_port": float64(1)}},
		// D-57 (b): direct_domain names the public host of the pairing string in every
		// mode, so it may come with certificate files (no ACME then).
		{"domain with cert files", `{"direct_domain":"direct.example.invalid","tls_cert_file":"/c.pem","tls_key_file":"/k.pem"}`,
			map[string]any{"direct_domain": "direct.example.invalid", "tls_cert_file": "/c.pem", "tls_key_file": "/k.pem"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := config.Load(writeConfig(t, tc.body))
			if err != nil {
				t.Fatalf("Load(%s) = %v, want success", tc.body, err)
			}
			out := filepath.Join(t.TempDir(), "config.json")
			if err := config.Save(out, c); err != nil {
				t.Fatal(err)
			}
			m := rawKeys(t, out)
			for k, v := range tc.want {
				if m[k] != v {
					t.Errorf("saved %s = %v, want %v", k, m[k], v)
				}
			}
		})
	}
}

// D-54 and D-57: a bad type or a port outside 1..65535 is a config error, a certificate
// file without its key (or the reverse) is an error, and behind_proxy together with
// certificate files is an error (the proxy terminates TLS). The earlier "domain with
// certificate files" rejection was withdrawn by D-57 (b); that case moved to the accepted
// table above.
func TestF04_A1_configDirectKeysRejected(t *testing.T) {
	cases := []struct{ name, body string }{
		{"domain not a string", `{"direct_domain":1}`},
		{"cert file not a string", `{"tls_cert_file":true,"tls_key_file":"/k.pem"}`},
		{"key file not a string", `{"tls_cert_file":"/c.pem","tls_key_file":7}`},
		{"behind_proxy not a bool", `{"behind_proxy":"yes","behind_proxy_port":8443}`},
		{"port not an int", `{"behind_proxy":true,"behind_proxy_port":"8443"}`},
		{"port fractional", `{"behind_proxy":true,"behind_proxy_port":8443.5}`},
		{"acme url not a string", `{"acme_directory_url":3}`},
		{"port above range", `{"behind_proxy":true,"behind_proxy_port":65536}`},
		{"port negative", `{"behind_proxy":true,"behind_proxy_port":-1}`},
		{"cert without key", `{"tls_cert_file":"/c.pem"}`},
		{"domain with cert only", `{"direct_domain":"direct.example.invalid","tls_cert_file":"/c.pem"}`},
		{"key without cert", `{"tls_key_file":"/k.pem"}`},
		{"port zero", `{"behind_proxy":true,"behind_proxy_port":0}`},
		{"behind proxy with cert files", `{"behind_proxy":true,"tls_cert_file":"/c.pem","tls_key_file":"/k.pem"}`},
		{"behind proxy with cert files and domain", `{"behind_proxy":true,"direct_domain":"direct.example.invalid","tls_cert_file":"/c.pem","tls_key_file":"/k.pem"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.Load(writeConfig(t, tc.body)); err == nil {
				t.Errorf("Load(%s) succeeded, want a config error", tc.body)
			}
		})
	}
}

// D-57 (a): behind_proxy without behind_proxy_port uses the built-in default 8443; a
// config.json value overrides it.
func TestF04_A1_configBehindProxyPortDefaults8443(t *testing.T) {
	for body, want := range map[string]float64{
		`{"behind_proxy":true}`:                          8443,
		`{"behind_proxy":true,"behind_proxy_port":9443}`: 9443,
	} {
		c, err := config.Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("Load(%s) = %v, want success", body, err)
		}
		out := filepath.Join(t.TempDir(), "config.json")
		if err := config.Save(out, c); err != nil {
			t.Fatal(err)
		}
		if got := rawKeys(t, out)["behind_proxy_port"]; got != want {
			t.Errorf("Load(%s) then Save: behind_proxy_port = %v, want %v", body, got, want)
		}
	}
}
