package action

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

// m23s1Marker is the made-up text of a checker's error. It must never reach an answer.
const m23s1Marker = "m23s1-made-up-checker-detail"

// m23s1ProofMessage is the fixed message of a refused proof.
const m23s1ProofMessage = "This needs a fresh confirmation from your device."

// m23s1Principal is a caller with one role.
type m23s1Principal struct{ role rpc.Role }

func (m23s1Principal) Pairing() bool    { return false }
func (p m23s1Principal) Role() rpc.Role { return p.role }
func (m23s1Principal) Revoked() bool    { return false }

// m23s1Checker answers err to every proof and keeps what it was asked.
type m23s1Checker struct {
	err   error
	calls int
	got   *rpc.Request
}

func (c *m23s1Checker) CheckProof(_ context.Context, req *rpc.Request) error {
	c.calls++
	c.got = req
	return c.err
}

// m23s1Service is a service that has only the checker, which is all CheckProtected reads.
func m23s1Service(pc rpc.ProofChecker) *Service {
	return &Service{cfg: Config{Proofs: func() rpc.ProofChecker { return pc }}}
}

// m23s1Request is a request of a caller of role with made-up proof bytes.
func m23s1Request(role rpc.Role) *rpc.Request {
	return &rpc.Request{
		ID:        1,
		Method:    "action.run",
		Proof:     json.RawMessage(`{"made":"up"}`),
		Principal: m23s1Principal{role},
	}
}

// m23s1WantError checks that err is the *rpc.Error of dataCode with requiredRole.
func m23s1WantError(t *testing.T, name string, err error, dataCode, requiredRole string) *rpc.Error {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) {
		t.Errorf("%s: the answer is not an *rpc.Error, want %s", name, dataCode)
		return nil
	}
	if e.Code != -32000 || e.DataCode != dataCode || e.RequiredRole != requiredRole {
		t.Errorf("%s: code %d, data code %q, required role %q; want -32000, %q, %q",
			name, e.Code, e.DataCode, e.RequiredRole, dataCode, requiredRole)
	}
	return e
}

func TestF23_A4_protectedNeedsTheRole(t *testing.T) {
	cases := []struct {
		name      string
		protected bool
		minRole   rpc.Role
		need      rpc.Role
	}{
		{name: "unprotected", need: rpc.RoleMember},
		{name: "protected", protected: true, need: rpc.RoleAdmin},
		{name: "protected, min_role member", protected: true, minRole: rpc.RoleMember, need: rpc.RoleMember},
		{name: "protected, min_role viewer", protected: true, minRole: rpc.RoleViewer, need: rpc.RoleMember},
		{name: "unprotected, min_role viewer", minRole: rpc.RoleViewer, need: rpc.RoleMember},
		{name: "unprotected, min_role admin", minRole: rpc.RoleAdmin, need: rpc.RoleAdmin},
		{name: "unprotected, min_role owner", minRole: rpc.RoleOwner, need: rpc.RoleOwner},
	}
	roles := []rpc.Role{0, rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner}
	for _, c := range cases {
		for _, role := range roles {
			name := c.name + ", role " + role.String()
			err := Protected(Resolved{Protected: c.protected, MinRole: c.minRole}, role)
			if role >= c.need {
				if err != nil {
					t.Errorf("%s: refused: %v", name, err)
				}
				continue
			}
			m23s1WantError(t, name, err, "permission_denied", c.need.String())
		}
	}
}

func TestF23_A4_checkProtectedAcceptsAGoodProof(t *testing.T) {
	t.Run("unprotected", func(t *testing.T) {
		checker := &m23s1Checker{}
		err := m23s1Service(checker).CheckProtected(context.Background(), m23s1Request(rpc.RoleMember), Resolved{})
		if err != nil {
			t.Errorf("refused: %v", err)
		}
		if checker.calls != 0 {
			t.Errorf("the checker was called %d times, want 0", checker.calls)
		}
	})
	t.Run("protected", func(t *testing.T) {
		checker := &m23s1Checker{}
		req := m23s1Request(rpc.RoleAdmin)
		err := m23s1Service(checker).CheckProtected(context.Background(), req, Resolved{Protected: true})
		if err != nil {
			t.Errorf("refused: %v", err)
		}
		if checker.calls != 1 {
			t.Errorf("the checker was called %d times, want 1", checker.calls)
		}
		if checker.got != req {
			t.Error("the checker did not get the original request")
		}
	})
}

func TestF23_A4_checkProtectedRefusesWithoutAGoodProof(t *testing.T) {
	refuse := func(t *testing.T, s *Service, req *rpc.Request) {
		t.Helper()
		err := s.CheckProtected(context.Background(), req, Resolved{Protected: true})
		e := m23s1WantError(t, t.Name(), err, "proof_required", "")
		if e == nil {
			return
		}
		if e.Message != m23s1ProofMessage {
			t.Error("the answer does not have the fixed message")
		}
		if strings.Contains(e.Error(), m23s1Marker) {
			t.Error("the answer carries the text of the checker's error")
		}
	}
	t.Run("no checker function", func(t *testing.T) {
		refuse(t, &Service{}, m23s1Request(rpc.RoleAdmin))
	})
	t.Run("nil checker", func(t *testing.T) {
		refuse(t, m23s1Service(nil), m23s1Request(rpc.RoleAdmin))
	})
	t.Run("no proof", func(t *testing.T) {
		checker := &m23s1Checker{}
		req := m23s1Request(rpc.RoleAdmin)
		req.Proof = nil
		refuse(t, m23s1Service(checker), req)
		if checker.calls != 0 {
			t.Errorf("the checker was called %d times, want 0", checker.calls)
		}
	})
	t.Run("checker refuses", func(t *testing.T) {
		checker := &m23s1Checker{err: errors.New(m23s1Marker)}
		req := m23s1Request(rpc.RoleAdmin)
		refuse(t, m23s1Service(checker), req)
		if checker.calls != 1 {
			t.Errorf("the checker was called %d times, want 1", checker.calls)
		}
		if checker.got != req {
			t.Error("the checker did not get the original request")
		}
	})
}

// A caller whose role is too low must not use up the nonce of the proof.
func TestF23_A4_checkProtectedChecksTheRoleBeforeTheProof(t *testing.T) {
	checker := &m23s1Checker{}
	err := m23s1Service(checker).CheckProtected(context.Background(), m23s1Request(rpc.RoleMember), Resolved{Protected: true})
	m23s1WantError(t, "a member on a protected action", err, "permission_denied", "admin")
	if checker.calls != 0 {
		t.Errorf("the checker was called %d times, want 0", checker.calls)
	}
}
