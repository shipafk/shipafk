package install_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/install"
)

// S51b (F-04, D-60): giving any of --direct-domain, --tls-cert, --tls-key, --behind-proxy or
// --behind-proxy-port REPLACES the whole direct configuration with exactly what was given
// (what is not given is cleared; behind_proxy_port falls back to its default 8443). Install
// with no direct flag keeps the direct settings and every other key. acme_directory_url is a
// test-only key no flag sets, so it is never touched. Every test starts from a config.json
// written by a previous install.
//
// Lone-port rule (chosen here, the simplest consistent one): a --behind-proxy-port given
// with no other direct flag changes only behind_proxy_port and keeps every other direct key,
// in every mode; the port is inert unless behind_proxy is true.

const (
	swDomain  = "direct.example.invalid"
	swDomain2 = "other.example.invalid"
)

// directKeys is the direct configuration as the daemon would load it.
type directKeys struct {
	Domain, Cert, Key string
	Proxy             bool
	Port              int
}

func loadedConfig(t *testing.T, r *rig) config.Config {
	t.Helper()
	c, err := config.Load(r.layout.Config)
	if err != nil {
		t.Fatalf("config.json is not a valid settings file: %v", err)
	}
	return c
}

func directOf(t *testing.T, r *rig) directKeys {
	t.Helper()
	c := loadedConfig(t, r)
	return directKeys{c.DirectDomain, c.TLSCertFile, c.TLSKeyFile, c.BehindProxy, c.BehindProxyPort}
}

func wantDirect(t *testing.T, r *rig, want directKeys) {
	t.Helper()
	if got := directOf(t, r); got != want {
		t.Errorf("direct settings after install = %+v, want %+v", got, want)
	}
}

// switchOver installs from, then to, over the same machine, and returns the rig.
func switchOver(t *testing.T, from, to func(cert, key string) install.Options) (*rig, string, string) {
	t.Helper()
	r := newRig(t)
	cert, key := certFiles(t, r)
	r.mustInstall(from(cert, key))
	r.mustInstall(to(cert, key))
	return r, cert, key
}

func acmeFlags(domain string) func(_, _ string) install.Options {
	return func(_, _ string) install.Options { return install.Options{DirectDomain: domain} }
}

func proxyFlags(port int, domain string) func(_, _ string) install.Options {
	return func(_, _ string) install.Options {
		return install.Options{BehindProxy: true, BehindProxyPort: port, DirectDomain: domain}
	}
}

func certFlags(domain string) func(c, k string) install.Options {
	return func(c, k string) install.Options { return install.Options{TLSCert: c, TLSKey: k, DirectDomain: domain} }
}

