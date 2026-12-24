package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/terminal"
)

// memberDirVar is the one variable a manifest env value may use.
const memberDirVar = "member_dir"

// MemberDir returns <dataDir>/members/<memberID>; a memberID that is not a valid ULID is an error.
func MemberDir(dataDir, memberID string) (string, error) {
	if dataDir == "" {
		return "", errors.New("integration: no data directory")
	}
	if !id.Valid(memberID) {
		return "", errors.New("integration: the member id is not a valid id")
	}
	return filepath.Join(dataDir, "members", memberID), nil
}

// ExpandEnv expands ${member_dir}, and no other variable, in every value of env. A "${"
// that does not name member_dir is an error: it is never passed through. A bare $NAME is
// not a variable and stays as written. Errors name the key, never a value.
func ExpandEnv(dataDir, memberID string, env map[string]string) (map[string]string, error) {
	dir, err := MemberDir(dataDir, memberID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		x, err := expand(v, dir)
		if err != nil {
			return nil, fmt.Errorf("integration: env %s: %w", k, err)
		}
		out[k] = x
	}
	return out, nil
}

func expand(v, dir string) (string, error) {
	var b strings.Builder
	for {
		i := strings.Index(v, "${")
		if i < 0 {
			b.WriteString(v)
			return b.String(), nil
		}
		j := strings.IndexByte(v[i:], '}')
		if j < 0 || v[i+2:i+j] != memberDirVar {
			return "", errors.New("unknown variable, only ${" + memberDirVar + "} is expanded")
		}
		b.WriteString(v[:i])
		b.WriteString(dir)
		v = v[i+j+1:]
	}
}

// EnvConfig configures an EnvProvider.
type EnvConfig struct {
	DataDir   string
	Manifests func() []Manifest
	State     *Store
	// Values returns the per-member values (secret fields from the vault); nil: none. A login
	// terminal never gets them, so it is not asked for one.
	Values func(ctx context.Context, memberID string) (map[string]string, error)
	// Member returns more "K=V" entries of one member, added to every terminal kind whether
	// or not anything is connected; an error stops the terminal. nil: none.
	Member func(ctx context.Context, memberID string) ([]string, error)
}

// EnvProvider implements terminal.EnvProvider.
type EnvProvider struct{ cfg EnvConfig }

var _ terminal.EnvProvider = (*EnvProvider)(nil)

// NewEnvProvider returns an EnvProvider.
func NewEnvProvider(cfg EnvConfig) *EnvProvider { return &EnvProvider{cfg: cfg} }

// Env returns the "K=V" environment of one member for one terminal kind: the env of every
// manifest that is connected for the member (or for the whole server), with ${member_dir}
// expanded to that member's directory, then the member's own values. A login terminal gets
// the env of every manifest, connected or not, so a tool's sign-in lands in the member's
// directory, and never gets the values of the vault. Nothing of another member is ever added: everything derives from memberID.
// A member id that is not a valid id, a bad manifest env or a failing value source is an
// error, so no terminal starts with a wrong environment.
func (p *EnvProvider) Env(ctx context.Context, memberID string, kind terminal.Kind) ([]string, error) {
	if _, err := MemberDir(p.cfg.DataDir, memberID); err != nil {
		return nil, err
	}
	env := map[string]string{}
	if p.cfg.Manifests != nil {
		ms := slices.Clone(p.cfg.Manifests())
		slices.SortFunc(ms, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
		for _, m := range ms {
			if len(m.Env) == 0 {
				continue
			}
			if kind != terminal.KindLogin {
				on, err := p.connected(ctx, m.ID, memberID)
				if err != nil {
					return nil, err
				}
				if !on {
					continue
				}
			}
			x, err := ExpandEnv(p.cfg.DataDir, memberID, m.Env)
			if err != nil {
				return nil, fmt.Errorf("integration %s: %w", m.ID, err)
			}
			maps.Copy(env, x)
		}
	}
	if p.cfg.Values != nil && kind != terminal.KindLogin {
		vals, err := p.cfg.Values(ctx, memberID)
		if err != nil {
			return nil, fmt.Errorf("integration: member values: %w", err)
		}
		for k, v := range vals {
			if !envNameRe.MatchString(k) || strings.IndexByte(v, 0) >= 0 {
				return nil, errors.New("integration: a member value has a bad name or a NUL character")
			}
			env[k] = v
		}
	}
	if p.cfg.Member != nil {
		more, err := p.cfg.Member(ctx, memberID)
		if err != nil {
			return nil, fmt.Errorf("integration: member environment: %w", err)
		}
		for _, kv := range more {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || !envNameRe.MatchString(k) || strings.IndexByte(v, 0) >= 0 {
				return nil, errors.New("integration: a member value has a bad name or a NUL character")
			}
			env[k] = v
		}
	}
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out, nil
}

// connected reports whether the integration is connected, or was and now fails its status
// check (so a passing network error does not strip the config directory), for the member
// or for the server scope.
func (p *EnvProvider) connected(ctx context.Context, integrationID, memberID string) (bool, error) {
	if p.cfg.State == nil {
		return false, nil
	}
	live := func(scope Scope, scopeID string) (bool, error) {
		st, ok, err := p.cfg.State.Get(ctx, integrationID, scope, scopeID)
		return ok && (st.Status == StatusConnected || st.Status == StatusError), err
	}
	if ok, err := live(ScopeMember, memberID); ok || err != nil {
		return ok, err
	}
	serverID, err := p.cfg.State.ServerScopeID(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return live(ScopeServer, serverID)
}
