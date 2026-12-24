// Package member owns the members, devices and project_access tables (SPEC F-06, 5.1):
// pair.complete turns a pairing connection into a new device (PROTOCOL 3.7).
package member

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// SPEC 8.2 limits, counted on active rows (PAIR-EDGES).
const (
	maxMembers = 25 // active members per server
	maxDevices = 10 // active devices per member
)

const serverError = -32000 // PROTOCOL 6.2: every error but the envelope and params ones

// Fixed English messages: they never quote params, keys or tokens.
var (
	errNotPairing  = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "This connection is not pairing a device."}
	errBadKey      = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The device keys are not valid P-256 public keys."}
	errBadName     = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The display name must be 1 to 64 characters."}
	errKnownKey    = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This device key is already registered on this server."}
	errOwnerExists = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This server already has an owner."}
	errInviteGone  = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This pairing code is no longer valid."}
	errMembers     = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This server has the most members it can have."}
	errDevices     = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This member has the most devices they can have."}
	errNoDevice    = errors.New("member: no active device with that id")
	errNoAudit     = errors.New("member: no audit recorder that can write the entry")
)

// txRecorder is the part of *audit.Log that writes an entry inside a transaction.
type txRecorder interface {
	RecordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// Config configures a Service. A nil Notifier sends no events; a nil Logger discards.
// Invites, Conns, Push and Link serve the device and member methods (devices.go): Push
// finds the push registrar at call time (false while none is provided), Link builds the
// PROTOCOL 2.5 pairing string of a pairing token. Audit records pairing, member invites and
// device revocation; without it those operations fail. Pairing and revocation also need it
// to have the RecordTx method of *audit.Log. DataDir is the data folder, which holds each
// member's folder; without it the folder of a removed member is not deleted and the removal
// stays unfinished.
type Config struct {
	DB       *sql.DB
	Server   *identity.Server
	Notifier rpc.Notifier
	Clock    clock.Clock
	Logger   *slog.Logger
	Invites  *invite.Service
	Conns    *conn.Registry
	Push     func() (PushRegistrar, bool)
	Link     func(token string) (string, error)
	Audit    audit.Recorder
	DataDir  string
}

// Service serves pair.complete and the device and member methods, and reads device keys.
type Service struct {
	db    *sql.DB
	srv   *identity.Server
	n     rpc.Notifier
	clk   clock.Clock
	ids   *id.Generator
	log   *slog.Logger
	inv   *invite.Service
	conns *conn.Registry
	push  func() (PushRegistrar, bool)
	link  func(token string) (string, error)
	audit audit.Recorder

	dataDir string

	removedMu sync.Mutex // guards removed
	removed   []func(ctx context.Context, memberID string)
}

// New returns a Service.
func New(cfg Config) *Service {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: cfg.DB, srv: cfg.Server, n: cfg.Notifier, clk: cfg.Clock, ids: id.NewGenerator(cfg.Clock.Now), log: log,
		inv: cfg.Invites, conns: cfg.Conns, push: cfg.Push, link: cfg.Link, audit: cfg.Audit, dataDir: cfg.DataDir}
}

// record writes e on its own, for an operation that has no transaction here.
func (s *Service) record(ctx context.Context, e audit.Entry) error {
	if s.audit == nil {
		return errNoAudit
	}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("member: %s: %w", e.Action, err)
	}
	return nil
}

// recordTx writes e inside tx, so it commits with the change or not at all.
func (s *Service) recordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	r, ok := s.audit.(txRecorder)
	if !ok {
		return errNoAudit
	}
	if err := r.RecordTx(ctx, tx, e); err != nil {
		return fmt.Errorf("member: %s: %w", e.Action, err)
	}
	return nil
}

type pairParams struct {
	DeviceName  string  `json:"device_name"`
	Platform    string  `json:"platform"`
	SignPubkey  string  `json:"sign_pubkey"`
	ProofPubkey string  `json:"proof_pubkey"`
	DisplayName *string `json:"display_name"`
}

type pairResult struct {
	MemberID   string `json:"member_id"`
	DeviceID   string `json:"device_id"`
	Role       string `json:"role"`
	DeviceCert string `json:"device_cert"`
}

