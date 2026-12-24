package member

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

// CtlTransfer is the control command that hands the server to another member. It is served
// only on the local control channel, never over RPC.
const CtlTransfer = "owner.transfer"

// TransferParams is what CtlTransfer takes: the member who becomes the owner, by id or
// display name, and that member's display name typed again.
type TransferParams struct {
	Member  string `json:"member"`
	Confirm string `json:"confirm"`
}

var (
	errNoMember      = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This member does not exist."}
	errNoOwner       = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This server has no owner yet."}
	errAlreadyOwner  = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This member is already the owner."}
	errAmbiguousName = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "More than one member has this name. Use the member id."}
	errNotConfirmed  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The name typed again does not match the member's name."}
)

type updateParams struct {
	MemberID   string    `json:"member_id"`
	Role       *string   `json:"role"`
	ProjectIDs *[]string `json:"project_ids"`
}

// MemberUpdate is member.update (admin and above): a member's role, project access or both.
// A change closes the member's connections, so nothing that was allowed before stays open.
func (s *Service) MemberUpdate(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p updateParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, fmt.Errorf("member: member.update params: %w", err)
	}
	ev, changed, err := s.update(ctx, c, p)
	if err != nil {
		return nil, err
	}
	if changed {
		s.log.Info("member changed", "member_id", ev.MemberID, "role", ev.Role)
		s.apply(context.WithoutCancel(ctx), ev)
	}
	return struct{}{}, nil
}

// update stores the role and the project access of one member in one transaction. changed is
// false when both are as they were, and then nothing is written.
func (s *Service) update(ctx context.Context, c rpc.Caller, p updateParams) (ev MemberUpdated, changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ev, false, fmt.Errorf("member: begin: %w", err)
	}
	defer tx.Rollback()

	// The first statement writes, so it takes the database write lock at once.
	var was, name string
	err = tx.QueryRowContext(ctx, `UPDATE members SET role = role WHERE id = ? AND removed_at IS NULL
		RETURNING role, display_name`, p.MemberID).Scan(&was, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return ev, false, errNoMember
	} else if err != nil {
		return ev, false, fmt.Errorf("member: read member: %w", err)
	}
	// The caller's role as it is now, not as it was when the connection was made.
	var by string
	err = tx.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ? AND removed_at IS NULL`, c.MemberID()).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		return ev, false, errDenied
	} else if err != nil {
		return ev, false, fmt.Errorf("member: read the calling member: %w", err)
	}
	if by != "owner" && by != "admin" {
		return ev, false, errDenied
	}
	role := was
	if p.Role != nil {
		role = *p.Role
	}
	// The owner changes only by CtlTransfer. Owner is the one role above an admin, so this
	// also keeps everyone from raising themselves.
	if was == "owner" || role == "owner" {
		return ev, false, errDenied
	}

	before, err := accessTx(ctx, tx, p.MemberID)
	if err != nil {
		return ev, false, err
	}
	after := before
	if p.ProjectIDs != nil {
		after = slices.Clone(*p.ProjectIDs)
		slices.Sort(after)
		after = slices.Compact(after)
	}
	if role != "member" && role != "viewer" { // project_access holds rows only for members and viewers
		if p.ProjectIDs != nil && len(after) > 0 {
			return ev, false, errAdminProjects
		}
		after = []string{}
	}
	ev = MemberUpdated{MemberID: p.MemberID, DisplayName: name, Role: role, ProjectIDs: append([]string{}, after...)}
	if role == was && slices.Equal(before, after) {
		return ev, false, nil
	}
	if p.ProjectIDs != nil {
		for _, pid := range after {
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, pid).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return ev, false, errNoProject
			} else if err != nil {
				return ev, false, fmt.Errorf("member: read project: %w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE members SET role = ? WHERE id = ?`, role, p.MemberID); err != nil {
		return ev, false, fmt.Errorf("member: change role: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_access WHERE member_id = ?`, p.MemberID); err != nil {
		return ev, false, fmt.Errorf("member: change project access: %w", err)
	}
	for _, pid := range after {
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, pid, p.MemberID); err != nil {
			return ev, false, fmt.Errorf("member: change project access: %w", err)
		}
	}
	if err := s.recordTx(ctx, tx, audit.Entry{MemberID: c.MemberID(), DeviceID: c.DeviceID(), Action: "member.update", Target: name,
		Detail: map[string]string{"role": role, "projects": fmt.Sprint(len(after))}}); err != nil {
		return ev, false, err
	}
	if err := tx.Commit(); err != nil {
		return ev, false, fmt.Errorf("member: commit: %w", err)
	}
	return ev, true, nil
}

