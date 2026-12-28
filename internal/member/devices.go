package member

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/rpc"
)

// revokeFlush bounds how long a revoke waits for the device's connections to write
// device.revoked before they close (PAIR-EDGES: event then close); a connection that
// accepts no more bytes is closed once it has passed.
const revokeFlush = 2 * time.Second

const maxPairingString = 1024 // PROTOCOL 2.5 QR size limit

var (
	errDenied        = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "This is not allowed for this device."}
	errAdminProjects = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Project access is only for the member and viewer roles."}
	errNoProject     = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "A project in the list does not exist."}
	errNoEndpoint    = errors.New("member: the pairing string needs a relay or a direct endpoint")
	errLongPairing   = errors.New("member: the pairing string is longer than 1,024 bytes")
)

// callerOf is the paired device calling req; the router already checked its role.
func callerOf(req *rpc.Request) (rpc.Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.Pairing() {
		return nil, errDenied
	}
	return c, nil
}

type inviteResult struct {
	InviteURI string `json:"invite_uri"`
	ExpiresAt int64  `json:"expires_at"`
}

// invite stores r and returns its pairing string. The plaintext token lives only in the
// answer; an invite whose pairing string cannot be built, or whose audit entry (nil for
// none) cannot be written, is deleted again.
func (s *Service) invite(ctx context.Context, r invite.Request, limit error, entry *audit.Entry) (any, error) {
	c, err := s.inv.Create(ctx, r)
	if errors.Is(err, invite.ErrLimit) {
		return nil, limit
	} else if err != nil {
		return nil, err
	}
	uri, err := s.link(c.Token)
	if err == nil && entry != nil {
		err = s.record(ctx, *entry)
	}
	if err != nil {
		return nil, errors.Join(err, s.inv.Revoke(context.WithoutCancel(ctx), c.ID))
	}
	return inviteResult{InviteURI: uri, ExpiresAt: c.ExpiresAt.UnixMilli()}, nil
}

// DeviceInvite is device.invite: a 5-minute pairing string for another device of the
// calling member; resource_exhausted at 10 active devices.
func (s *Service) DeviceInvite(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	return s.invite(ctx, invite.Request{Kind: invite.KindDevice, MemberID: c.MemberID(), CreatedBy: c.MemberID()}, errDevices, nil)
}

// MemberInvite is member.invite (admin and above): a 24-hour pairing string for a new
// member. Owner is not an invite role (schema); project_ids are only for member and
// viewer and must name existing projects; resource_exhausted at 25 active members.
func (s *Service) MemberInvite(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		Role       string   `json:"role"`
		ProjectIDs []string `json:"project_ids"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, fmt.Errorf("member: member.invite params: %w", err)
	}
	slices.Sort(p.ProjectIDs)
	p.ProjectIDs = slices.Compact(p.ProjectIDs)
	if p.Role != "member" && p.Role != "viewer" && len(p.ProjectIDs) > 0 {
		return nil, errAdminProjects
	}
	for _, pid := range p.ProjectIDs {
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, pid).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNoProject
		} else if err != nil {
			return nil, fmt.Errorf("member: read project: %w", err)
		}
	}
	return s.invite(ctx, invite.Request{Kind: invite.KindMember, Role: p.Role, ProjectIDs: p.ProjectIDs, CreatedBy: c.MemberID()}, errMembers,
		&audit.Entry{MemberID: c.MemberID(), DeviceID: c.DeviceID(), Action: "member.invite", Target: p.Role})
}

type listedDevice struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Platform   string  `json:"platform"`
	AppVersion *string `json:"app_version"`
	CreatedAt  int64   `json:"created_at"`
	LastSeenAt *int64  `json:"last_seen_at"`
	Current    bool    `json:"current"`
}

// DeviceList is device.list: the calling member's active devices, the calling one
// flagged current. The table knows when a device connected; one that is connected is seen now.
func (s *Service) DeviceList(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, platform, app_version, created_at, last_seen_at FROM devices
		WHERE member_id = ? AND revoked_at IS NULL ORDER BY created_at, id`, c.MemberID())
	if err != nil {
		return nil, fmt.Errorf("member: list devices: %w", err)
	}
	defer rows.Close()
	online := map[string]bool{}
	if s.conns != nil {
		online = s.conns.Online()
	}
	now := s.clk.Now().UnixMilli()
	out := []listedDevice{}
	for rows.Next() {
		var d listedDevice
		if err := rows.Scan(&d.ID, &d.Name, &d.Platform, &d.AppVersion, &d.CreatedAt, &d.LastSeenAt); err != nil {
			return nil, fmt.Errorf("member: list devices: %w", err)
		}
		d.Current = d.ID == c.DeviceID()
		if online[d.ID] {
			d.LastSeenAt = &now
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("member: list devices: %w", err)
	}
	return map[string]any{"devices": out}, nil
}

type listedMember struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	Devices     int      `json:"devices"`
	GitName     *string  `json:"git_name"`
	GitEmail    *string  `json:"git_email"`
	CreatedAt   int64    `json:"created_at"`
	ProjectIDs  []string `json:"project_ids"`
}

