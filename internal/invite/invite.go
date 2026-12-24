// Package invite creates, lists, revokes and redeems pairing invites (SPEC F-06, 5.1
// invites, PROTOCOL 3.7). It implements noise.PairTokens.
//
// A pairing token is <invite_id>.<secret>: the invite's ULID and 16 bytes from crypto/rand
// in lowercase unpadded base32. Only SHA-256 of the 16 secret bytes is stored
// (invites.token_hash); the plaintext token exists once, in the result of Create.
package invite

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// Kind is invites.kind.
type Kind string

// The three invite kinds.
const (
	KindOwner  Kind = "owner"
	KindMember Kind = "member"
	KindDevice Kind = "device"
)

const (
	shortTTL    = 5 * time.Minute // owner and device invites (SPEC 3.5, PAIR-EDGES)
	memberTTL   = 24 * time.Hour  // member invites (PAIR-EDGES)
	maxTTL      = time.Hour       // the longest Request.TTL
	maxFailed   = 5               // SPEC 3.5: invalidated after 5 failed attempts
	maxMembers  = 25              // SPEC 8.2, active members per server
	maxDevices  = 10              // SPEC 8.2, active devices per member
	secretBytes = 16              // 128 bits (SPEC 3.5)
)

var (
	// ErrLimit is returned by Create when the active members (25 per server) or the
	// active devices of the member (10) are at the SPEC 8.2 limit (resource_exhausted).
	ErrLimit = errors.New("invite: limit reached")
	// ErrNotFound is returned by Revoke for an id that names no invite.
	ErrNotFound = errors.New("invite: not found")

	errRequest = errors.New("invite: invalid request")

	tokenPattern   = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}\.[a-z2-7]{26}$`) // PROTOCOL 3.7
	secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)
)

// Config configures a Service.
type Config struct {
	DB     *sql.DB
	Clock  clock.Clock
	Logger *slog.Logger // nil discards
}

// Request describes an invite to create.
type Request struct {
	Kind       Kind
	Role       string   // kind member: admin, member or viewer; empty otherwise
	MemberID   string   // kind device: the member the device joins
	ProjectIDs []string // kind member
	CreatedBy  string   // inviting member; empty for the owner invite

	// TTL is optional, for kinds owner and device only: zero keeps the normal time,
	// otherwise it is positive and at most one hour.
	TTL time.Duration
}

// Created is the result of Create. Token is the only copy of the plaintext pairing token.
type Created struct {
	ID        string
	Token     string // <invite_id>.<secret>
	ExpiresAt time.Time
}

// Invite is a stored invite, without any token material.
type Invite struct {
	ID         string
	Kind       Kind
	Role       string
	MemberID   string
	ProjectIDs []string
	CreatedBy  string
	Failed     int
	ExpiresAt  time.Time
	UsedAt     time.Time // zero while unused
}

// Service owns the invites table.
type Service struct {
	db  *sql.DB
	clk clock.Clock
	ids *id.Generator
	log *slog.Logger
}

var _ noise.PairTokens = (*Service)(nil)

// New returns a Service.
func New(cfg Config) *Service {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: cfg.DB, clk: cfg.Clock, ids: id.NewGenerator(cfg.Clock.Now), log: log}
}

func validate(r Request) (time.Duration, error) {
	switch r.Kind {
	case KindOwner:
		if r.Role == "" && r.MemberID == "" && len(r.ProjectIDs) == 0 {
			return shortOr(r.TTL)
		}
	case KindDevice:
		if r.Role == "" && r.MemberID != "" && len(r.ProjectIDs) == 0 {
			return shortOr(r.TTL)
		}
	case KindMember:
		if (r.Role == "admin" || r.Role == "member" || r.Role == "viewer") && r.MemberID == "" && r.TTL == 0 {
			return memberTTL, nil
		}
	}
	return 0, errRequest
}

// shortOr is the lifetime of an owner or device invite that asks for ttl. A wrong value is
// refused, never shortened.
func shortOr(ttl time.Duration) (time.Duration, error) {
	switch {
	case ttl == 0:
		return shortTTL, nil
	case ttl > 0 && ttl <= maxTTL:
		return ttl, nil
	}
	return 0, errRequest
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Create stores a new invite and returns its plaintext token once. A new owner invite
// replaces every unused one (PAIR-EDGES). Limits count active rows only.
func (s *Service) Create(ctx context.Context, r Request) (Created, error) {
	ttl, err := validate(r)
	if err != nil {
		return Created{}, err
	}
	var limitQuery string
	var limitArgs []any
	limit := 0
	switch r.Kind {
	case KindMember:
		limitQuery, limit = `SELECT count(*) FROM members WHERE removed_at IS NULL`, maxMembers
	case KindDevice:
		limitQuery, limit = `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`, maxDevices
		limitArgs = []any{r.MemberID}
	}
	if limitQuery != "" {
		var n int
		if err := s.db.QueryRowContext(ctx, limitQuery, limitArgs...).Scan(&n); err != nil {
			return Created{}, fmt.Errorf("invite: count active rows: %w", err)
		}
		if n >= limit {
			return Created{}, ErrLimit
		}
	}
	projects, err := json.Marshal(append([]string{}, r.ProjectIDs...))
	if err != nil {
		return Created{}, fmt.Errorf("invite: project ids: %w", err)
	}

	var secret [secretBytes]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return Created{}, fmt.Errorf("invite: random secret: %w", err)
	}
	hash := sha256.Sum256(secret[:])
	inviteID := s.ids.ULID()
	expires := s.clk.Now().Add(ttl)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Created{}, fmt.Errorf("invite: begin: %w", err)
	}
	defer tx.Rollback()
	if r.Kind == KindOwner {
		if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE kind = 'owner' AND used_at IS NULL`); err != nil {
			return Created{}, fmt.Errorf("invite: replace owner invite: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO invites (id, token_hash, kind, role, member_id, project_ids, created_by, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, inviteID, hash[:], string(r.Kind), nullable(r.Role), nullable(r.MemberID),
		string(projects), nullable(r.CreatedBy), expires.UnixMilli()); err != nil {
		return Created{}, fmt.Errorf("invite: insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Created{}, fmt.Errorf("invite: commit: %w", err)
	}
	s.log.Info("invite created", "invite_id", inviteID, "kind", string(r.Kind), "expires_at", expires.UnixMilli())
	token := inviteID + "." + strings.ToLower(secretEncoding.EncodeToString(secret[:]))
	return Created{ID: inviteID, Token: token, ExpiresAt: time.UnixMilli(expires.UnixMilli())}, nil
}

// List returns the stored invites, oldest first.
func (s *Service) List(ctx context.Context) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, role, member_id, project_ids, created_by, failed, expires_at, used_at
		FROM invites ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("invite: list: %w", err)
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var in Invite
		var role, member, by sql.NullString
		var projects string
		var expires int64
		var used sql.NullInt64
		if err := rows.Scan(&in.ID, &in.Kind, &role, &member, &projects, &by, &in.Failed, &expires, &used); err != nil {
			return nil, fmt.Errorf("invite: list: %w", err)
		}
		if err := json.Unmarshal([]byte(projects), &in.ProjectIDs); err != nil {
			return nil, fmt.Errorf("invite: list: project ids of %s: %w", in.ID, err)
		}
		in.Role, in.MemberID, in.CreatedBy = role.String, member.String, by.String
		in.ExpiresAt = time.UnixMilli(expires)
		if used.Valid {
			in.UsedAt = time.UnixMilli(used.Int64)
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("invite: list: %w", err)
	}
	return out, nil
}

