//go:build unix

package install_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/install"
)

// S51b (D-60): the config.json a mode switch rewrites keeps mode 0600.
func TestF04_A1_switchedConfigIsOwnerOnly(t *testing.T) {
	r, _, _ := switchOver(t, acmeFlags(swDomain), proxyFlags(9443, swDomain))
	m, err := statMode(r.layout.Config)
	if err != nil || m != 0o600 {
		t.Errorf("config.json mode = %v (%v), want 0600", m, err)
	}
	r.mustInstall(install.Options{BehindProxyPort: 9555})
	if m, err := statMode(r.layout.Config); err != nil || m != 0o600 {
		t.Errorf("config.json mode after a lone port change = %v (%v), want 0600", m, err)
	}
}
