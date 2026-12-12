package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func init() { Register(Module{Name: "member", Order: OrderMember, Init: initMember}) }

// initMember registers pair.complete and provides the noise.PairTokens service the core
// handshake redeems pairing tokens with, plus the *member.Service.
func initMember(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	srv, ok3 := Lookup[*identity.Server](d)
	n, ok4 := Lookup[rpc.Notifier](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the member module needs the services of the core module")
	}
	clk := clock.Real{}
	svc := member.New(member.Config{DB: db, Server: srv, Notifier: n, Clock: clk, Logger: d.Log})
	router.Register("pair.complete", svc.PairComplete)
	return errors.Join(
		Provide(d, svc),
		Provide[noise.PairTokens](d, invite.New(invite.Config{DB: db, Clock: clk, Logger: d.Log})),
	)
}