// Revoke deletes an invite, so its token is an unknown invite from then on.
func (s *Service) Revoke(ctx context.Context, inviteID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM invites WHERE id = ?`, inviteID)
	if err != nil {
		return fmt.Errorf("invite: revoke: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("invite: revoke: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	s.log.Info("invite revoked", "invite_id", inviteID)
	return nil
}

// Redeem checks and burns a pairing token in the PROTOCOL 3.7 order: unknown invite or
// malformed token, pair_token_invalid; wrong secret, pair_token_invalid and failed + 1;
// expired, used or failed >= 5, pair_token_expired; otherwise used_at is set and the
// empty code accepts. Each step is one statement, so concurrent attempts count exactly
// and at most one redemption of a token wins.
func (s *Service) Redeem(ctx context.Context, token string) (noise.RejectCode, error) {
	if !tokenPattern.MatchString(token) {
		return noise.CodePairTokenInvalid, nil
	}
	inviteID, encoded, _ := strings.Cut(token, ".")
	secret, err := secretEncoding.DecodeString(strings.ToUpper(encoded))
	// The last character carries two pad bits: only the canonical encoding is the secret.
	if err != nil || len(secret) != secretBytes || strings.ToLower(secretEncoding.EncodeToString(secret)) != encoded {
		return noise.CodePairTokenInvalid, nil
	}
	hash := sha256.Sum256(secret)

	var stored []byte
	err = s.db.QueryRowContext(ctx, `SELECT token_hash FROM invites WHERE id = ?`, inviteID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		s.log.Info("pairing token refused", "invite_id", inviteID, "reason", "unknown invite")
		return noise.CodePairTokenInvalid, nil
	} else if err != nil {
		return "", fmt.Errorf("invite: read invite: %w", err)
	}
	if subtle.ConstantTimeCompare(hash[:], stored) != 1 {
		if _, err := s.db.ExecContext(ctx, `UPDATE invites SET failed = failed + 1 WHERE id = ?`, inviteID); err != nil {
			return "", fmt.Errorf("invite: count failed attempt: %w", err)
		}
		s.log.Warn("pairing token refused", "invite_id", inviteID, "reason", "wrong secret")
		return noise.CodePairTokenInvalid, nil
	}

	now := s.clk.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `UPDATE invites SET used_at = ?
		WHERE id = ? AND used_at IS NULL AND failed < ? AND expires_at >= ?`, now, inviteID, maxFailed, now)
	if err != nil {
		return "", fmt.Errorf("invite: burn token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("invite: burn token: %w", err)
	}
	if n != 1 {
		s.log.Info("pairing token refused", "invite_id", inviteID, "reason", "expired, used or locked")
		return noise.CodePairTokenExpired, nil
	}
	s.log.Info("invite redeemed", "invite_id", inviteID)
	return "", nil
}
