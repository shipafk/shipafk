package direct

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
)

// certFiles serves the certificate of tls_cert_file and tls_key_file and re-reads them when
// they changed, checked at most once per ReloadInterval. A failed reload keeps the current
// certificate and is logged once until a reload succeeds. Key bytes never leave crypto/tls.
type certFiles struct {
	certPath, keyPath string
	clk               clock.Clock
	log               *slog.Logger

	mu      sync.Mutex
	cert    *tls.Certificate
	loaded  [2]stamp // of the files behind cert
	checked time.Time
	failing bool
}

type stamp struct {
	mod  time.Time
	size int64
}

func loadCertFiles(certPath, keyPath string, clk clock.Clock, log *slog.Logger) (*certFiles, error) {
	c := &certFiles{certPath: certPath, keyPath: keyPath, clk: clk, log: log, checked: clk.Now()}
	st, err := c.stamps()
	if err == nil {
		err = c.load(st)
	}
	if err != nil {
		return nil, fmt.Errorf("direct: load the certificate files: %w", err)
	}
	return c, nil
}

func (c *certFiles) stamps() ([2]stamp, error) {
	var st [2]stamp
	for i, p := range []string{c.certPath, c.keyPath} {
		fi, err := os.Stat(p)
		if err != nil {
			return st, err
		}
		st[i] = stamp{fi.ModTime(), fi.Size()}
	}
	return st, nil
}

func (c *certFiles) load(st [2]stamp) error {
	cert, err := tls.LoadX509KeyPair(c.certPath, c.keyPath)
	if err != nil {
		return err
	}
	c.cert, c.loaded = &cert, st
	return nil
}

// get is the tls.Config GetCertificate hook.
func (c *certFiles) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := c.clk.Now(); now.Sub(c.checked) >= ReloadInterval {
		c.checked = now
		c.reload()
	}
	return c.cert, nil
}

func (c *certFiles) reload() {
	st, err := c.stamps()
	if err == nil && st == c.loaded {
		return
	}
	if err == nil {
		if err = c.load(st); err == nil {
			c.failing = false
			c.log.Info("direct: certificate files reloaded")
			return
		}
	}
	if !c.failing {
		c.failing = true
		c.log.Warn("direct: certificate files could not be reloaded; keeping the current certificate", "error", err)
	}
}
