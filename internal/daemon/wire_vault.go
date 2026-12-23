package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/vault"
)

func init() { Register(Module{Name: "vault", Order: OrderVault, Init: initVault}) }

// initVault provides the vault on the core module's database and secret store.
func initVault(d *Deps) error {
	db, ok1 := Lookup[*sql.DB](d)
	sec, ok2 := Lookup[*secret.Store](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the vault module needs the services of the core module")
	}
	clk := clock.Real{}
	v, err := vault.New(db, sec, clk, id.NewGenerator(clk.Now))
	if err != nil {
		return err
	}
	return Provide(d, v)
}
