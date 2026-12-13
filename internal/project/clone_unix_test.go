//go:build unix

package project_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/git"
)

// stubGit puts a git wrapper first on PATH. It records every call's arguments and the
// clone's environment; when <dir>/credential exists a clone first asks the configured
// credential helper for github.com, as git does during an authenticated GitHub clone; when
// <dir>/diskfull exists a clone writes a partial folder and fails as a full disk does.
// Everything else runs the real git. Call it after the test's own repositories exist.
func stubGit(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
D='%s'
R='%s'
printf '%%s\n' "$*" >> "$D/git.calls"
case " $* " in
*" clone "*)
	{ echo "GIT_TERMINAL_PROMPT=$GIT_TERMINAL_PROMPT"; env | grep -E '^(GIT_CONFIG_|GH_CONFIG_DIR=)'; } > "$D/clone.env"
	if [ -f "$D/credential" ]; then
		printf 'protocol=https\nhost=github.com\n\n' | "$R" credential fill > "$D/credential.out" 2> "$D/credential.err"
	fi
	if [ -f "$D/diskfull" ]; then
		for a in "$@"; do last=$a; done
		mkdir -p "$last/.git/objects" && echo partial > "$last/partial.txt"
		pwd > "$D/target.cwd"
		printf '%%s\n' "$last" > "$D/target"
		echo "Cloning into '$last'..." >&2
		echo "Receiving objects:  45%% (450/1000)" >&2
		echo "fatal: write error: No space left on device" >&2
		echo "fatal: fetch-pack: invalid index-pack output" >&2
		exit 128
	fi
	;;
esac
exec "$R" "$@"
`, dir, real)
	mustWrite(t, filepath.Join(dir, "git"), script, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// stubGh puts a gh stub first on PATH that records GH_CONFIG_DIR and the arguments of every
// call, lists repos.json (fields of both gh repo list --json and the REST API), answers the
// git credential helper with the token, and refuses anything else.
func stubGh(t *testing.T, token string, repos []map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	b, err := json.Marshal(repos)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "repos.json"), string(b), 0o644)
	mustWrite(t, filepath.Join(dir, "token"), token, 0o600)
	mustWrite(t, filepath.Join(dir, "gh"), fmt.Sprintf(`#!/bin/sh
