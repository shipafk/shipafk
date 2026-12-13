package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/pairing"
)

func init() { Register(Module{Name: "pair", Order: OrderPair, Init: initPair}) }

// initPair registers the control command pair.invite behind `<cli> pair`: an owner invite
// while no owner exists, else a device invite for the owner, with the same pairing string
// builder as device.invite and member.invite (pairingURI). The result carries the pairing
// secret and goes only to the local caller; nothing logs it.
func initPair(d *Deps) error {
	db, ok1 := Lookup[*sql.DB](d)
	srv, ok2 := Lookup[*identity.Server](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the pair module needs the services of the core module")
	}
	svc := pairing.New(pairing.Config{
		DB: db, Server: srv,
		Invites: invite.New(invite.Config{DB: db, Clock: clock.Real{}, Logger: d.Log}),
		Link:    func(token string) (string, error) { return pairingURI(d, db, srv, token) },
	})
	return HandleCtl(d, "pair.invite", func(ctx context.Context, _ json.RawMessage) (any, error) {
		return svc.Invite(ctx)
	})
}
