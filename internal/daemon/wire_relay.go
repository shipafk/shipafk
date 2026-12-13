package daemon

import (
	"context"
	"errors"
	"io/fs"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

func init() { Register(Module{Name: "relay", Order: OrderRelay, Init: initRelay}) }

// initRelay keeps a control socket to the configured relay (F-03), in direct mode too so
// the relay stays a fallback, and serves every accepted pipe as a relay connection. The
// relay URL is read at start; with none configured nothing is dialled. On shutdown the
// control socket and every pipe end before the core module drains the registry.
func initRelay(d *Deps) error {
	srv, ok1 := Lookup[*identity.Server](d)
	reg, ok2 := Lookup[*conn.Registry](d)
	sc, ok3 := Lookup[conn.ServeConfig](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the relay module needs the services of the core module")
	}
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) {
		cfg.RelayURL, err = brand.DefaultRelayURL, nil
	}
	if err != nil {
		return err
	}
	var urls []string // one URL until relay lists arrive (S47)
	if cfg.RelayURL != "" {
		urls = []string{cfg.RelayURL}
	}
	serve := func(ctx context.Context, sock *conn.Socket) error {
		return reg.Serve(ctx, sock, conn.LinkRelay, sc)
	}
	var clients []*relayclient.Client
	for _, u := range urls {
		c, err := relayclient.New(relayclient.Config{URL: u, Identity: srv, Serve: serve, Logger: d.Log})
		if err != nil {
			return err
		}
		clients = append(clients, c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, len(clients))
	for _, c := range clients {
		go func() { _ = c.Run(ctx); done <- struct{}{} }()
	}
	d.OnStop(func() error {
		cancel()
		for range clients {
			<-done
		}
		return nil
	})
	return nil
}
