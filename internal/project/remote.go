package project

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/git"
)

// remoteTimeout bounds one look at the origin of a checkout.
const remoteTimeout = 10 * time.Second

// origin is the address of the remote "origin" of the checkout dir, without a password; it is
// empty when there is none or when it is not an address on a network. The repository's own
// configuration is read only when a member adds the project or chooses pull requests for it,
// and once for a project that was added before this was recorded. In between the record
// counts, because anything that works in the folder can change that configuration.
func (s *Service) origin(ctx context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	res, err := s.cfg.Git.Run(ctx, git.Cmd{
		Dir: dir, Sub: "config", ReadOnly: true, Args: []string{"--local", "--get", "remote.origin.url"},
	})
	if err != nil {
		return ""
	}
	return remoteAddress(strings.TrimSpace(string(res.Stdout)))
}

// remoteAddress is raw as it may be kept and shown: no password, and nothing that git would
// refuse to clone.
func remoteAddress(raw string) string {
	if len(raw) > 2048 {
		return ""
	}
	raw = stripUserinfo(raw)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if _, has := u.User.Password(); has {
			u.User = url.User(u.User.Username())
			raw = u.String()
		}
	}
	if git.ValidateURL(raw) != nil {
		return ""
	}
	return raw
}

// recordOrigin reads the origin of the project again. A project without one keeps what is
// recorded.
func (s *Service) recordOrigin(ctx context.Context, projectID string) error {
	var dir string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir); err != nil {
		return err
	}
	remote := s.origin(ctx, dir)
	if remote == "" {
		return nil
	}
	_, err := s.cfg.DB.ExecContext(ctx, `UPDATE projects SET remote_url = ? WHERE id = ?`, remote, projectID)
	return err
}

// FillRemotes records the origin of every project that has none on record. It is for the
// start of the daemon: older versions never recorded it, so no pull request could be opened.
func (s *Service) FillRemotes(ctx context.Context) error {
	ids, err := s.withoutRemote(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.recordOrigin(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) withoutRemote(ctx context.Context) (ids []string, err error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM projects WHERE remote_url IS NULL AND archived_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func nullable(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