func TestF04_A1_switchAcmeToProxy(t *testing.T) {
	r, _, _ := switchOver(t, acmeFlags(swDomain), proxyFlags(0, ""))
	wantDirect(t, r, directKeys{Proxy: true, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchAcmeToCertificateFiles(t *testing.T) {
	r, cert, key := switchOver(t, acmeFlags(swDomain), certFlags(""))
	wantDirect(t, r, directKeys{Cert: cert, Key: key, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchProxyToAcme(t *testing.T) {
	r, _, _ := switchOver(t, proxyFlags(9443, swDomain2), acmeFlags(swDomain))
	wantDirect(t, r, directKeys{Domain: swDomain, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchCertificateFilesToAcme(t *testing.T) {
	r, _, _ := switchOver(t, certFlags(swDomain2), acmeFlags(swDomain))
	wantDirect(t, r, directKeys{Domain: swDomain, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchProxyToCertificateFiles(t *testing.T) {
	r, cert, key := switchOver(t, proxyFlags(9443, swDomain), certFlags(""))
	wantDirect(t, r, directKeys{Cert: cert, Key: key, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchCertificateFilesToProxy(t *testing.T) {
	r, _, _ := switchOver(t, certFlags(swDomain), proxyFlags(0, ""))
	wantDirect(t, r, directKeys{Proxy: true, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_switchDomainOnlyStaysAcme(t *testing.T) {
	r, _, _ := switchOver(t, acmeFlags(swDomain), acmeFlags(swDomain2))
	wantDirect(t, r, directKeys{Domain: swDomain2, Port: config.DefaultBehindProxyPort})
}

// D-60: with --direct-domain next to the mode flags, the domain is only the public URL host.
func TestF04_A1_switchWithDomainKeepsDomainAsPublicHost(t *testing.T) {
	t.Run("proxy with domain over certificate files", func(t *testing.T) {
		r, _, _ := switchOver(t, certFlags(""), proxyFlags(0, swDomain))
		wantDirect(t, r, directKeys{Domain: swDomain, Proxy: true, Port: config.DefaultBehindProxyPort})
	})
	t.Run("certificate files with domain over proxy", func(t *testing.T) {
		r, cert, key := switchOver(t, proxyFlags(9443, swDomain2), certFlags(swDomain))
		wantDirect(t, r, directKeys{Domain: swDomain, Cert: cert, Key: key, Port: config.DefaultBehindProxyPort})
	})
	t.Run("proxy with domain and port over ACME", func(t *testing.T) {
		r, _, _ := switchOver(t, acmeFlags(swDomain2), proxyFlags(9555, swDomain))
		wantDirect(t, r, directKeys{Domain: swDomain, Proxy: true, Port: 9555})
	})
}

// D-60 literal: --behind-proxy alone is "proxy mode with the default port 8443 and no domain",
// even over a proxy config that had another port and a domain.
func TestF04_A1_switchBareProxyOverProxyResetsPortAndClearsDomain(t *testing.T) {
	r, _, _ := switchOver(t, proxyFlags(9443, swDomain), proxyFlags(0, ""))
	wantDirect(t, r, directKeys{Proxy: true, Port: config.DefaultBehindProxyPort})
}

func TestF04_A1_noDirectFlagKeepsProxySettings(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{BehindProxy: true, BehindProxyPort: 9443, DirectDomain: swDomain})
	before := loadedConfig(t, r)
	other := t.TempDir()
	r.mustInstall(install.Options{WorkspaceRoot: other, Relay: "wss://relay.example.invalid"})
	wantDirect(t, r, directKeys{Domain: swDomain, Proxy: true, Port: 9443})
	got := loadedConfig(t, r)
	if got.WorkspaceRoot != other || !slices.Equal(got.Relays(), []string{"wss://relay.example.invalid"}) {
		t.Errorf("non-direct flags were not applied: workspace_root %q relay_url %q", got.WorkspaceRoot, got.Relays())
	}
	if got.UpdateCheck != before.UpdateCheck || got.Hosted != before.Hosted {
		t.Errorf("update_check/hosted changed by a reinstall without them: %+v -> %+v", before, got)
	}
}

func TestF04_A1_noDirectFlagKeepsCertificateSettings(t *testing.T) {
	r := newRig(t)
	cert, key := certFiles(t, r)
	r.mustInstall(install.Options{TLSCert: cert, TLSKey: key, DirectDomain: swDomain})
	r.mustInstall(install.Options{WorkspaceRoot: t.TempDir()})
	wantDirect(t, r, directKeys{Domain: swDomain, Cert: cert, Key: key, Port: config.DefaultBehindProxyPort})
	r.mustInstall(install.Options{})
	wantDirect(t, r, directKeys{Domain: swDomain, Cert: cert, Key: key, Port: config.DefaultBehindProxyPort})
}

// D-60: acme_directory_url is test-only and no install flag sets it; a mode switch and a
// reinstall without direct flags both leave it as it is.
func TestF04_A1_acmeDirectoryURLIsNeverTouchedByInstall(t *testing.T) {
	const ca = "https://ca.example.invalid/directory"
	r := newRig(t)
	cert, key := certFiles(t, r)
	r.mustInstall(install.Options{DirectDomain: swDomain})
	c := loadedConfig(t, r)
	c.ACMEDirectoryURL = ca
	if err := config.Save(r.layout.Config, c); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]install.Options{
		"to proxy":             {BehindProxy: true},
		"to certificate files": {TLSCert: cert, TLSKey: key},
		"to ACME":              {DirectDomain: swDomain2},
		"no direct flag":       {},
	} {
		r.mustInstall(opts)
		if got := loadedConfig(t, r).ACMEDirectoryURL; got != ca {
			t.Fatalf("acme_directory_url after %s = %q, want %q kept", name, got, ca)
		}
	}
}

// A flag combination the config refuses stays refused, with the same message, and nothing
// is written or registered; the earlier install's files stay byte for byte as they were.
func TestF04_A1_refusedCombinationWritesNothing(t *testing.T) {
	cases := []struct {
		name string
		opts func(cert, key string) install.Options
		want string
	}{
		{"proxy with certificate files", func(c, k string) install.Options {
			return install.Options{BehindProxy: true, TLSCert: c, TLSKey: k}
		}, "cannot be combined"},
		{"certificate without key", func(c, _ string) install.Options { return install.Options{DirectDomain: swDomain2, TLSCert: c} }, "come as a pair"},
		{"key without certificate", func(_, k string) install.Options { return install.Options{BehindProxy: true, TLSKey: k} }, "come as a pair"},
		{"port above range", func(_, _ string) install.Options {
			return install.Options{BehindProxy: true, BehindProxyPort: 70000}
		}, "outside 1..65535"},
		{"port negative alone", func(_, _ string) install.Options { return install.Options{BehindProxyPort: -5} }, "outside 1..65535"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			cert, key := certFiles(t, r)
			r.mustInstall(install.Options{BehindProxy: true, BehindProxyPort: 9443, DirectDomain: swDomain})
			beforeConfig := readFile(t, r.layout.Config)
			beforeHome := snapshot(t, r.home)
			err := r.run(c.opts(cert, key))
			if err == nil {
				t.Fatal("install succeeded, want a refusal")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("refusal = %q, want it to hold %q", err, c.want)
			}
			r.secrets.AssertAbsent(t, "install error", []byte(err.Error()))
			if got := readFile(t, r.layout.Config); got != beforeConfig {
				t.Errorf("config.json changed by a refused install:\n%s\nwas:\n%s", got, beforeConfig)
			}
			if !equalSnap(beforeHome, snapshot(t, r.home)) {
				t.Error("a refused install changed files under HOME")
			}
		})
	}
}

// The file install writes after a switch is a JSON object of known keys only, loads
// strictly through config.Load, and never holds a certificate or key body.
func TestF04_A1_writtenConfigIsValidJSONWithKnownKeysOnly(t *testing.T) {
	known := map[string]bool{
		"workspace_root": true, "relay_url": true, "update_check": true, "hosted": true,
		"direct_domain": true, "tls_cert_file": true, "tls_key_file": true,
		"behind_proxy": true, "behind_proxy_port": true, "acme_directory_url": true,
	}
	for name, to := range map[string]func(c, k string) install.Options{
		"acme":              acmeFlags(swDomain),
		"proxy":             proxyFlags(9443, swDomain),
		"certificate files": certFlags(swDomain),
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := switchOver(t, certFlags(swDomain2), to)
			for k := range configKeys(t, r) {
				if !known[k] {
					t.Errorf("config.json holds the unknown key %q", k)
				}
			}
			loadedConfig(t, r)
			r.secrets.AssertAbsent(t, "config.json", []byte(readFile(t, r.layout.Config)))
			r.secrets.AssertAbsent(t, "install output", r.out.Bytes())
		})
	}
}

// Lone-port rule: --behind-proxy-port with no other direct flag changes only the port.
func TestF04_A1_loneBehindProxyPortOverProxyChangesOnlyThePort(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{BehindProxy: true, BehindProxyPort: 9443, DirectDomain: swDomain})
	r.mustInstall(install.Options{BehindProxyPort: 9555})
	wantDirect(t, r, directKeys{Domain: swDomain, Proxy: true, Port: 9555})
}

func TestF04_A1_loneBehindProxyPortKeepsEveryOtherDirectKeyInAnyMode(t *testing.T) {
	t.Run("ACME", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{DirectDomain: swDomain})
		r.mustInstall(install.Options{BehindProxyPort: 9555})
		wantDirect(t, r, directKeys{Domain: swDomain, Port: 9555})
	})
	t.Run("certificate files", func(t *testing.T) {
		r := newRig(t)
		cert, key := certFiles(t, r)
		r.mustInstall(install.Options{TLSCert: cert, TLSKey: key, DirectDomain: swDomain})
		r.mustInstall(install.Options{BehindProxyPort: 9555})
		wantDirect(t, r, directKeys{Domain: swDomain, Cert: cert, Key: key, Port: 9555})
	})
}