// apply announces a committed change of a member and then closes the connections of each of
// their devices, which connect again with the new rights. The change stands when the devices
// cannot be read; that is logged.
func (s *Service) apply(ctx context.Context, ev MemberUpdated) {
	if s.n != nil {
		s.n.Notify(ctx, "member.updated", ev, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: ev.MemberID})
	}
	if s.conns == nil {
		return
	}
	devices, err := s.activeDevices(ctx, ev.MemberID)
	if err != nil {
		s.log.Error("connections of a changed member not closed", "member_id", ev.MemberID, "error_type", fmt.Sprintf("%T", err))
		return
	}
	for _, id := range devices {
		s.conns.CloseDeviceAfterFlush(ctx, id, revokeFlush)
	}
}

func (s *Service) activeDevices(ctx context.Context, memberID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM devices WHERE member_id = ? AND revoked_at IS NULL`, memberID)
	if err != nil {
		return nil, fmt.Errorf("member: list devices: %w", err)
	}
	return ids(rows)
}

// removalKey starts the meta key of a removal that is not finished; the member id follows.
const removalKey = "member_removal:"

// removal is what the first step of a removal stored.
type removal struct {
	member  MemberUpdated
	by      string // the display name of the member who removed them
	devices []string
}

// MemberRemove is member.remove (admin and above): the member leaves the server. The call
// succeeds once the member is marked removed and their devices are revoked; a later step
// that fails is tried again by FinishRemovals.
func (s *Service) MemberRemove(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		MemberID string `json:"member_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, fmt.Errorf("member: member.remove params: %w", err)
	}
	r, err := s.markRemoved(ctx, c, p.MemberID)
	if err != nil {
		return nil, err
	}
	s.log.Info("member removed", "member_id", p.MemberID)

	// The calling connection may close: what is started here is finished.
	ctx = context.WithoutCancel(ctx)
	if s.n != nil {
		s.n.Notify(ctx, "member.updated", r.member, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: p.MemberID})
		for _, d := range r.devices {
			s.n.Notify(ctx, "device.revoked", deviceRevoked{DeviceID: d, MemberID: p.MemberID, By: r.by},
				rpc.Audience{Kind: rpc.AudienceDeviceAndAdmins, DeviceID: d})
		}
	}
	if s.conns != nil {
		for _, d := range r.devices {
			s.conns.CloseDeviceAfterFlush(ctx, d, revokeFlush)
		}
	}
	// Each step that fails is logged there, and the removal stays pending.
	_ = s.finishRemoval(ctx, p.MemberID)
	return struct{}{}, nil
}

// markRemoved marks the member removed, revokes their devices, takes their project access
// and stores the audit entry and the pending removal, all in one transaction.
func (s *Service) markRemoved(ctx context.Context, c rpc.Caller, memberID string) (removal, error) {
	var r removal
	if memberID == c.MemberID() {
		return r, errDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, fmt.Errorf("member: begin: %w", err)
	}
	defer tx.Rollback()

	now := s.clk.Now().UnixMilli()
	var role, name string
	err = tx.QueryRowContext(ctx, `UPDATE members SET removed_at = ? WHERE id = ? AND removed_at IS NULL
		RETURNING role, display_name`, now, memberID).Scan(&role, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errNoMember
	} else if err != nil {
		return r, fmt.Errorf("member: mark removed: %w", err)
	}
	var by string
	err = tx.QueryRowContext(ctx, `SELECT role, display_name FROM members WHERE id = ? AND removed_at IS NULL`,
		c.MemberID()).Scan(&by, &r.by)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errDenied
	} else if err != nil {
		return r, fmt.Errorf("member: read the calling member: %w", err)
	}
	if (by != "owner" && by != "admin") || role == "owner" {
		return r, errDenied
	}
	rows, err := tx.QueryContext(ctx, `UPDATE devices SET revoked_at = ? WHERE member_id = ? AND revoked_at IS NULL
		RETURNING id`, now, memberID)
	if err != nil {
		return r, fmt.Errorf("member: revoke devices: %w", err)
	}
	if r.devices, err = ids(rows); err != nil {
		return r, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_access WHERE member_id = ?`, memberID); err != nil {
		return r, fmt.Errorf("member: remove project access: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, '') ON CONFLICT (key) DO NOTHING`,
		removalKey+memberID); err != nil {
		return r, fmt.Errorf("member: record the removal: %w", err)
	}
	if err := s.recordTx(ctx, tx, audit.Entry{MemberID: c.MemberID(), DeviceID: c.DeviceID(), Action: "member.remove", Target: name,
		Detail: map[string]string{"devices": fmt.Sprint(len(r.devices))}}); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, fmt.Errorf("member: commit: %w", err)
	}
	r.member = MemberUpdated{MemberID: memberID, DisplayName: name, Role: role, ProjectIDs: []string{}, Removed: true}
	return r, nil
}