D='%s'
printf '%%s|%%s\n' "$GH_CONFIG_DIR" "$*" >> "$D/gh.calls"
case "$*" in
"auth git-credential"*) cat > /dev/null; printf 'protocol=https\nhost=github.com\nusername=x-access-token\npassword=%%s\n' "$(cat "$D/token")" ;;
"repo list"*|"api "*) cat "$D/repos.json" ;;
"auth status"*) echo "Logged in to github.com account admin" >&2 ;;
*) echo "stub gh: unsupported command" >&2; exit 1 ;;
esac
exit 0
`, dir), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func TestF10_A4_diskFullViaInjectedRunner(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	mustMkdir(t, filepath.Join(c.root, "widget"))
	mustWrite(t, filepath.Join(c.root, "widget", "keep.txt"), "mine\n", 0o644)
	keep := snapshot(t, filepath.Join(c.root, "widget"))
	names, rows := entries(t, c.root), c.rowCount()
	g := stubGit(t)
	mustWrite(t, filepath.Join(g, "diskfull"), "", 0o644)

	msg, _ := c.failure("admin", map[string]any{"source": "url", "url": c.srv.url("widget")})
	if msg != "disk_full: fatal: write error: No space left on device" {
		t.Fatalf("error %q: want 'disk_full: <first stderr line of git>'", msg)
	}
	target := readLines(t, filepath.Join(g, "target"))[0]
	if !filepath.IsAbs(target) {
		target = filepath.Join(readLines(t, filepath.Join(g, "target.cwd"))[0], target)
	}
	if canon(t, filepath.Dir(target)) != canon(t, c.root) {
		t.Fatalf("the clone wrote to %s, not a folder directly under the workspace root", target)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatalf("the partial folder %s was not removed", target)
	}
	if after := entries(t, c.root); !slices.Equal(names, after) || c.rowCount() != rows {
		t.Fatalf("workspace entries %v -> %v or the row was not removed", names, after)
	}
	sameSnapshot(t, "pre-existing folder with the repository name", keep, snapshot(t, filepath.Join(c.root, "widget")))
	if env := readLines(t, filepath.Join(g, "clone.env")); !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("clone environment %q: want GIT_TERMINAL_PROMPT=0", env)
	}
}

// The github source runs the calling member's gh (GH_CONFIG_DIR of that member) and clones
// with the github manifest's credential configuration for this process only: git's
// credential helper reaches the member's gh, and no global or repository git config is
// written. github.com is redirected to the test server by the test runner's own config.
func TestF10_A1_githubSourceUsesMemberCredentialEnvAndNeverGlobalConfig(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	c := newCloneEnv(t, func(s *gitServer) []git.ConfigPair {
		return []git.ConfigPair{{Key: "url." + s.srv.URL + "/.insteadOf", Value: "https://github.com/"}}
	})
	c.srv.bare(t, "octo/widget", "develop", map[string][]byte{"README.md": []byte("w\n")}, "")
	if err := os.Symlink("widget.git", filepath.Join(c.srv.root, "octo", "widget")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	token := c.secrets.New(t, "github token")
	g := stubGit(t)
	mustWrite(t, filepath.Join(g, "credential"), "", 0o644)
	gh := stubGh(t, token, nil)
	c.githubConnect("admin")

	p, jobID := c.start("admin", map[string]any{"source": "github", "repo": "octo/widget"})
	if p.DefaultBranch != "develop" {
		t.Fatalf("default_branch %q, want develop", p.DefaultBranch)
	}
	ev := c.n.final(t, jobID)
	if last := ev[len(ev)-1].params; last["state"] != "succeeded" {
		t.Fatalf("final event %v, want succeeded", last)
	}

	memberGh := filepath.Join(c.data, "members", c.who["admin"].member, "gh")
	calls := readLines(t, filepath.Join(gh, "gh.calls"))
	helper := false
	for _, l := range calls {
		dir, args, _ := strings.Cut(l, "|")
		if dir != memberGh {
			t.Fatalf("gh ran with GH_CONFIG_DIR %q, want the calling member's %q", dir, memberGh)
		}
		helper = helper || strings.HasPrefix(args, "auth git-credential")
	}
	if b, err := os.ReadFile(filepath.Join(g, "credential.out")); !helper || err != nil || !strings.Contains(string(b), "password=") {
		t.Fatalf("git's credential helper did not reach the member's gh (calls %q)", calls)
	}
	if left := entries(t, home); len(left) != 0 {
		t.Fatalf("the clone wrote %v into HOME (global git config)", left)
	}
	if left := entries(t, xdg); len(left) != 0 {
		t.Fatalf("the clone wrote %v into XDG_CONFIG_HOME", left)
	}
	cfg, err := os.ReadFile(filepath.Join(c.root, p.Slug, ".git", "config"))
	if err != nil {
		t.Fatalf("read the clone's config: %v", err)
	}
	if strings.Contains(string(cfg), "credential") || strings.Contains(string(cfg), "gh auth") {
		t.Fatalf("the credential configuration was written into the repository:\n%s", cfg)
	}
	for _, l := range readLines(t, filepath.Join(g, "git.calls")) {
		if strings.Contains(l, "--global") || strings.Contains(l, "--system") {
			t.Fatalf("git ran %q", l)
		}
	}
	for _, x := range c.n.all() {
		c.secrets.AssertAbsent(t, "job.progress event", x.raw)
	}
	c.secrets.AssertAbsent(t, "project.list", c.ok("owner", "project.list", map[string]any{}))
}

func TestF10_A1_githubReposListUsesMemberGh(t *testing.T) {
	c := newCloneEnv(t)
	token := c.secrets.New(t, "github token")
	var repos []map[string]any
	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := range 250 {
		name := fmt.Sprintf("octo/r%03d", i)
		var desc any
		if i == 0 {
			desc = "first"
		}
		pushed := t1.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
		repos = append(repos, map[string]any{
			"nameWithOwner": name, "full_name": name, "description": desc,
			"isPrivate": i%2 == 0, "private": i%2 == 0, "pushedAt": pushed, "pushed_at": pushed,
		})
	}
	gh := stubGh(t, token, repos)
	c.githubConnect("admin")

	raw := c.ok("admin", "github.repos.list", map[string]any{})
	c.secrets.AssertAbsent(t, "github.repos.list", raw)
	var got struct {
		Repositories []map[string]any `json:"repositories"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("result: %v", err)
	}
	if len(got.Repositories) != 200 {
		t.Fatalf("%d repositories, want at most 200 (the schema cap)", len(got.Repositories))
	}
	want0 := map[string]any{"repo": "octo/r000", "description": "first", "private": true}
	want1 := map[string]any{"repo": "octo/r001", "description": nil, "private": false}
	if fmt.Sprint(got.Repositories[0]) != fmt.Sprint(want0) || fmt.Sprint(got.Repositories[1]) != fmt.Sprint(want1) {
		t.Fatalf("first repositories %v, %v: want %v, %v (most recently pushed first, schema members only)",
			got.Repositories[0], got.Repositories[1], want0, want1)
	}
	memberGh := filepath.Join(c.data, "members", c.who["admin"].member, "gh")
	for _, l := range readLines(t, filepath.Join(gh, "gh.calls")) {
		if dir, _, _ := strings.Cut(l, "|"); dir != memberGh {
			t.Fatalf("gh ran with GH_CONFIG_DIR %q, want the calling member's %q", dir, memberGh)
		}
	}
}

