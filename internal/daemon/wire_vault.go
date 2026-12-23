package daemon

import (
	"database/sql"
	"errors"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/vault"
)

func init() { Register(Module{Name: "vault", Order: OrderVault, Init: initVault}) }

// initVault opens the vault on the core module's database and secret store and provides it.
// A data key file that cannot be opened fails the start; the error names the file.
func initVault(d *Deps) error {
	db, ok1 := Lookup[*sql.DB](d)
	sec, ok2 := Lookup[*secret.Store](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the vault module needs the services of the core module")
	}
	// The vault keeps its data key in the keys directory beside the database.
	if filepath.Join(filepath.Dir(d.Layout.DB), "keys") != filepath.Clean(d.Layout.Keys) {
		return errors.New("daemon: the layout's keys directory is not beside the database")
	}
	clk := clock.Real{}
	v, err := vault.New(db, sec, clk, id.NewGenerator(clk.Now))
	if err != nil {
		return err
	}
	return Provide(d, v)
}
