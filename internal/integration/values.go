package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/vault"
)

// Values gives a member's processes the secret values the vault holds for them.
type Values struct {
	Vault     *vault.Vault // nil: there are no values
	State     *Store
	Manifests func() []Manifest
}

// For returns the variables of one member, by name: the values of the server scope joined
// with the member's own, which win. Only the fields of an integration that is connected in
// that scope are given. A viewer, a removed member and an unknown id get none.
func (v *Values) For(ctx context.Context, memberID string) (map[string]string, error) {
	out := map[string]string{}
	if v.Vault == nil || v.State == nil || v.Manifests == nil {
		return out, nil
	}
	if ok, err := v.State.mayHoldValues(ctx, memberID); err != nil || !ok {
		return out, err
	}
	serverID, err := v.State.ServerScopeID(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		serverID = ""
	} else if err != nil {
		return nil, err
	}
	manifests := slices.Clone(v.Manifests())
	slices.SortFunc(manifests, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
	// The member's scope comes last, so its values win.
	for _, at := range []struct {
		scope Scope
		id    string
	}{{ScopeServer, serverID}, {ScopeMember, memberID}} {
		if at.id == "" {
			continue
		}
		stored, err := v.Vault.Values(ctx, vault.Scope(at.scope), at.id)
		if err != nil {
			return nil, err
		}
		for _, m := range manifests {
			own := fieldValues(stored, m)
			if len(own) == 0 {
				continue
			}
			st, ok, err := v.State.Get(ctx, m.ID, at.scope, at.id)
			if err != nil {
				return nil, err
			}
			if ok && st.Status == StatusConnected {
				maps.Copy(out, own)
			}
		}
	}
	return out, nil
}

// mayHoldValues reports whether a member's processes may get secret values: the member
// exists, is not removed and is more than a viewer.
func (s *Store) mayHoldValues(ctx context.Context, memberID string) (bool, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ? AND removed_at IS NULL`, memberID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("integration: reading the member: %w", err)
	}
	return role == "owner" || role == "admin" || role == "member", nil
}

// valueKey is the vault key of one field of one integration.
func valueKey(integrationID, field string) string { return integrationID + "/" + field }

// fieldValues picks from the values of one scope those of the fields m's secret methods
// declare now, by field name.
func fieldValues(stored map[string]string, m Manifest) map[string]string {
	out := map[string]string{}
	for _, meth := range m.Auth.Methods {
		if meth.Type != "secret" {
			continue
		}
		for _, f := range meth.Fields {
			if v, ok := stored[valueKey(m.ID, f.Key)]; ok {
				out[f.Key] = v
			}
		}
	}
	return out
}

// deleteValues removes every value of one integration in one scope, those of fields the
// manifest no longer declares too.
func deleteValues(ctx context.Context, v *vault.Vault, integrationID string, scope Scope, scopeID string) error {
	stored, err := v.Values(ctx, vault.Scope(scope), scopeID)
	if err != nil {
		return err
	}
	for key := range stored {
		if !strings.HasPrefix(key, integrationID+"/") {
			continue
		}
		if err := v.Delete(ctx, vault.Scope(scope), scopeID, key); err != nil {
			return err
		}
	}
	return nil
}
