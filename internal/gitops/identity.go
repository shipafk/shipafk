package gitops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
)

// noreplyDomain comes between the member id and the server id in the email of a member
// who has set none.
const noreplyDomain = "@users.noreply."

// nameCrud are the characters git drops from the ends of a name. A name of nothing else is
// empty to git, which then refuses the commit.
const nameCrud = " .,:;<>\"\\'"

var (
	errProfileParams = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
	errProfileName   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Enter a name that git can use."}
	errProfileEmail  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Enter an email address."}
	errProfileMember = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This member does not exist."}
)

// profile is the params of member.profile.set and the result of both profile methods.
type profile struct {
	Name  *string `json:"git_name"`
	Email *string `json:"git_email"`
}

// memberRunner is the cached runner of one member with the environment it was built from.
type memberRunner struct {
	env    map[string]string
	runner *git.Runner
}

// Identity returns the name and email of the member's commits: what the member has set, or
// else their display name and an address made of the member and server ids.
func (s *Service) Identity(ctx context.Context, memberID string) (name, email string, err error) {
	var display string
	var gitName, gitEmail sql.NullString
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT display_name, git_name, git_email FROM members WHERE id = ?`, memberID).
		Scan(&display, &gitName, &gitEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errProfileMember
	}
	if err != nil {
		return "", "", fmt.Errorf("gitops: read the identity: %w", err)
	}
	name = cleanName(gitName.String)
	if name == "" {
		name = cleanName(display)
	}
	if name == "" {
		name = memberID
	}
	email = strings.TrimSpace(gitEmail.String)
	if email == "" {
		var serverID string
		if err := s.cfg.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'server_id'`).Scan(&serverID); err != nil {
			return "", "", fmt.Errorf("gitops: read the server id: %w", err)
		}
		email = memberID + noreplyDomain + serverID
	}
	return name, email, nil
}

// cleanName returns name without angle brackets, control characters and outer spaces, and
// "" when nothing is left that git accepts as a name.
func cleanName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	if strings.Trim(name, nameCrud) == "" {
		return ""
	}
	return name
}

// Runner returns a git runner that carries the member's GitHub credential helper. Its
// credential environment is the GitHub integration's variables of that member and nothing
// else, and none for a member who has not connected GitHub. No helper of the machine or of
// a repository is asked: the runner resets them before the integration's own.
//
// There is one runner per member. It is replaced as soon as the member's integration gives
// other variables.
func (s *Service) Runner(ctx context.Context, memberID string) (*git.Runner, error) {
	env, err := s.cfg.Env(ctx, memberID)
	if err != nil {
		return nil, fmt.Errorf("gitops: the GitHub environment: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.runners[memberID]; ok && maps.Equal(c.env, env) {
		return c.runner, nil
	}
	env = maps.Clone(env)
	opts := s.cfg.Git
	opts.CredentialEnv = env
	runner, err := git.New(opts)
	if err != nil {
		delete(s.runners, memberID)
		return nil, err
	}
	s.runners[memberID] = memberRunner{env: env, runner: runner}
	return runner, nil
}

// profileGet serves member.profile.get.
func (s *Service) profileGet(ctx context.Context, req *rpc.Request) (any, error) {
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errProfileParams
	}
	var p profile
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT git_name, git_email FROM members WHERE id = ? AND removed_at IS NULL`,
		caller.MemberID()).Scan(&p.Name, &p.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errProfileMember
	}
	if err != nil {
		return nil, fmt.Errorf("gitops: read the profile: %w", err)
	}
	return p, nil
}

// profileSet serves member.profile.set.
func (s *Service) profileSet(ctx context.Context, req *rpc.Request) (any, error) {
	var p profile
	caller, ok := req.Principal.(rpc.Caller)
	if !ok || json.Unmarshal(req.Params, &p) != nil || p.Name == nil || p.Email == nil {
		return nil, errProfileParams
	}
	name, email := strings.TrimSpace(*p.Name), strings.TrimSpace(*p.Email)
	if name == "" || cleanName(name) != name {
		return nil, errProfileName
	}
	if email == "" {
		return nil, errProfileEmail
	}
	id := caller.MemberID()

	// The projects are read first, so nothing can fail after the profile is stored.
	projects, err := s.memberProjects(ctx, id)
	if err != nil {
		return nil, err
	}
	event := member.MemberUpdated{MemberID: id, ProjectIDs: projects}
	err = s.cfg.DB.QueryRowContext(ctx, `UPDATE members SET git_name = ?, git_email = ?
		WHERE id = ? AND removed_at IS NULL RETURNING display_name, role`, name, email, id).
		Scan(&event.DisplayName, &event.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errProfileMember
	}
	if err != nil {
		return nil, fmt.Errorf("gitops: store the profile: %w", err)
	}
	s.cfg.Notifier.Notify(ctx, "member.updated", event, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: id})
	return profile{Name: &name, Email: &email}, nil
}

// memberProjects lists the projects a member may open, as member.updated carries them: empty
// for the owner and admins, who have no rows.
func (s *Service) memberProjects(ctx context.Context, memberID string) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT project_id FROM project_access WHERE member_id = ? ORDER BY project_id`, memberID)
	if err != nil {
		return nil, fmt.Errorf("gitops: read the project access: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			return nil, fmt.Errorf("gitops: read the project access: %w", err)
		}
		out = append(out, projectID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gitops: read the project access: %w", err)
	}
	return out, nil
}
