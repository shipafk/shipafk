package project

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	ghTimeout  = 10 * time.Second // per gh call, as the integration status runner
	ghMaxOut   = 4 << 20
	maxRepos   = 200 // github.repos.list maxItems
	reposPage  = 100 // GitHub's largest page
	reposPages = maxRepos / reposPage
)

var errGitHubDown = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "GitHub did not answer the repository list. Try again."}

// ghRepo holds the fields of GitHub's repository object that the list needs.
type ghRepo struct {
	FullName    string  `json:"full_name"`
	Description *string `json:"description"`
	Private     bool    `json:"private"`
	PushedAt    string  `json:"pushed_at"`
}

type listedRepo struct {
	Repo        string  `json:"repo"`
	Description *string `json:"description"`
	Private     bool    `json:"private"`
}

// reposList answers the repositories the calling member can clone, asked through the
// member's own gh (GH_CONFIG_DIR of that member), most recently pushed first, at most 200.
func (c *cloner) reposList(ctx context.Context, req *rpc.Request) (any, error) {
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errDenied
	}
	env, err := c.memberEnv(ctx, caller.MemberID())
	if err != nil {
		return nil, err
	}
	seen := map[string]ghRepo{}
	for page := 1; page <= reposPages; page++ {
		out, err := runGh(ctx, env, "api", "user/repos?sort=pushed&direction=desc&per_page="+strconv.Itoa(reposPage)+"&page="+strconv.Itoa(page))
		if err != nil {
			c.s.log.Warn("gh repository list failed", "member_id", caller.MemberID(), "err", err)
			return nil, errGitHubDown
		}
		n, err := decodeRepos(out, seen)
		if err != nil {
			c.s.log.Warn("gh repository list unreadable", "member_id", caller.MemberID())
			return nil, errGitHubDown
		}
		if n < reposPage {
			break
		}
	}
	repos := slices.SortedFunc(maps.Values(seen), func(a, b ghRepo) int {
		return cmp.Or(pushed(b).Compare(pushed(a)), strings.Compare(a.FullName, b.FullName))
	})
	out := make([]listedRepo, 0, min(len(repos), maxRepos))
	for _, r := range repos[:min(len(repos), maxRepos)] {
		out = append(out, listedRepo{Repo: r.FullName, Description: r.Description, Private: r.Private})
	}
	return struct {
		Repositories []listedRepo `json:"repositories"`
	}{out}, nil
}

func pushed(r ghRepo) time.Time {
	t, _ := time.Parse(time.RFC3339, r.PushedAt)
	return t
}

// decodeRepos adds every repository of out (JSON arrays or objects, one after another, as
// gh api prints pages) whose full_name is an owner/name to seen and returns how many it read.
func decodeRepos(out []byte, seen map[string]ghRepo) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(out))
	n := 0
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return n, nil
		} else if err != nil {
			return n, err
		}
		var page []ghRepo
		if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			if err := json.Unmarshal(raw, &page); err != nil {
				return n, err
			}
		} else {
			var one ghRepo
			if err := json.Unmarshal(raw, &one); err != nil {
				return n, err
			}
			page = []ghRepo{one}
		}
		for _, r := range page {
			n++
			if repoRe.MatchString(r.FullName) {
				seen[r.FullName] = r
			}
		}
	}
}

// memberEnv is the github manifest env of the member (${member_dir} expanded), or
// integration_missing when the member has not connected GitHub.
func (c *cloner) memberEnv(ctx context.Context, memberID string) (map[string]string, error) {
	if err := c.connected(ctx, memberID); err != nil {
		return nil, err
	}
	for _, m := range c.cfg.Manifests() {
		if m.ID != githubID {
			continue
		}
		return integration.ExpandEnv(c.cfg.DataDir, memberID, m.Env)
	}
	return nil, errNoGitHub
}

// cappedBuffer keeps at most max bytes and records a cut.
type cappedBuffer struct {
	bytes.Buffer
	max int
	cut bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); len(p) > room {
		b.cut = true
		p = p[:max(room, 0)]
	}
	b.Buffer.Write(p)
	return len(p), nil
}

// runGh runs gh with the daemon's environment minus every GH_ and GITHUB_ variable (a token
// of the daemon user must never answer for a member) plus the member env, never a shell, the
// process tree killed after ghTimeout. Stderr is dropped: it is never logged or answered.
func runGh(ctx context.Context, env map[string]string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GH_") && !strings.HasPrefix(kv, "GITHUB_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	cmd.Env = append(cmd.Env, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	out := &cappedBuffer{max: ghMaxOut}
	cmd.Stdout, cmd.Stderr = out, io.Discard
	cmd.WaitDelay = time.Second
	killTree(cmd)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("gh exited with status " + strconv.Itoa(cmd.ProcessState.ExitCode()))
	}
	if out.cut {
		return nil, errors.New("gh output exceeds the limit")
	}
	return out.Bytes(), nil
}