// MemberUpdated is the member.updated event (protocol/schema/events.json).
type MemberUpdated struct {
	MemberID    string   `json:"member_id"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	ProjectIDs  []string `json:"project_ids"`
	Removed     bool     `json:"removed"`
}

// p256 decodes and validates a Base64 P-256 SPKI: the point must be on the curve.
func p256(b64 string) ([]byte, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(der) != 91 {
		return nil, errBadKey
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if k, ok := pub.(*ecdsa.PublicKey); err != nil || !ok || k.Curve != elliptic.P256() {
		return nil, errBadKey
	}
	return der, nil
}

// created is what one pair.complete transaction stored.
type created struct {
	memberID, deviceID, role, display string
	newMember                         bool
	projects                          []string
	cert                              []byte
}

// PairComplete is the pair.complete handler (PROTOCOL 3.7, PAIR-EDGES). In one
// transaction it reads the invite the connection's handshake redeemed, re-checks the
// limits, stores the member (owner and member invites), the device, the project access
// and the device.pair audit entry, then promotes the connection to the new device. Any
// failure stores nothing.
func (s *Service) PairComplete(ctx context.Context, req *rpc.Request) (any, error) {
	var p pairParams
	if err := json.Unmarshal(req.Params, &p); err != nil { // the router validated them against the schema
		return nil, fmt.Errorf("member: pair.complete params: %w", err)
	}
	sign, err := p256(p.SignPubkey)
	if err != nil {
		return nil, err
	}
	proof, err := p256(p.ProofPubkey)
	if err != nil {
		return nil, err
	}
	inviteID, ok1 := conn.PairInvite(ctx)
	noiseKey, ok2 := conn.PairingKey(ctx)
	if !ok1 || !ok2 {
		return nil, errNotPairing
	}
	c, err := s.store(ctx, inviteID, noiseKey, sign, proof, p)
	if err != nil {
		return nil, err
	}
	if err := conn.Promote(ctx, c.deviceID); err != nil {
		s.undo(context.WithoutCancel(ctx), c)
		return nil, fmt.Errorf("member: promote the pairing connection: %w", err)
	}
	s.log.Info("device paired", "member_id", c.memberID, "device_id", c.deviceID, "role", c.role, "new_member", c.newMember)
	if c.newMember && s.n != nil {
		s.n.Notify(ctx, "member.updated", MemberUpdated{MemberID: c.memberID, DisplayName: c.display, Role: c.role, ProjectIDs: c.projects},
			rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: c.memberID})
	}
	return pairResult{MemberID: c.memberID, DeviceID: c.deviceID, Role: c.role, DeviceCert: base64.StdEncoding.EncodeToString(c.cert)}, nil
}

// store runs the pair.complete transaction. Its first statement writes, so it takes the
// database write lock at once and concurrent pairings run one after the other.
func (s *Service) store(ctx context.Context, inviteID string, noiseKey, sign, proof []byte, p pairParams) (created, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return created{}, fmt.Errorf("member: begin: %w", err)
	}
	defer tx.Rollback()

	var kind, projects string
	var role, inviteMember sql.NullString
	err = tx.QueryRowContext(ctx, `UPDATE invites SET used_at = used_at WHERE id = ? AND used_at IS NOT NULL
		RETURNING kind, role, member_id, project_ids`, inviteID).Scan(&kind, &role, &inviteMember, &projects)
	if errors.Is(err, sql.ErrNoRows) {
		return created{}, errInviteGone
	} else if err != nil {
		return created{}, fmt.Errorf("member: read invite: %w", err)
	}
	var known int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE noise_pubkey = ?`, noiseKey).Scan(&known); err != nil {
		return created{}, fmt.Errorf("member: noise key: %w", err)
	}
	if known > 0 {
		return created{}, errKnownKey
	}

	now := s.clk.Now().UnixMilli()
	c := created{deviceID: s.ids.ULID(), projects: []string{}}
	switch kind {
	case "owner", "member":
		c.newMember, c.memberID, c.role = true, s.ids.ULID(), role.String
		if kind == "owner" {
			c.role = "owner"
		}
		c.display = p.DeviceName
		if p.DisplayName != nil {
			c.display = *p.DisplayName
		}
		if n := utf8.RuneCountInString(c.display); n < 1 || n > 64 {
			return created{}, errBadName
		}
		if err := json.Unmarshal([]byte(projects), &c.projects); err != nil {
			return created{}, fmt.Errorf("member: invite project ids: %w", err)
		}
		if c.role != "member" && c.role != "viewer" { // project_access holds rows only for members and viewers
			c.projects = []string{}
		}
		if err := s.checkNewMember(ctx, tx, c.role); err != nil {
			return created{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, ?)`,
			c.memberID, c.display, c.role, now); err != nil {
			return created{}, fmt.Errorf("member: insert member: %w", err)
		}
		for _, pid := range c.projects {
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, pid, c.memberID); err != nil {
				return created{}, fmt.Errorf("member: insert project access: %w", err)
			}
		}
	case "device":
		c.memberID = inviteMember.String
		err := tx.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ? AND removed_at IS NULL`, c.memberID).Scan(&c.role)
		if errors.Is(err, sql.ErrNoRows) {
			return created{}, errInviteGone
		} else if err != nil {
			return created{}, fmt.Errorf("member: read member: %w", err)
		}
	default:
		return created{}, fmt.Errorf("member: invite kind %q", kind)
	}
	var devices int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`, c.memberID).Scan(&devices); err != nil {
		return created{}, fmt.Errorf("member: count devices: %w", err)
	}
	if devices >= maxDevices {
		return created{}, errDevices
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, c.deviceID, c.memberID, p.DeviceName, p.Platform, noiseKey, sign, proof, now); err != nil {
		return created{}, fmt.Errorf("member: insert device: %w", err)
	}
	c.cert, err = s.srv.IssueCertificate(identity.Device{ID: c.deviceID, NoisePublic: noiseKey, SignPublic: sign, ProofPublic: proof})
	if err != nil {
		return created{}, fmt.Errorf("member: device certificate: %w", err)
	}
	if err := s.recordTx(ctx, tx, audit.Entry{MemberID: c.memberID, DeviceID: c.deviceID, Action: "device.pair", Target: p.DeviceName}); err != nil {
		return created{}, err
	}
	if err := tx.Commit(); err != nil {
		return created{}, fmt.Errorf("member: commit: %w", err)
	}
	return c, nil
}

// checkNewMember refuses a second active owner and a member beyond the limit.
func (s *Service) checkNewMember(ctx context.Context, tx *sql.Tx, role string) error {
	var active, owners int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE role = 'owner') FROM members WHERE removed_at IS NULL`).
		Scan(&active, &owners); err != nil {
		return fmt.Errorf("member: count members: %w", err)
	}
	if role == "owner" && owners > 0 {
		return errOwnerExists
	}
	if active >= maxMembers {
		return errMembers
	}
	return nil
}

