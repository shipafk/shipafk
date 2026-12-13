package pairing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
)

// Invitation is the result of the ctl method pair.invite. URI carries the pairing secret.
type Invitation struct {
	URI         string      `json:"uri"`
	Fingerprint string      `json:"fingerprint"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Kind        invite.Kind `json:"kind"`
}

// Config configures a Service.
type Config struct {
	DB      *sql.DB
	Invites *invite.Service
	Server  *identity.Server
	Link    func(token string) (string, error) // the pairing string of token
}

// Service mints the invite `<cli> pair` prints.
type Service struct {
	db   *sql.DB
	inv  *invite.Service
	srv  *identity.Server
	link func(token string) (string, error)
}

// New returns a Service.
func New(cfg Config) *Service {
	return &Service{db: cfg.DB, inv: cfg.Invites, srv: cfg.Server, link: cfg.Link}
}

// Invite returns an owner invite when no owner exists, else a device invite for the owner.
// A new owner invite replaces an unused one (invite.Create, PAIR-EDGES). When the pairing
// string cannot be built the new invite is deleted, so no unseen token stays valid.
func (s *Service) Invite(ctx context.Context) (Invitation, error) {
	req := invite.Request{Kind: invite.KindOwner}
	var owner string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM members WHERE role = 'owner' AND removed_at IS NULL`).Scan(&owner)
	switch {
	case err == nil:
		req = invite.Request{Kind: invite.KindDevice, MemberID: owner}
	case !errors.Is(err, sql.ErrNoRows):
		return Invitation{}, fmt.Errorf("pairing: find the owner: %w", err)
	}
	c, err := s.inv.Create(ctx, req)
	if err != nil {
		return Invitation{}, err
	}
	uri, err := s.link(c.Token)
	if err != nil {
		return Invitation{}, errors.Join(err, s.inv.Revoke(context.WithoutCancel(ctx), c.ID))
	}
	return Invitation{URI: uri, Fingerprint: identity.Fingerprint(s.srv.ID()), ExpiresAt: c.ExpiresAt, Kind: req.Kind}, nil
}
