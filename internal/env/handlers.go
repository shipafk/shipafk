// The env.* methods. The router has already checked the role, the access to the project and,
// for reveal, set, unset and restore, the device proof. No handler logs its params.
package env

import (
	"context"
	"encoding/json"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

var (
	errNoCaller  = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "You do not have access to this."}
	errBadParams = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
)

// callParams holds the params of every env.* method; the schema has checked which of them a
// method carries.
type callParams struct {
	ProjectID        string `json:"project_id"`
	Path             string `json:"path"`
	Key              string `json:"key"`
	Value            string `json:"value"`
	VersionID        string `json:"version_id"`
	ApplyToWorktrees bool   `json:"apply_to_worktrees"`
}

type fileResult struct {
	Path        string  `json:"path"`
	Environment *string `json:"environment"`
	Protected   bool    `json:"protected"`
	Keys        int     `json:"keys"`
	Tracked     bool    `json:"tracked"`
}

type entryResult struct {
	Key     string  `json:"key"`
	Masked  string  `json:"masked"`
	Comment *string `json:"comment"`
	Flagged bool    `json:"flagged"`
}

type versionEntry struct {
	ID          string   `json:"id"`
	TS          int64    `json:"ts"`
	Member      string   `json:"member"`
	ChangedKeys []string `json:"changed_keys"`
}

type filesResult struct {
	Files []fileResult `json:"files"`
}

type entriesResult struct {
	Entries []entryResult `json:"entries"`
}

type valueResult struct {
	Value string `json:"value"`
}

type versionsResult struct {
	Versions []versionEntry `json:"versions"`
}

type versionResult struct {
	Version string `json:"version"`
}

// method is an env.* method once its caller and params are read.
type method func(ctx context.Context, by Caller, p callParams) (any, error)

// Register registers the env.* methods on r, each behind the env switch. They all carry
// project_id, whose resolver the terminal module sets. changed, when not nil, is called after
// each change of a file, so that the masker loads the values again.
func (s *Service) Register(r *rpc.Router, changed func()) {
	handle := func(name string, m method) {
		r.Register(name, s.cfg.Features.Wrap(feature.Env, func(ctx context.Context, req *rpc.Request) (any, error) {
			c, ok := req.Principal.(rpc.Caller)
			if !ok || c.MemberID() == "" || c.DeviceID() == "" {
				return nil, errNoCaller
			}
			var p callParams
			// The error of the decoder is dropped: it may quote a value.
			if json.Unmarshal(req.Params, &p) != nil {
				return nil, errBadParams
			}
			return m(ctx, Caller{MemberID: c.MemberID(), DeviceID: c.DeviceID(), Role: c.Role()}, p)
		}))
	}
	// write is a method that changes a file.
	write := func(name string, do func(ctx context.Context, by Caller, p callParams) (string, error)) {
		handle(name, func(ctx context.Context, by Caller, p callParams) (any, error) {
			version, err := do(ctx, by, p)
			if err != nil {
				return nil, err
			}
			// The values read before the change are not used again.
			s.cache.Delete(p.ProjectID)
			if changed != nil {
				changed()
			}
			return versionResult{Version: version}, nil
		})
	}

	handle("env.files", s.handleFiles)
	handle("env.get", s.handleGet)
	handle("env.reveal", s.handleReveal)
	handle("env.history", s.handleHistory)
	write("env.set", func(ctx context.Context, by Caller, p callParams) (string, error) {
		return s.Set(ctx, by, p.ProjectID, p.Path, p.Key, p.Value, p.ApplyToWorktrees)
	})
	write("env.unset", func(ctx context.Context, by Caller, p callParams) (string, error) {
		return s.Unset(ctx, by, p.ProjectID, p.Path, p.Key, p.ApplyToWorktrees)
	})
	write("env.restore", func(ctx context.Context, by Caller, p callParams) (string, error) {
		return s.Restore(ctx, by, p.ProjectID, p.Path, p.VersionID)
	})
}

// optional is nil for an empty text, which the schema sends as null.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Service) handleFiles(ctx context.Context, _ Caller, p callParams) (any, error) {
	files, err := s.Mapping(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	out := filesResult{Files: make([]fileResult, len(files))}
	for i, f := range files {
		out.Files[i] = fileResult{Path: f.Path, Environment: optional(f.Environment),
			Protected: f.Protected, Keys: f.Keys, Tracked: f.Tracked}
	}
	return out, nil
}

func (s *Service) handleGet(ctx context.Context, _ Caller, p callParams) (any, error) {
	entries, err := s.Get(ctx, p.ProjectID, p.Path)
	if err != nil {
		return nil, err
	}
	out := entriesResult{Entries: make([]entryResult, len(entries))}
	for i, e := range entries {
		out.Entries[i] = entryResult{Key: e.Key, Masked: e.Masked, Comment: optional(e.Comment), Flagged: e.Flagged}
	}
	return out, nil
}

func (s *Service) handleReveal(ctx context.Context, by Caller, p callParams) (any, error) {
	value, err := s.Reveal(ctx, by, p.ProjectID, p.Path, p.Key)
	if err != nil {
		return nil, err
	}
	return valueResult{Value: value}, nil
}

func (s *Service) handleHistory(ctx context.Context, _ Caller, p callParams) (any, error) {
	versions, err := s.History(ctx, p.ProjectID, p.Path)
	if err != nil {
		return nil, err
	}
	out := versionsResult{Versions: make([]versionEntry, len(versions))}
	for i, v := range versions {
		out.Versions[i] = versionEntry{ID: v.ID, TS: v.Time.UnixMilli(), Member: v.Member,
			ChangedKeys: append([]string{}, v.ChangedKeys...)}
	}
	return out, nil
}