// MemberList is member.list (admin and above): every active member with its count of
// active devices and its project access.
func (s *Service) MemberList(ctx context.Context, _ *rpc.Request) (any, error) {
	access := map[string][]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT member_id, project_id FROM project_access ORDER BY project_id`)
	if err != nil {
		return nil, fmt.Errorf("member: list project access: %w", err)
	}
	for rows.Next() {
		var m, p string
		if err := rows.Scan(&m, &p); err != nil {
			rows.Close()
			return nil, fmt.Errorf("member: list project access: %w", err)
		}
		access[m] = append(access[m], p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("member: list project access: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `SELECT m.id, m.display_name, m.role, m.git_name, m.git_email, m.created_at,
		(SELECT count(*) FROM devices d WHERE d.member_id = m.id AND d.revoked_at IS NULL)
		FROM members m WHERE m.removed_at IS NULL ORDER BY m.created_at, m.id`)
	if err != nil {
		return nil, fmt.Errorf("member: list members: %w", err)
	}
	defer rows.Close()
	out := []listedMember{}
	for rows.Next() {
		var m listedMember
		if err := rows.Scan(&m.ID, &m.DisplayName, &m.Role, &m.GitName, &m.GitEmail, &m.CreatedAt, &m.Devices); err != nil {
			return nil, fmt.Errorf("member: list members: %w", err)
		}
		m.ProjectIDs = append([]string{}, access[m.ID]...)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("member: list members: %w", err)
	}
	return map[string]any{"members": out}, nil
}

// DeviceMember returns the member of an active device, for the rpc.OwnDevice guard of
// device.revoke; an unknown or revoked device is an error, so the guard denies.
func (s *Service) DeviceMember(ctx context.Context, deviceID string) (string, error) {
	var m string
	err := s.db.QueryRowContext(ctx, `SELECT member_id FROM devices WHERE id = ? AND revoked_at IS NULL`, deviceID).Scan(&m)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoDevice
	}
	return m, err
}

// DeviceRevoke is device.revoke. The rpc.OwnDevice guard has already limited it to the
// calling member's own devices, the calling device included (PAIR-EDGES).
func (s *Service) DeviceRevoke(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		DeviceID string `json:"device_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, fmt.Errorf("member: device.revoke params: %w", err)
	}
	if err := s.revoke(ctx, p.DeviceID, c.MemberID(), c.DeviceID()); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

type deviceRevoked struct {
	DeviceID string `json:"device_id"`
	MemberID string `json:"member_id"`
	By       string `json:"by"`
}

// Revoke revokes an active device on behalf of member by, who must exist: it stores
// revoked_at with the device.revoke audit entry, sends device.revoked to the device and the
// admins, then closes every live connection of the device before it returns, and asks the
// push registrar to delete the device's push registration. An unknown or already revoked
// device is permission_denied. Callers check that by may revoke the device.
func (s *Service) Revoke(ctx context.Context, deviceID, by string) error {
	return s.revoke(ctx, deviceID, by, "")
}

// revoke is Revoke; byDevice is the device by acts from, "" when there is none.
func (s *Service) revoke(ctx context.Context, deviceID, by, byDevice string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("member: begin: %w", err)
	}
	defer tx.Rollback()
	var ev deviceRevoked
	var name string
	var pushReg sql.NullString
	err = tx.QueryRowContext(ctx, `UPDATE devices SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL
		RETURNING id, member_id, name, push_reg_id`, s.clk.Now().UnixMilli(), deviceID).Scan(&ev.DeviceID, &ev.MemberID, &name, &pushReg)
	if errors.Is(err, sql.ErrNoRows) {
		return errDenied
	} else if err != nil {
		return fmt.Errorf("member: revoke device: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT display_name FROM members WHERE id = ?`, by).Scan(&ev.By); err != nil {
		return fmt.Errorf("member: read the revoking member: %w", err)
	}
	if err := s.recordTx(ctx, tx, audit.Entry{MemberID: by, DeviceID: byDevice, Action: "device.revoke", Target: name}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("member: commit: %w", err)
	}
	s.log.Info("device revoked", "device_id", ev.DeviceID, "member_id", ev.MemberID)

	if s.n != nil {
		s.n.Notify(ctx, "device.revoked", ev, rpc.Audience{Kind: rpc.AudienceDeviceAndAdmins, DeviceID: ev.DeviceID})
	}
	if s.conns != nil {
		// The calling connection may be one of those closed: the flush outlives its context.
		s.conns.CloseDeviceAfterFlush(context.WithoutCancel(ctx), ev.DeviceID, revokeFlush)
	}
	if pushReg.Valid && s.push != nil {
		if reg, ok := s.push(); ok {
			// The calling connection may be the one just closed: the delete outlives it.
			if err := reg.Delete(context.WithoutCancel(ctx), pushReg.String); err != nil {
				s.log.Warn("push registration not deleted", "device_id", ev.DeviceID, "error_type", fmt.Sprintf("%T", err))
			}
		}
	}
	return nil
}

// PairingURI builds the PROTOCOL 2.5 pairing string of token. It carries the one-time
// pairing secret: show it, never log it.
func PairingURI(token string, noisePub, signPub []byte, name string, relays []string, direct string) (string, error) {
	if len(relays) == 0 && direct == "" {
		return "", errNoEndpoint
	}
	var b strings.Builder
	b.WriteString(brand.URLScheme + "://pair?token=" + escape(token))
	b.WriteString("&noise=" + base64.RawURLEncoding.EncodeToString(noisePub))
	b.WriteString("&sign=" + base64.RawURLEncoding.EncodeToString(signPub))
	b.WriteString("&name=" + escape(name))
	for _, r := range relays {
		b.WriteString("&relay=" + escape(r))
	}
	if direct != "" {
		b.WriteString("&direct=" + escape(direct))
	}
	if b.Len() > maxPairingString {
		return "", errLongPairing
	}
	return b.String(), nil
}

// escape percent-encodes every byte outside A-Z a-z 0-9 - . _ ~ with uppercase hex
// (PROTOCOL 2.5, RFC 3986), so a space is %20, never +.
func escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}
