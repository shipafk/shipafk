package daemon

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/direct"
)

func init() { Register(Module{Name: "direct", Order: OrderDirect, Init: initDirect}) }

// initDirect starts the direct listener (F-04) when config.json selects a direct mode and
// serves every upgraded socket as a direct connection. config.json is read at start. A
// direct.ListenAddr service, when provided, replaces :443 of the TLS modes. The started
// server is provided as *direct.Server and stops before the core module drains the registry.
func initDirect(d *Deps) error {
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if cfg.DirectDomain == "" && cfg.TLSCertFile == "" && !cfg.BehindProxy {
		return nil
	}
	reg, ok1 := Lookup[*conn.Registry](d)
	sc, ok2 := Lookup[conn.ServeConfig](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the direct module needs the services of the core module")
	}
	addr, _ := Lookup[direct.ListenAddr](d)
	s, err := direct.New(direct.Config{
		Domain:           cfg.DirectDomain,
		ACMEDirectoryURL: cfg.ACMEDirectoryURL,
		CacheDir:         filepath.Join(d.Layout.Data, "certs"),
		CertFile:         cfg.TLSCertFile,
		KeyFile:          cfg.TLSKeyFile,
		BehindProxy:      cfg.BehindProxy,
		ProxyPort:        cfg.BehindProxyPort,
		Addr:             string(addr),
		Serve: func(ctx context.Context, sock *conn.Socket) error {
			return reg.Serve(ctx, sock, conn.LinkDirect, sc)
		},
		Logger: d.Log,
	})
	if err != nil {
		return err
	}
	if err := s.Start(); err != nil {
		return err
	}
	d.OnStop(s.Close)
	return Provide(d, s)
}