// undo removes what a pair.complete stored when its connection could not be promoted,
// so the failed call leaves no rows. That includes its audit entry: the pairing never
// completed.
func (s *Service) undo(ctx context.Context, c created) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, c.deviceID)
		if err == nil && c.newMember {
			if _, err = tx.ExecContext(ctx, `DELETE FROM project_access WHERE member_id = ?`, c.memberID); err == nil {
				_, err = tx.ExecContext(ctx, `DELETE FROM members WHERE id = ?`, c.memberID)
			}
		}
		if err == nil {
			// The device id is new in this call, so this matches its own entry only.
			_, err = tx.ExecContext(ctx, `DELETE FROM audit_log WHERE action = 'device.pair' AND device_id = ?`, c.deviceID)
		}
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		s.log.Error("pair.complete: could not remove the rows of an unpromoted pairing", "device_id", c.deviceID, "error_type", fmt.Sprintf("%T", err))
	}
}

// ProofPublicKey returns the P-256 SPKI proof key of an active device, for the proof
// checker (PROTOCOL 6.3).
func (s *Service) ProofPublicKey(ctx context.Context, deviceID string) ([]byte, error) {
	var key []byte
	err := s.db.QueryRowContext(ctx, `SELECT d.proof_pubkey FROM devices d JOIN members m ON m.id = d.member_id
		WHERE d.id = ? AND d.revoked_at IS NULL AND m.removed_at IS NULL`, deviceID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoDevice
	}
	return key, err
}
