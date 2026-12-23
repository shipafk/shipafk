package gitops_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	shipfs "github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

// The tests that make a commit need Service.Identity, which reads git_name and git_email of
// the member's row.
const (
	changeProject = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	changeMember  = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	changeName    = "Ravi Member"
	changeEmail   = "ravi@example.com"
)

type changeCaller struct{}

func (changeCaller) Pairing() bool                { return false }
func (changeCaller) Role() rpc.Role               { return rpc.RoleMember }
func (changeCaller) Revoked() bool                { return false }
func (changeCaller) MemberID() string             { return changeMember }
func (changeCaller) DeviceID() string             { return "device-1" }
func (changeCaller) HasProjectAccess(string) bool { return true }

type changeRig struct {
	t         *testing.T
	router    *rpc.Router
	repo      string
	data      string
	seedFiles []string
}

type changeOptions struct {
	noTrash, unborn, off bool
}

// newChangeRig is a service on a fresh database and repository. Unless unborn, the
// repository has one commit with a.txt, b.txt and c.txt.
func newChangeRig(t *testing.T, o changeOptions) *changeRig {
	t.Helper()
	rig := &changeRig{t: t, repo: t.TempDir(), data: t.TempDir(), seedFiles: []string{"a.txt", "b.txt", "c.txt"}}
	rig.git("init", "-q", "-b", "main")
	if !o.unborn {
		for _, f := range rig.seedFiles {
			rig.write(f, "one\n")
		}
		rig.git("add", "-A")
		rig.git("commit", "-q", "-m", "seed")
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []struct {
		text string
		args []any
	}{
		{`INSERT INTO members(id, display_name, role, git_name, git_email, created_at) VALUES (?, 'Ravi', 'owner', ?, ?, 1)`,
			[]any{changeMember, changeName, changeEmail}},
		{`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
			[]any{changeProject, rig.repo}},
	} {
		if _, err := db.Exec(q.text, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.text, err)
		}
	}

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: resolveNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })

	lookup := resolveLookup(db)
	cfg := gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: resolveNotifier{},
		// As the daemon configures it: hooks are off except for the commit.
		Git: git.Options{Config: []git.ConfigPair{
			{Key: "core.fsmonitor", Value: "false"},
			{Key: "core.hooksPath", Value: os.DevNull},
		}},
		Project: lookup,
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	}
	if !o.noTrash {
		files, err := shipfs.New(shipfs.Config{
			Roots: func(ctx context.Context, projectID, _ string) (string, error) {
				return lookup(ctx, projectID)
			},
			DataDir: rig.data,
		})
		if err != nil {
			t.Fatalf("fs.New: %v", err)
		}
		writer, err := shipfs.NewWriter(files, shipfs.WriteConfig{
			Clock: clk,
			Grant: func(context.Context, string, string) error { return nil },
		})
		if err != nil {
			t.Fatalf("fs.NewWriter: %v", err)
		}
		cfg.Trash = writer.Trash
	}
	svc, err := gitops.New(cfg)
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	rig.router = rpc.NewRouter(slog.New(slog.DiscardHandler))
	rig.router.SetResolver("project_id", func(_ context.Context, projectID string) (rpc.Target, error) {
		return rpc.Target{ProjectID: projectID}, nil
	})
	on := []string{string(feature.Git)}
	if o.off {
		on = nil
	}
	svc.Register(rig.router, feature.New(on, nil))
	return rig
}

// tryGit runs git as the test's own setup, apart from the runner under test.
func (rig *changeRig) tryGit(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = rig.repo
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (rig *changeRig) git(args ...string) string {
	rig.t.Helper()
	out, err := rig.tryGit(args...)
	if err != nil {
		rig.t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

func (rig *changeRig) write(name, content string) {
	rig.t.Helper()
	if err := os.WriteFile(filepath.Join(rig.repo, name), []byte(content), 0o600); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *changeRig) read(name string) string {
	rig.t.Helper()
	b, err := os.ReadFile(filepath.Join(rig.repo, name))
	if err != nil {
		rig.t.Fatal(err)
	}
	return string(b)
}

func (rig *changeRig) hook(name, script string) {
	rig.t.Helper()
	p := filepath.Join(rig.repo, ".git", "hooks", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		rig.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		rig.t.Fatal(err)
	}
}

type changeAnswer struct {
	Result struct {
		SHA string `json:"sha"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (rig *changeRig) call(method string, params map[string]any) changeAnswer {
	rig.t.Helper()
	params["project_id"], params["root"] = changeProject, "main"
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		rig.t.Fatal(err)
	}
	var a changeAnswer
	if err := json.Unmarshal(rig.router.Serve(context.Background(), changeCaller{}, msg), &a); err != nil {
		rig.t.Fatal(err)
	}
	return a
}

func (rig *changeRig) paths(method string, paths ...string) changeAnswer {
	rig.t.Helper()
	return rig.call(method, map[string]any{"paths": paths})
}

func (rig *changeRig) commit(message string) changeAnswer {
	rig.t.Helper()
	return rig.call("git.commit", map[string]any{"message": message})
}

func (rig *changeRig) ok(a changeAnswer) changeAnswer {
	rig.t.Helper()
	if a.Error != nil {
		rig.t.Fatalf("refused with %s: %s", a.Error.Data.Code, a.Error.Message)
	}
	return a
}

// refused checks the data code and returns the message.
func (rig *changeRig) refused(a changeAnswer, code string) string {
	rig.t.Helper()
	if a.Error == nil {
		rig.t.Fatalf("accepted, want %s", code)
	}
	if a.Error.Data.Code != code {
		rig.t.Fatalf("code %s (%s), want %s", a.Error.Data.Code, a.Error.Message, code)
	}
	return a.Error.Message
}

func (rig *changeRig) staged() string {
	rig.t.Helper()
	return rig.git("diff", "--cached", "--name-only")
}

func (rig *changeRig) trashed(name string) []string {
	rig.t.Helper()
	found, err := filepath.Glob(filepath.Join(rig.data, "trash", changeProject, "*-"+name))
	if err != nil {
		rig.t.Fatal(err)
	}
	return found
}

func TestF18_1_twoOfThreeChangedFilesBecomeOneCommitByTheMember(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	for _, f := range rig.seedFiles {
		rig.write(f, "two\n")
	}
	rig.ok(rig.paths("git.stage", "a.txt", "b.txt"))
	message := "Change two files\n\n# a line that stays\nwith \"quotes\""
	got := rig.ok(rig.commit(message))

	if n := rig.git("rev-list", "--count", "HEAD"); n != "2" {
		t.Errorf("%s commits, want 2", n)
	}
	if want := rig.git("rev-parse", "--short", "HEAD"); got.Result.SHA != want {
		t.Errorf("sha %q, want %q", got.Result.SHA, want)
	}
	if files := rig.git("show", "--name-only", "--format=", "HEAD"); files != "a.txt\nb.txt" {
		t.Errorf("committed files %q", files)
	}
	who := changeName + " <" + changeEmail + ">"
	if got := rig.git("log", "-1", "--format=%an <%ae>|%cn <%ce>"); got != who+"|"+who {
		t.Errorf("author and committer %q", got)
	}
	if got := rig.git("log", "-1", "--format=%B"); got != message {
		t.Error("the message of the commit is not the one that was given")
	}
	if left := rig.git("diff", "--name-only"); left != "c.txt" {
		t.Errorf("changed and not committed: %q, want c.txt", left)
	}
}

func TestF18_stageAndUnstage(t *testing.T) {
	for _, unborn := range []bool{false, true} {
		rig := newChangeRig(t, changeOptions{unborn: unborn})
		rig.write("new [1].txt", "one\n")
		rig.write("new 1.txt", "one\n")
		rig.ok(rig.paths("git.stage", "new [1].txt"))
		if got := rig.staged(); got != "new [1].txt" {
			t.Errorf("unborn %v: staged %q, want the literal name only", unborn, got)
		}
		rig.write("new [1].txt", "two\n")
		rig.ok(rig.paths("git.unstage", "new [1].txt"))
		if got := rig.staged(); got != "" {
			t.Errorf("unborn %v: still staged %q", unborn, got)
		}
		if rig.read("new [1].txt") != "two\n" {
			t.Errorf("unborn %v: unstage changed the file", unborn)
		}
	}
}

func TestF18_stageADeletionTwice(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	if err := os.Remove(filepath.Join(rig.repo, "a.txt")); err != nil {
		t.Fatal(err)
	}
	rig.ok(rig.paths("git.stage", "a.txt"))
	rig.ok(rig.paths("git.stage", "a.txt"))
	if got := rig.staged(); got != "a.txt" {
		t.Errorf("staged %q, want a.txt", got)
	}
}

func TestF18_discardRestoresATrackedFileAndTrashesAnUntrackedOne(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.write("a.txt", "two\n")
	rig.write("new.txt", "new\n")
	rig.write("b.txt", "two\n")
	rig.ok(rig.paths("git.discard", "a.txt", "new.txt"))

	if rig.read("a.txt") != "one\n" {
		t.Error("a.txt was not restored")
	}
	if rig.read("b.txt") != "two\n" {
		t.Error("b.txt was not asked for and changed")
	}
	if _, err := os.Lstat(filepath.Join(rig.repo, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("new.txt is still there: %v", err)
	}
	found := rig.trashed("new.txt")
	if len(found) != 1 {
		t.Fatalf("%d trash entries for new.txt, want 1", len(found))
	}
	if b, err := os.ReadFile(found[0]); err != nil || string(b) != "new\n" {
		t.Errorf("the trash entry does not hold the file: %v", err)
	}
}

func TestF18_discardLeavesAStagedOnlyPathAloneAndSaysSo(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.write("a.txt", "two\n")
	rig.git("add", "a.txt")
	rig.write("b.txt", "two\n")
	message := rig.refused(rig.paths("git.discard", "a.txt", "b.txt"), "failed_precondition")
	if !strings.Contains(message, "staged") {
		t.Errorf("the message does not say the path is staged only: %q", message)
	}
	if rig.read("a.txt") != "two\n" || rig.read("b.txt") != "two\n" || rig.staged() != "a.txt" {
		t.Error("a refused discard changed something")
	}
}

func TestF18_discardKeepsTheStagedPartOfAFile(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.write("a.txt", "two\n")
	rig.git("add", "a.txt")
	rig.write("a.txt", "three\n")
	rig.ok(rig.paths("git.discard", "a.txt"))
	if rig.read("a.txt") != "two\n" || rig.staged() != "a.txt" {
		t.Error("discard did not return the file to its staged content")
	}
}

func TestF18_discardDoesNotOverwriteWhatStandsInTheWay(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	if err := os.Remove(filepath.Join(rig.repo, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rig.repo, "a.txt"), 0o700); err != nil {
		t.Fatal(err)
	}
	rig.write("a.txt/kept", "kept\n")
	rig.refused(rig.paths("git.discard", "a.txt"), "failed_precondition")
	if rig.read("a.txt/kept") != "kept\n" {
		t.Error("the untracked file is gone")
	}
}

func TestF18_discardWithoutATrashIsUnavailableAndChangesNothing(t *testing.T) {
	rig := newChangeRig(t, changeOptions{noTrash: true})
	rig.write("a.txt", "two\n")
	rig.write("new.txt", "new\n")
	rig.refused(rig.paths("git.discard", "a.txt", "new.txt"), "unavailable")
	if rig.read("a.txt") != "two\n" || rig.read("new.txt") != "new\n" {
		t.Error("an unavailable discard changed something")
	}
}

func TestF18_commitIsRefusedEachWithItsOwnMessage(t *testing.T) {
	// conflicting leaves main and side with different content in a.txt.
	conflicting := func(rig *changeRig) {
		rig.git("checkout", "-q", "-b", "side")
		rig.write("a.txt", "side\n")
		rig.git("commit", "-q", "-am", "side")
		rig.git("checkout", "-q", "main")
		rig.write("a.txt", "main\n")
		rig.git("commit", "-q", "-am", "main")
	}
	mustStop := func(rig *changeRig, args ...string) {
		if _, err := rig.tryGit(args...); err == nil {
			rig.t.Fatalf("git %s did not stop at the conflict", args[0])
		}
	}
	var messages []string
	for _, c := range []struct {
		name  string
		setUp func(*changeRig)
		word  string
	}{
		{"nothing staged", func(rig *changeRig) { rig.write("a.txt", "two\n") }, "staged"},
		{"detached head", func(rig *changeRig) {
			rig.git("checkout", "-q", "--detach")
			rig.write("a.txt", "two\n")
			rig.git("add", "a.txt")
		}, "detached"},
		{"unfinished merge", func(rig *changeRig) {
			conflicting(rig)
			mustStop(rig, "merge", "side")
		}, "merge"},
		{"unfinished rebase", func(rig *changeRig) {
			conflicting(rig)
			mustStop(rig, "rebase", "side")
		}, "rebase"},
	} {
		rig := newChangeRig(t, changeOptions{})
		c.setUp(rig)
		before := rig.git("rev-parse", "HEAD")
		message := rig.refused(rig.commit("no"), "failed_precondition")
		if !strings.Contains(message, c.word) || slices.Contains(messages, message) {
			t.Errorf("%s: message %q", c.name, message)
		}
		messages = append(messages, message)
		if rig.git("rev-parse", "HEAD") != before {
			t.Errorf("%s: HEAD moved", c.name)
		}
	}
}

func TestF18_commitWithAFailingHookGivesTheEndOfItsOutput(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.hook("pre-commit", "echo START-OF-OUTPUT >&2\n"+
		"i=0\nwhile [ $i -lt 200 ]; do echo 0123456789012345678901234567890123456789 >&2; i=$((i+1)); done\n"+
		"echo the-hook-says-no >&2\nexit 1\n")
	rig.write("a.txt", "two\n")
	rig.git("add", "a.txt")
	message := rig.refused(rig.commit("no"), "failed_precondition")
	first, output, _ := strings.Cut(message, "\n")
	if !strings.Contains(first, "hook") || !strings.HasSuffix(output, "the-hook-says-no") {
		t.Error("the message does not name the hook and end with its output")
	}
	if strings.Contains(output, "START-OF-OUTPUT") || len([]rune(output)) > 4096 {
		t.Errorf("%d characters of output, want the last 4096 at most", len([]rune(output)))
	}
	if n := rig.git("rev-list", "--count", "HEAD"); n != "1" {
		t.Errorf("%s commits, want 1", n)
	}
}

func TestF18_globalGitConfigIsNotReadForTheAuthorAndNotChanged(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	home := t.TempDir()
	config := filepath.Join(home, ".gitconfig")
	content := "[user]\n\tname = Global Person\n\temail = global@example.com\n[author]\n\tname = Global Author\n"
	if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_AUTHOR_NAME", "Daemon Person")

	rig.write("a.txt", "two\n")
	rig.ok(rig.paths("git.stage", "a.txt"))
	rig.ok(rig.commit("by the member"))

	if got := rig.git("log", "-1", "--format=%an|%ae|%cn|%ce"); got != changeName+"|"+changeEmail+"|"+changeName+"|"+changeEmail {
		t.Errorf("author and committer %q", got)
	}
	if after, err := os.ReadFile(config); err != nil || string(after) != content {
		t.Errorf("the global git config changed: %v", err)
	}
}

func TestF18_aLockFileOfGitIsAConflictAndStays(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.write("a.txt", "two\n")
	lock := filepath.Join(rig.repo, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rig.refused(rig.paths("git.stage", "a.txt"), "conflict")
	rig.refused(rig.paths("git.unstage", "a.txt"), "conflict")
	rig.refused(rig.paths("git.discard", "a.txt"), "conflict")
	if _, err := os.Lstat(lock); err != nil {
		t.Errorf("the lock file of git was removed: %v", err)
	}
}

func TestF18_changeRefusesBadPathsAndCounts(t *testing.T) {
	rig := newChangeRig(t, changeOptions{})
	rig.write("a.txt", "two\n")
	many := make([]string, 1001)
	for i := range many {
		many[i] = "a.txt"
	}
	for _, method := range []string{"git.stage", "git.unstage", "git.discard"} {
		rig.refused(rig.paths(method, []string{}...), "invalid_argument")
		rig.refused(rig.paths(method, many...), "invalid_argument")
		for _, bad := range []string{"", "../a.txt", "missing/../../a.txt", "/etc/hosts", ":(top)a.txt"} {
			rig.refused(rig.paths(method, "a.txt", bad), "permission_denied")
		}
	}
	if rig.read("a.txt") != "two\n" || rig.staged() != "" {
		t.Error("a refused request changed something")
	}
	rig.refused(rig.paths("git.stage", "no-such-file"), "not_found")
	rig.refused(rig.commit("  \n"), "invalid_argument")
}

func TestF18_changeIsUnavailableWithTheSwitchOff(t *testing.T) {
	rig := newChangeRig(t, changeOptions{off: true})
	rig.write("a.txt", "two\n")
	for _, method := range []string{"git.stage", "git.unstage", "git.discard"} {
		rig.refused(rig.paths(method, "a.txt"), "unavailable")
	}
	rig.refused(rig.commit("no"), "unavailable")
	if rig.read("a.txt") != "two\n" || rig.staged() != "" {
		t.Error("a switched-off method changed something")
	}
}

func TestF18_runnerRefusesAnUnusableAuthor(t *testing.T) {
	runner, err := git.New(git.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for name, author := range map[string]git.Signature{
		"empty name":   {Name: "", Email: changeEmail},
		"blank name":   {Name: "  ", Email: changeEmail},
		"empty email":  {Name: changeName, Email: ""},
		"NUL in name":  {Name: "Ra\x00vi", Email: changeEmail},
		"NUL in email": {Name: changeName, Email: "ravi@\x00example.com"},
	} {
		_, err := runner.Run(context.Background(), git.Cmd{Dir: t.TempDir(), Sub: "version", Author: &author})
		if !errors.Is(err, git.ErrInvalidArgument) {
			t.Errorf("%s: %v, want ErrInvalidArgument", name, err)
			continue
		}
		if strings.Contains(err.Error(), "example.com") || strings.Contains(err.Error(), "vi") {
			t.Errorf("%s: the error holds the identity", name)
		}
	}
}

func TestF18_runnerSetsTheAuthorVariablesOnlyWithAnAuthor(t *testing.T) {
	names := []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"}
	for _, n := range names {
		t.Setenv(n, "from-the-daemon")
	}
	// An alias that prints the environment git hands to what it starts.
	runner, err := git.New(git.Options{Config: []git.ConfigPair{{Key: "alias.showenv", Value: "!env"}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, author := range []*git.Signature{nil, {Name: changeName, Email: changeEmail}} {
		res, err := runner.Run(context.Background(), git.Cmd{Dir: dir, Sub: "showenv", Author: author})
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.ReplaceAll(string(res.Stdout), "\r\n", "\n"), "\n")
		for i, n := range names {
			set := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, n+"=") })
			if author == nil {
				if set {
					t.Errorf("%s is set without an author", n)
				}
				continue
			}
			want := []string{changeName, changeEmail}[i%2]
			if !slices.Contains(lines, n+"="+want) {
				t.Errorf("%s does not hold the author", n)
			}
		}
	}
}
