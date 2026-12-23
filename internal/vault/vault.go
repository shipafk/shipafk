// Package vault keeps secrets encrypted at rest with XChaCha20-Poly1305 and a 24-byte
// random nonce, under a data key that the server's secret store wraps. No type of this
// package prints a value.
package vault

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/secret"
)

var errNotBuilt = errors.New("vault: not built")

// Scope says what a secret belongs to: "server", "member" or "project".
type Scope string

// Secret names one stored secret. It never holds the value.
type Secret struct{ ID, Key string }

// Vault seals values and keeps them in the secrets table.
type Vault struct {
	db  *sql.DB
	st  *secret.Store
	clk clock.Clock
	ids *id.Generator
}

// New returns the vault on db, whose data key st wraps.
func New(db *sql.DB, st *secret.Store, clk clock.Clock, ids *id.Generator) (*Vault, error) {
	return &Vault{db: db, st: st, clk: clk, ids: ids}, nil
}

// Put stores value under (scope, scopeID, key), replacing what was there, and returns the
// secret's id.
func (v *Vault) Put(ctx context.Context, scope Scope, scopeID, key, value string) (string, error) {
	return "", errNotBuilt
}

// Get returns the value of the secret with this id.
func (v *Vault) Get(ctx context.Context, id string) (string, error) {
	return "", errNotBuilt
}

// Values returns every value of one scope, by key.
func (v *Vault) Values(ctx context.Context, scope Scope, scopeID string) (map[string]string, error) {
	return nil, errNotBuilt
}

// Delete removes the secret under (scope, scopeID, key).
func (v *Vault) Delete(ctx context.Context, scope Scope, scopeID, key string) error {
	return errNotBuilt
}

// Seal encrypts plain with a new nonce; purpose is the associated data.
func (v *Vault) Seal(purpose string, plain []byte) (nonce, ciphertext []byte, err error) {
	return nil, nil, errNotBuilt
}

// Open decrypts what Seal returned for the same purpose.
func (v *Vault) Open(purpose string, nonce, ciphertext []byte) ([]byte, error) {
	return nil, errNotBuilt
}