// FinishRemovals finishes every removal that an earlier run left unfinished. It is for the
// start of the daemon, once the OnRemoved functions are added.
func (s *Service) FinishRemovals(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT substr(key, ?) FROM meta WHERE substr(key, 1, ?) = ?`,
		len(removalKey)+1, len(removalKey), removalKey)
	if err != nil {
		return fmt.Errorf("member: read the pending removals: %w", err)
	}
	pending, err := ids(rows)
	if err != nil {
		return err
	}
	var errs []error
	for _, memberID := range pending {
		errs = append(errs, s.finishRemoval(ctx, memberID))
	}
	return errors.Join(errs...)
}

var errStillRunning = errors.New("member: something of a removed member is still running")

// finishRemoval does everything that follows the mark of a removal. Every step can be done
// again, a failed one does not stop the others, and the removal stays pending until all of
// them have succeeded.
func (s *Service) finishRemoval(ctx context.Context, memberID string) error {
	// Nothing of a member who is still here is ever deleted.
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM members WHERE id = ? AND removed_at IS NOT NULL`, memberID).Scan(&one); err != nil {
		s.log.Warn("removal not finished", "member_id", memberID, "step", "read the member", "error_type", fmt.Sprintf("%T", err))
		return fmt.Errorf("member: read the removed member: %w", err)
	}
	var errs []error
	step := func(name string, err error) {
		if err != nil {
			s.log.Warn("removal not finished", "member_id", memberID, "step", name, "error_type", fmt.Sprintf("%T", err))
			errs = append(errs, fmt.Errorf("member: %s: %w", name, err))
		}
	}
	step("delete the push registrations", s.deletePush(ctx, memberID))

	s.runRemoved(ctx, memberID)
	left, err := s.leftRunning(ctx, memberID)
	if err == nil && left > 0 {
		// A request that was already in progress may have started something.
		s.runRemoved(ctx, memberID)
		left, err = s.leftRunning(ctx, memberID)
	}
	if err == nil && left > 0 {
		err = errStillRunning
	}
	step("end what is running", err)

	_, err = s.db.ExecContext(ctx, `DELETE FROM secrets WHERE scope = 'member' AND scope_id = ?`, memberID)
	step("delete the vault values", err)
	step("delete the member folder", s.removeFolder(memberID))

	if len(errs) == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, removalKey+memberID)
		step("close the removal", err)
	}
	return errors.Join(errs...)
}

