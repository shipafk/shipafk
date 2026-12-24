package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

const (
	// maxValue is the longest value of one secret field, in characters.
	maxValue = 8192
	// maxAuditValue is the longest detail value the audit log takes, in bytes.
	maxAuditValue = 256
)

var (
	errSubmitUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "Signing in with a secret is not available on this server."}
	errBadFields         = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Fill in exactly the fields this sign-in asks for, each with 1 to 8,192 characters and no control characters."}
	errBadScope          = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This integration cannot be connected in that scope."}
)

// connectSubmit is integration.connect.submit. It tries the values with the tool's status
// command and keeps them in the vault only when the tool accepts them. A server-scope
// connection is only for Owner and Admin. The router has already checked the role and the
// proof. No value reaches a log, an error, an event or the audit log.
func (s *Service) connectSubmit(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID     string            `json:"id"`
		Method string            `json:"method"`
		Values map[string]string `json:"values"`
		Scope  Scope             `json:"scope"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errInvalidParams
	}
	if p.Scope == ScopeServer && c.Role() < rpc.RoleAdmin {
		return nil, errDenied
	}
	m, ok := s.manifest(p.ID)
	if !ok {
		return nil, errNotFound
	}
	i := slices.IndexFunc(m.Auth.Methods, func(x Method) bool { return x.ID == p.Method })
	if i < 0 || m.Auth.Methods[i].Type != "secret" {
		return nil, errNoMethod
	}
	// A manifest that names no scope is connected for a member, as integration.list shows it.
	allowed := m.Auth.Scope
	if len(allowed) == 0 {
		allowed = []string{string(ScopeMember)}
	}
	if !slices.Contains(allowed, string(p.Scope)) {
		return nil, errBadScope
	}
	fields := m.Auth.Methods[i].Fields
	if !validValues(fields, p.Values) {
		return nil, errBadFields
	}
	if s.cfg.Vault == nil || s.cfg.Audit == nil {
		return nil, errSubmitUnavailable
	}
	scopeID := c.MemberID()
	if p.Scope == ScopeServer {
		if scopeID, err = s.serverScopeID(ctx); err != nil {
			return nil, err
		}
		if scopeID == "" {
			return nil, errNotFound
		}
	}

	defer s.lock(m.ID, p.Scope, scopeID)()
	prior, _, err := s.cfg.Store.Get(ctx, m.ID, p.Scope, scopeID)
	if err != nil {
		return nil, err
	}
	identity, err := s.try(ctx, m, p.Scope, scopeID, fields, p.Values)
	if err != nil {
		return nil, err
	}
	det, err := RunDetect(ctx, m.Detect)
	if err != nil {
		return nil, err
	}

	// The entry comes first: nothing is kept that the audit log does not know about.
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Key)
	}
	if err := s.cfg.Audit.Record(ctx, audit.Entry{
		MemberID: c.MemberID(), DeviceID: c.DeviceID(), Action: "integration.connect", Target: m.ID,
		Detail: map[string]string{"fields": capUTF8(strings.Join(names, ","), maxAuditValue), "scope": string(p.Scope)},
	}); err != nil {
		return nil, err
	}
	// The fields of an earlier sign-in go, so that none of them stays beside the new ones.
	if err := deleteValues(ctx, s.cfg.Vault, m.ID, p.Scope, scopeID); err != nil {
		return nil, err
	}
	for _, f := range fields {
		if _, err := s.cfg.Vault.Put(ctx, vault.Scope(p.Scope), scopeID, valueKey(m.ID, f.Key), p.Values[f.Key]); err != nil {
			return nil, err
		}
	}
	date, _ := splitNotice(prior.Detail)
	if err := s.cfg.Store.Set(ctx, State{
		IntegrationID: m.ID, Scope: p.Scope, ScopeID: scopeID, InstalledVer: det.Version,
		Status: StatusConnected, Identity: identity, Detail: joinNotice(date, ""),
	}); err != nil {
		return nil, err
	}
	if p.Scope == ScopeServer {
		if err := s.markShared(ctx, m.ID, c.MemberID()); err != nil {
			return nil, err
		}
	}
	to := rpc.Audience{Kind: rpc.AudienceMember, MemberID: scopeID}
	if p.Scope == ScopeServer {
		to = rpc.Audience{Kind: rpc.AudienceAdmins}
	}
	s.cfg.Notifier.Notify(ctx, "integration.updated",
		updated{ID: m.ID, Status: string(StatusConnected), Identity: opt(identity)}, to)
	return struct {
		Status ConnStatus `json:"status"`
	}{StatusConnected}, nil
}

// validValues reports whether values holds exactly the fields, each 1 to maxValue
// characters without a control character.
func validValues(fields []Field, values map[string]string) bool {
	want := map[string]bool{}
	for _, f := range fields {
		want[f.Key] = true
	}
	if len(values) != len(want) {
		return false
	}
	for k, v := range values {
		n := utf8.RuneCountInString(v)
		if !want[k] || n < 1 || n > maxValue || strings.ContainsFunc(v, unicode.IsControl) {
			return false
		}
	}
	return true
}

// try runs the status command with the new values in its environment and returns the
// identity it reports. A tool that does not accept them is an error that carries the tool's
// message without the values. A manifest with no status command has nothing to try.
func (s *Service) try(ctx context.Context, m Manifest, scope Scope, scopeID string, fields []Field, values map[string]string) (string, error) {
	st := m.Auth.Status
	if len(st.Command) == 0 {
		return "", nil
	}
	// Never the stored values: an old one could make a wrong new one pass.
	env, err := s.manifestEnv(m, scope, scopeID)
	if err != nil {
		return "", err
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		env = append(env, k+"="+values[k]) // the last entry of a name wins
	}
	r, err := runTool(ctx, s.cfg.Clock, st.Command, env)
	if err != nil {
		return "", err
	}
	all := slices.Collect(maps.Values(values))
	var message string
	switch {
	case r.startErr != nil:
		message = r.startErr.Error()
	case r.timedOut:
		message = fmt.Sprintf("the status command timed out after %s", StatusTimeout)
	case r.exit == st.OKExit:
		if st.IdentityRegex == "" {
			return "", nil
		}
		re, err := regexp.Compile(st.IdentityRegex)
		if err != nil {
			return "", fmt.Errorf("integration: identity_regex: %w", err)
		}
		// A field that is not secret, an account name for one, may be the identity.
		var secrets []string
		for _, f := range fields {
			if f.Secret {
				secrets = append(secrets, values[f.Key])
			}
		}
		return capUTF8(redactValues(withoutValues(firstGroup(re, r.out), secrets), env), DetailMax), nil
	case len(r.out) < maxCapture:
		// Output that was cut may end in a part of a value, so it is not shown.
		message = r.out
	}
	message = scrub(withoutValues(message, all), env)
	if message == "" {
		message = fmt.Sprintf("the status command exited with code %d", r.exit)
	}
	return "", &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: message}
}

// withoutValues replaces every one of values in s, also as a tool that trims its input
// would print it.
// ponytail: only the raw form of a value is matched, not an encoded one.
func withoutValues(s string, values []string) string {
	var all []string
	for _, v := range values {
		for _, form := range []string{v, strings.TrimSpace(v)} {
			if form != "" {
				all = append(all, form)
			}
		}
	}
	// Longest first, so a value that contains another is replaced whole.
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(all))
	for _, v := range all {
		pairs = append(pairs, v, redacted)
	}
	return strings.NewReplacer(pairs...).Replace(strings.ToValidUTF8(s, ""))
}
