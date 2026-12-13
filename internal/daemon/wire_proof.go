package daemon

import (
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() { Register(Module{Name: "proof", Order: OrderProof, Init: initProof}) }

// initProof registers auth.challenge and sets the router's proof checker, which reads
// device proof keys through the member service (F-07, PROTOCOL 6.3).
func initProof(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	members, ok2 := Lookup[*member.Service](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the proof module needs the router and the member service")
	}
	svc := proof.New(proof.Config{Keys: members, Clock: clock.Real{}, Logger: d.Log})
	router.Register("auth.challenge", svc.Challenge)
	router.SetProofChecker(svc)
	return nil
}