// Git LFS is used when installed; without it the clone succeeds and a job message warns.
func TestF10_A1_lfsWarningWhenNotInstalled(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git: %v", err)
	}
	with, without := t.TempDir(), t.TempDir()
	// git 2.40 runs `git submodule` (a shell script) for every recursive clone, so the PATH
	// needs the few POSIX tools it uses; they are linked one by one, so git-lfs stays absent
	// even on a machine that installs it next to them.
	for _, d := range []string{with, without} {
		if err := os.Symlink(real, filepath.Join(d, "git")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		for _, tool := range []string{"sh", "basename", "dirname", "sed", "uname", "cat", "tr", "ls", "rm", "mkdir", "mv", "cp", "sort", "grep", "awk", "expr", "cut", "pwd", "wc", "env", "head", "tail", "printf", "test", "true", "false", "mktemp", "find", "xargs", "chmod", "touch", "date", "id"} {
			if p, err := exec.LookPath(tool); err == nil {
				if err := os.Symlink(p, filepath.Join(d, tool)); err != nil {
					t.Fatalf("symlink %s: %v", tool, err)
				}
			}
		}
	}
	mustWrite(t, filepath.Join(with, "git-lfs"), "#!/bin/sh\necho 'git-lfs/3.6.0 (stub)'\n", 0o755)

	lfsWarned := func(path string) bool {
		t.Setenv("PATH", path)
		_, jobID := c.start("admin", map[string]any{"source": "url", "url": c.srv.url("widget")})
		ev := c.n.final(t, jobID)
		if last := ev[len(ev)-1].params; last["state"] != "succeeded" {
			t.Fatalf("final event %v, want succeeded", last)
		}
		for _, x := range ev {
			if m, _ := x.params["message"].(string); strings.Contains(m, "LFS") {
				return true
			}
		}
		return false
	}
	if lfsWarned(with) {
		t.Fatal("an LFS warning although git-lfs is installed")
	}
	if !lfsWarned(without) {
		t.Fatal("no LFS warning in the job messages although git-lfs is not installed")
	}
}