// leftRunning counts the sessions, services and terminals of the member that have not
// ended. Agent and service terminals belong to the first two.
func (s *Service) leftRunning(ctx context.Context, memberID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sessions WHERE member_id = ? AND state NOT IN ('ended', 'failed')) +
		(SELECT count(*) FROM services s JOIN terminals t ON t.id = s.terminal_id WHERE t.member_id = ? AND s.state = 'running') +
		(SELECT count(*) FROM terminals WHERE member_id = ? AND state = 'running' AND kind IN ('shell', 'login', 'action'))`,
		memberID, memberID, memberID).Scan(&n)
	return n, err
}

// deletePush asks the push registrar to delete the registrations of the member's devices
// and forgets each one it deleted. Without a registrar there is nothing to ask.
func (s *Service) deletePush(ctx context.Context, memberID string) error {
	if s.push == nil {
		return nil
	}
	reg, ok := s.push()
	if !ok {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT push_reg_id FROM devices WHERE member_id = ? AND push_reg_id IS NOT NULL`, memberID)
	if err != nil {
		return err
	}
	regs, err := ids(rows)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range regs {
		if err := reg.Delete(ctx, r); err != nil {
			errs = append(errs, err)
			continue
		}
		_, err := s.db.ExecContext(ctx, `UPDATE devices SET push_reg_id = NULL WHERE member_id = ? AND push_reg_id = ?`, memberID, r)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

var errFolder = errors.New("member: no data folder or not a member id")

// removeFolder deletes <data folder>/members/<member id>, the folder integration.MemberDir
// names. A folder that does not exist is not an error.
func (s *Service) removeFolder(memberID string) error {
	// An empty part would name members/ or the data folder itself.
	if s.dataDir == "" || !id.Valid(memberID) {
		return errFolder
	}
	return os.RemoveAll(filepath.Join(s.dataDir, "members", memberID))
}

// CtlOwnerTransfer answers CtlTransfer.
func (s *Service) CtlOwnerTransfer(ctx context.Context, raw json.RawMessage) (any, error) {
	var p TransferParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &ctl.Error{Code: "invalid_argument", Message: "The request is not valid."}
	}
	old, next, err := s.transfer(ctx, p)
	if e, ok := errors.AsType[*rpc.Error](err); ok {
		return nil, &ctl.Error{Code: e.DataCode, Message: e.Message}
	} else if err != nil {
		return nil, err
	}
	s.log.Info("ownership transferred", "member_id", next.MemberID, "previous_owner_id", old.MemberID)
	ctx = context.WithoutCancel(ctx)
	s.apply(ctx, old)
	s.apply(ctx, next)
	return struct{}{}, nil
}

// transfer makes the member p names the owner and the owner an admin, in one transaction. It
// returns both as they are afterwards. The audit entry names the old owner as the member who
// did it: the command has no device.
func (s *Service) transfer(ctx context.Context, p TransferParams) (old, next MemberUpdated, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return old, next, fmt.Errorf("member: begin: %w", err)
	}
	defer tx.Rollback()

	// The old owner goes first: there is never a second one (the one_owner index).
	old = MemberUpdated{Role: "admin", ProjectIDs: []string{}}
	err = tx.QueryRowContext(ctx, `UPDATE members SET role = 'admin' WHERE role = 'owner' AND removed_at IS NULL
		RETURNING id, display_name`).Scan(&old.MemberID, &old.DisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return old, next, errNoOwner
	} else if err != nil {
		return old, next, fmt.Errorf("member: change the owner: %w", err)
	}

	next = MemberUpdated{Role: "owner", ProjectIDs: []string{}}
	next.MemberID, next.DisplayName, err = findMember(ctx, tx, p.Member)
	if err != nil {
		return old, next, err
	}
	if next.MemberID == old.MemberID {
		return old, next, errAlreadyOwner
	}
	if p.Confirm != next.DisplayName {
		return old, next, errNotConfirmed
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_access WHERE member_id = ?`, next.MemberID); err != nil {
		return old, next, fmt.Errorf("member: change project access: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE members SET role = 'owner' WHERE id = ?`, next.MemberID); err != nil {
		return old, next, fmt.Errorf("member: change the owner: %w", err)
	}
	if err := s.recordTx(ctx, tx, audit.Entry{MemberID: old.MemberID, Action: "owner.transfer", Target: next.DisplayName,
		Detail: map[string]string{"previous_owner": old.DisplayName}}); err != nil {
		return old, next, err
	}
	if err := tx.Commit(); err != nil {
		return old, next, fmt.Errorf("member: commit: %w", err)
	}
	return old, next, nil
}

// findMember returns the active member whose id is who, or else the only one with that
// display name.
func findMember(ctx context.Context, tx *sql.Tx, who string) (id, name string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT id, display_name FROM members WHERE id = ? AND removed_at IS NULL`, who).Scan(&id, &name)
	if err == nil {
		return id, name, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("member: read member: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM members WHERE display_name = ? AND removed_at IS NULL`, who)
	if err != nil {
		return "", "", fmt.Errorf("member: read member: %w", err)
	}
	found, err := ids(rows)
	switch {
	case err != nil:
		return "", "", err
	case len(found) == 0:
		return "", "", errNoMember
	case len(found) > 1:
		return "", "", errAmbiguousName
	}
	return found[0], who, nil
}

// ids reads and closes rows of one id column. It never returns nil without an error.
func ids(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("member: read ids: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("member: read ids: %w", err)
	}
	return out, nil
}
