package daemon

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

func init() { Register(Module{Name: "relay", Order: OrderRelay, Init: initRelay}) }

// initRelay keeps a control socket to every configured relay (F-03, RELAY-MULTI), each with
// its own supervisor and backoff so a dead instance never slows a live one, in direct mode
// too so the relays stay a fallback, and serves every accepted pipe as a relay connection
// through the one registry. The relay list is read at start; with none nothing is dialled.
// On shutdown every control socket and pipe ends before the core module drains the registry.
func initRelay(d *Deps) error {
	srv, ok1 := Lookup[*identity.Server](d)
	reg, ok2 := Lookup[*conn.Registry](d)
	sc, ok3 := Lookup[conn.ServeConfig](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the relay module needs the services of the core module")
	}
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) {
		cfg.SetRelays(config.DefaultRelays()...)
		err = nil
	}
	if err != nil {
		return err
	}
	urls := cfg.Relays() // duplicates collapsed: one control socket per relay instance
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
	if hosted.AwakeFile() != "" {
		go hosted.WatchThaw(ctx, func() {
			d.Log.Info("relay: the machine was frozen, connecting again")
			for _, c := range clients {
				c.Redial()
			}
		})
	}
	d.OnStop(func() error {
		cancel()
		for range clients {
			<-done
		}
		return nil
	})
	return errors.Join(Provide[status.RelaySource](d, relayUsage(clients)), Provide[status.RelayLink](d, relayUsage(clients)))
}

// RelayUp says since when a relay can reach this server. One of several is enough.
func (r relayUsage) RelayUp() (since time.Time, ok bool) {
	for _, c := range r {
		if at, up := c.Up(); up && (!ok || at.Before(since)) {
			since, ok = at, true
		}
	}
	return since, ok
}

// relayUsage is the relay member of server.status (F-29): of all relays, the one with the
// highest used number. Before any relay has told its usage there is no answer.
type relayUsage []*relayclient.Client

func (r relayUsage) RelayUse() (status.RelayUse, bool) {
	var best status.RelayUse
	found := false
	for _, c := range r {
		if u, ok := c.Usage(); ok && (!found || u.Used > best.UsedBytes) {
			best, found = status.RelayUse{UsedBytes: u.Used, AllowanceBytes: u.Allowance}, true
		}
	}
	return best, found
}
