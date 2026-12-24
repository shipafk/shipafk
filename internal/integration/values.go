package integration

import (
	"context"

	"github.com/shipafk/shipafk/internal/vault"
)

// Values gives a member's processes the secret values the vault holds for them.
type Values struct {
	Vault     *vault.Vault // nil: there are no values
	State     *Store
	Manifests func() []Manifest
}

// For returns the variables of one member, by name. It returns none.
func (v *Values) For(context.Context, string) (map[string]string, error) {
	return map[string]string{}, nil
}
