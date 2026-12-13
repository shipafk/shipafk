package install_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/install"
)

// S51 (F-04, D-54, D-57): install --direct-domain, --tls-cert/--tls-key, --behind-proxy
// and --behind-proxy-port stop being refused and write the config.json keys
// direct_domain, tls_cert_file, tls_key_file, behind_proxy and behind_proxy_port.

// certFiles writes a run-time self-signed certificate and its key into a fresh directory
// and returns both absolute paths; the key PEM is registered as a secret of r.
func certFiles(t *testing.T, r *rig) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "direct.example.invalid"},
		DNSNames: []string{"direct.example.invalid"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
	r.secrets.Add(t, "tls key", string(keyPEM))
	dir := t.TempDir()
	cert, kf := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kf, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return cert, kf
}

// configKeys is config.json as raw JSON.
func configKeys(t *testing.T, r *rig) map[string]any {
	t.Helper()
	b, err := os.ReadFile(r.layout.Config)
	if err != nil {
		t.Fatalf("config.json: %v", err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("config.json is not a JSON object: %v", err)
	}
	return m
}

func wantKeys(t *testing.T, got map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("config.json %s = %v, want %v", k, got[k], v)
		}
	}
}

func TestF04_A1_installDirectFlagsWriteConfigKeys(t *testing.T) {
	t.Run("direct domain alone (ACME)", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{DirectDomain: "direct.example.invalid"})
		wantKeys(t, configKeys(t, r), map[string]any{"direct_domain": "direct.example.invalid"})
	})
	t.Run("certificate files", func(t *testing.T) {
		r := newRig(t)
		cert, key := certFiles(t, r)
		r.mustInstall(install.Options{TLSCert: cert, TLSKey: key})
		wantKeys(t, configKeys(t, r), map[string]any{"tls_cert_file": cert, "tls_key_file": key})
		r.secrets.AssertAbsent(t, "install output", r.out.Bytes())
		b, _ := os.ReadFile(r.layout.Config)
		r.secrets.AssertAbsent(t, "config.json", b)
	})
	t.Run("domain with certificate files (D-57: domain names the public host only)", func(t *testing.T) {
		r := newRig(t)
		cert, key := certFiles(t, r)
		r.mustInstall(install.Options{DirectDomain: "direct.example.invalid", TLSCert: cert, TLSKey: key})
		wantKeys(t, configKeys(t, r), map[string]any{"direct_domain": "direct.example.invalid", "tls_cert_file": cert, "tls_key_file": key})
	})
	t.Run("behind proxy with domain and port", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{BehindProxy: true, BehindProxyPort: 9443, DirectDomain: "direct.example.invalid"})
		wantKeys(t, configKeys(t, r), map[string]any{"behind_proxy": true, "behind_proxy_port": float64(9443), "direct_domain": "direct.example.invalid"})
	})
	t.Run("reinstall without direct flags keeps them", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{BehindProxy: true, BehindProxyPort: 9443, DirectDomain: "direct.example.invalid"})
		r.mustInstall(install.Options{})
		wantKeys(t, configKeys(t, r), map[string]any{"behind_proxy": true, "behind_proxy_port": float64(9443), "direct_domain": "direct.example.invalid"})
	})
}

// D-57 (a): bare --behind-proxy writes the built-in default port 8443.
func TestF04_A1_installBehindProxyAloneWritesPort8443(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{BehindProxy: true})
	wantKeys(t, configKeys(t, r), map[string]any{"behind_proxy": true, "behind_proxy_port": float64(8443)})
}

// D-57: a port outside 1..65535 and behind_proxy with certificate files are config errors;
// install refuses them before anything is written.
func TestF04_A1_installRefusesBadProxyPortAndProxyWithCertFiles(t *testing.T) {
	cases := map[string]func(cert, key string) install.Options{
		"port above range":        func(_, _ string) install.Options { return install.Options{BehindProxy: true, BehindProxyPort: 65536} },
		"port negative":           func(_, _ string) install.Options { return install.Options{BehindProxy: true, BehindProxyPort: -1} },
		"proxy with certificates": func(c, k string) install.Options { return install.Options{BehindProxy: true, TLSCert: c, TLSKey: k} },
		"certificate without key": func(c, _ string) install.Options { return install.Options{TLSCert: c} },
		"key without certificate": func(_, k string) install.Options { return install.Options{TLSKey: k} },
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			cert, key := certFiles(t, r)
			err := r.run(opts(cert, key))
			if err == nil {
				t.Fatal("install succeeded, want a config error")
			}
			r.secrets.AssertAbsent(t, "install error", []byte(err.Error()))
			if exists(r.layout.Config) {
				t.Error("config.json was written by a refused install")
			}
			if _, ok := r.svc.Spec(r.serviceName()); ok {
				t.Error("the service was registered by a refused install")
			}
		})
	}
}
