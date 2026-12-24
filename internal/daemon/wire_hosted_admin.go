package daemon

import (
	"errors"

	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/rpc"
)

func init() {
	Register(Module{Name: "hosted-admin", Order: OrderHostedAdmin, Init: initHostedAdmin})
}

// initHostedAdmin registers the methods for the packages and the restart of a hosted server.
// Each answers unavailable, on a hosted server too.
func initHostedAdmin(d *Deps) error {
	router, ok := Lookup[*rpc.Router](d)
	if !ok {
		return errors.New("daemon: the hosted admin module needs the services of the core module")
	}
	for _, method := range []string{"server.packages.get", "server.packages.set", "server.restart"} {
		router.Register(method, hosted.Unavailable())
	}
	return nil
}
