package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"sync"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
)

// orderHostedEnv is before every module that can start a child process.
const orderHostedEnv = OrderCore - 1

func init() {
	Register(Module{Name: "hosted-env", Order: orderHostedEnv, Init: initHostedEnv})
	Register(Module{Name: "hosted", Order: OrderHosted, Init: initHosted})
}

// initHostedEnv takes the bootstrap token and address out of the process environment on a
// hosted server. A config.json that cannot be read is left for the core module to report.
func initHostedEnv(d *Deps) error {
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !cfg.Hosted) {
		return nil
	}
	// With an unreadable file the variables go too: the server might be hosted.
	cred, ok := hosted.TakeEnv()
	if !ok || err != nil {
		return nil
	}
	return Provide(d, cred)
}

// initHosted makes the first contact with the control plane (F-32). Without the credentials
// of initHostedEnv it does nothing. Devices are revoked and the pairing link is made before
// any listener starts; the request itself runs beside the daemon and never fails the start.
func initHosted(d *Deps) error {
	cred, ok := Lookup[*hosted.Credentials](d)
	if !ok {
		return nil
	}
	db, ok1 := Lookup[*sql.DB](d)
	srv, ok2 := Lookup[*identity.Server](d)
	members, ok3 := Lookup[*member.Service](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the hosted module needs the services of the core and member modules")
	}
	transport, _ := Lookup[hosted.Transport](d)
	clk := clock.Real{}
	call, err := hosted.Prepare(context.Background(), hosted.BootstrapConfig{
		DB: db, Server: srv, Devices: members, Clock: clk, Logger: d.Log, Transport: transport,
		Invites: invite.New(invite.Config{DB: db, Clock: clk, Logger: d.Log}),
		Link:    func(token string) (string, error) { return pairingURI(d, db, srv, token) },
	}, cred)
	if err != nil {
		// hosted's errors and those of the services it calls hold no token and no link.
		d.Log.Warn("first contact with the control plane not made", "err", err)
		return nil
	}
	if call == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := call.Send(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("first contact with the control plane failed", "err", err)
		}
	}()
	d.OnStop(func() error { cancel(); wg.Wait(); return nil })
	return nil
}
