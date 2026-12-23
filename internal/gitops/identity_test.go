package gitops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	identityAnn    = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	identityBen    = "01ARZ3NDEKTSV4RRFFQ69G5FAY"
	identityServer = "01ARZ3NDEKTSV4RRFFQ69G5FAZ"
)

type identityCaller struct {
	id   string
	role rpc.Role
}

func (identityCaller) Pairing() bool                { return false }
func (c identityCaller) Role() rpc.Role             { return c.role }
func (identityCaller) Revoked() bool                { return false }
func (c identityCaller) MemberID() string           { return c.id }
func (identityCaller) DeviceID() string             { return "device-1" }
func (identityCaller) HasProjectAccess(string) bool { return true }

type identityEvent struct {
	name   string
	params any
	to     rpc.Audience
}

type identityNotifier struct {
	mu     sync.Mutex
	events []identityEvent
}

func (n *identityNotifier) Notify(_ context.Context, name string, params any, to rpc.Audience) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, identityEvent{name, params, to})
}

func (n *identityNotifier) all() []identityEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.events)
}

// identityRig is a service on a fresh database with two members, one project and its
// repository. Members in connected have the variables of the bundled github manifest.
type identityRig struct {
	t          *testing.T
	svc        *gitops.Service
	router     *rpc.Router
	repo, data string
	events     *identityNotifier
	exec       func(query string, args ...any)

	mu        sync.Mutex
	connected map[string]bool
}

type identityOptions struct {
	off bool
	git git.Options
}

func newIdentityRig(t *testing.T, o identityOptions) *identityRig {
	t.Helper()
	rig := &identityRig{t: t, repo: t.TempDir(), data: t.TempDir(), events: &identityNotifier{}, connected: map[string]bool{}}
	rig.git(rig.repo, "init", "-q", "-b", "main")

	raw, err := os.ReadFile(filepath.Join("..", "..", "integrations", "github", "integration.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	rig.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	rig.exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, identityServer)
	rig.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Ann', 'member', 1)`, identityAnn)
	rig.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Ben', 'member', 1)`, identityBen)
	rig.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		changeProject, rig.repo)
	rig.exec(`INSERT INTO project_access(project_id, member_id) VALUES (?, ?)`, changeProject, identityAnn)

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: resolveNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })

	rig.svc, err = gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: rig.events,
		Git:     o.git,
		Project: resolveLookup(db),
		Env: func(_ context.Context, memberID string) (map[string]string, error) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			if !rig.connected[memberID] {
				return nil, nil
			}
			return integration.ExpandEnv(rig.data, memberID, manifest.Env)
		},
	})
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
	rig.svc.Register(rig.router, feature.New(on, nil))
	return rig
}

func (rig *identityRig) connect(memberID string, on bool) {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	rig.connected[memberID] = on
}

func (rig *identityRig) ghDir(memberID string) string {
	rig.t.Helper()
	dir, err := integration.MemberDir(rig.data, memberID)
	if err != nil {
		rig.t.Fatal(err)
	}
	return dir + "/gh" // as the manifest writes it
}

// git runs git as the test's own setup, apart from the runners under test.
func (rig *identityRig) git(dir string, args ...string) string {
	rig.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.Output()
	if err != nil {
		rig.t.Fatalf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

func (rig *identityRig) runner(memberID string) *git.Runner {
	rig.t.Helper()
	r, err := rig.svc.Runner(context.Background(), memberID)
	if err != nil {
		rig.t.Fatalf("Runner: %v", err)
	}
	return r
}

func (rig *identityRig) identity(memberID string) (name, email string) {
	rig.t.Helper()
	name, email, err := rig.svc.Identity(context.Background(), memberID)
	if err != nil {
		rig.t.Fatalf("Identity: %v", err)
	}
	return name, email
}

type identityAnswer struct {
	Result struct {
		Name  *string `json:"git_name"`
		Email *string `json:"git_email"`
	} `json:"result"`
	Error *struct {
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (rig *identityRig) call(caller identityCaller, method string, params map[string]any) identityAnswer {
	rig.t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		rig.t.Fatal(err)
	}
	var a identityAnswer
	if err := json.Unmarshal(rig.router.Serve(context.Background(), caller, msg), &a); err != nil {
		rig.t.Fatal(err)
	}
	return a
}

// showEnv is a configuration whose alias prints the environment git hands on.
func showEnv() git.Options {
	return git.Options{Config: []git.ConfigPair{{Key: "alias.showenv", Value: "!env"}}}
}

// environment returns what a git started by r sees.
func (rig *identityRig) environment(r *git.Runner) map[string]string {
	rig.t.Helper()
	res, err := r.Run(context.Background(), git.Cmd{Dir: rig.repo, Sub: "showenv"})
	if err != nil {
		rig.t.Fatal(err)
	}
	out := map[string]string{}
	for _, l := range strings.Split(strings.ReplaceAll(string(res.Stdout), "\r\n", "\n"), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestF18_twoMembersGetTheirOwnSignInAndIdentity(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_TOKEN", "of-the-daemon")
	rig := newIdentityRig(t, identityOptions{git: showEnv()})
	rig.connect(identityAnn, true)
	rig.connect(identityBen, true)

	for _, memberID := range []string{identityAnn, identityBen} {
		env := rig.environment(rig.runner(memberID))
		if env["GH_CONFIG_DIR"] != rig.ghDir(memberID) {
			t.Errorf("member %s does not have their own GH_CONFIG_DIR", memberID)
		}
		if env["GIT_TERMINAL_PROMPT"] != "0" {
			t.Error("git may prompt")
		}
		if _, ok := env["GH_TOKEN"]; ok {
			t.Error("a GitHub variable of the daemon reached git")
		}
	}
	if rig.ghDir(identityAnn) == rig.ghDir(identityBen) {
		t.Fatal("the two members share a directory")
	}
	annName, annEmail := rig.identity(identityAnn)
	benName, benEmail := rig.identity(identityBen)
	if annName == benName || annEmail == benEmail {
		t.Error("the two members share an identity")
	}
}

func TestF18_oneRunnerPerMemberUntilTheirIntegrationChanges(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	rig := newIdentityRig(t, identityOptions{git: showEnv()})
	rig.connect(identityAnn, true)
	first, ben := rig.runner(identityAnn), rig.runner(identityBen)
	if rig.runner(identityAnn) != first {
		t.Error("the runner was not kept")
	}
	if first == ben {
		t.Fatal("two members share a runner")
	}

	rig.connect(identityAnn, false)
	second := rig.runner(identityAnn)
	if second == first {
		t.Fatal("the runner outlived the connection")
	}
	if _, ok := rig.environment(second)["GH_CONFIG_DIR"]; ok {
		t.Error("a disconnected member still has a GH_CONFIG_DIR")
	}
	if rig.runner(identityBen) != ben {
		t.Error("the runner of another member was dropped")
	}

	rig.connect(identityAnn, true)
	if rig.environment(rig.runner(identityAnn))["GH_CONFIG_DIR"] != rig.ghDir(identityAnn) {
		t.Error("a reconnected member has no GH_CONFIG_DIR")
	}
}

func TestF18_withoutGitHubTheRunnerStillReachesOtherRemotes(t *testing.T) {
	rig := newIdentityRig(t, identityOptions{git: git.Options{AllowFileProtocol: true}})
	remote := t.TempDir()
	rig.git(remote, "init", "-q", "--bare", "-b", "main")
	rig.git(rig.repo, "commit", "-q", "--allow-empty", "-m", "seed")
	rig.git(rig.repo, "push", "-q", remote, "main")

	_, err := rig.runner(identityAnn).Run(context.Background(), git.Cmd{
		Dir: rig.repo, Sub: "ls-remote", Args: []string{"--exit-code", "--", remote, "main"}, ReadOnly: true,
	})
	if err != nil {
		t.Errorf("ls-remote: %v", err)
	}
}

func TestF18_theFallbackIdentityIsValidForGit(t *testing.T) {
	rig := newIdentityRig(t, identityOptions{})
	for _, c := range []struct{ display, want string }{
		{"Ann", "Ann"},
		{"Ann <admin>\n", "Ann admin"},
		{"Zoë 山田", "Zoë 山田"},
		{"<>", identityAnn},
		{"...", identityAnn},
		{"   ", identityAnn},
	} {
		rig.exec(`UPDATE members SET display_name = ? WHERE id = ?`, c.display, identityAnn)
		name, email := rig.identity(identityAnn)
		if name != c.want {
			t.Errorf("display name %q: name %q, want %q", c.display, name, c.want)
		}
		if want := identityAnn + "@users.noreply." + identityServer; email != want {
			t.Errorf("email %q, want %q", email, want)
		}
		_, err := rig.runner(identityAnn).Run(context.Background(), git.Cmd{
			Dir: rig.repo, Sub: "commit", Args: []string{"-q", "--allow-empty", "--no-gpg-sign", "-m", "fallback"},
			Author: &git.Signature{Name: name, Email: email},
		})
		if err != nil {
			t.Fatalf("display name %q: git refused the identity: %v", c.display, err)
		}
		if got := rig.git(rig.repo, "log", "-1", "--format=%an|%ae"); got != name+"|"+email {
			t.Errorf("display name %q: git recorded %q", c.display, got)
		}
	}
}

func TestF27_aCallerReadsAndWritesOnlyTheirOwnProfile(t *testing.T) {
	rig := newIdentityRig(t, identityOptions{})
	ann := identityCaller{identityAnn, rpc.RoleMember}
	ben := identityCaller{identityBen, rpc.RoleMember}

	empty := rig.call(ann, "member.profile.get", map[string]any{})
	if empty.Error != nil || empty.Result.Name != nil || empty.Result.Email != nil {
		t.Fatal("a new member does not have an empty profile")
	}
	set := rig.call(ann, "member.profile.set", map[string]any{"git_name": "  Ann Author  ", "git_email": "ann@example.com"})
	if set.Error != nil || set.Result.Name == nil || *set.Result.Name != "Ann Author" {
		t.Fatal("set did not answer with the trimmed name")
	}
	got := rig.call(ann, "member.profile.get", map[string]any{})
	if got.Result.Name == nil || got.Result.Email == nil || *got.Result.Name != "Ann Author" || *got.Result.Email != "ann@example.com" {
		t.Error("get does not return what was set")
	}
	if name, email := rig.identity(identityAnn); name != "Ann Author" || email != "ann@example.com" {
		t.Error("the identity is not the stored profile")
	}
	other := rig.call(ben, "member.profile.get", map[string]any{})
	if other.Error != nil || other.Result.Name != nil || other.Result.Email != nil {
		t.Error("another member sees or got the profile")
	}

	events := rig.events.all()
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	e := events[0]
	if e.name != "member.updated" || e.to != (rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: identityAnn}) {
		t.Errorf("event %s to %+v", e.name, e.to)
	}
	p, ok := e.params.(member.MemberUpdated)
	if !ok || p.MemberID != identityAnn || p.DisplayName != "Ann" || p.Role != "member" || p.Removed ||
		!slices.Equal(p.ProjectIDs, []string{changeProject}) {
		t.Errorf("event params %+v", e.params)
	}

	// No parameter names another member.
	for method, params := range map[string]map[string]any{
		"member.profile.get": {"member_id": identityAnn},
		"member.profile.set": {"member_id": identityAnn, "git_name": "Intruder", "git_email": "i@example.com"},
	} {
		if a := rig.call(ben, method, params); a.Error == nil {
			t.Errorf("%s accepted a member_id", method)
		}
	}
	if name, _ := rig.identity(identityAnn); name != "Ann Author" {
		t.Error("another member changed the profile")
	}
}

func TestF27_profileSetRefusesWhatGitCannotUse(t *testing.T) {
	rig := newIdentityRig(t, identityOptions{})
	ann := identityCaller{identityAnn, rpc.RoleMember}
	for _, c := range []struct{ name, email string }{
		{"   ", "ann@example.com"},
		{"...", "ann@example.com"},
		{"Ann <a>", "ann@example.com"},
		{"Ann\nB", "ann@example.com"},
		{"Ann", "ann example@example.com"},
		{"Ann", "no-at-sign"},
	} {
		a := rig.call(ann, "member.profile.set", map[string]any{"git_name": c.name, "git_email": c.email})
		if a.Error == nil || a.Error.Data.Code != "invalid_argument" {
			t.Errorf("name %q, email %q was not refused as invalid_argument", c.name, c.email)
		}
	}
	viewer := identityCaller{identityAnn, rpc.RoleViewer}
	a := rig.call(viewer, "member.profile.set", map[string]any{"git_name": "Ann", "git_email": "ann@example.com"})
	if a.Error == nil || a.Error.Data.Code != "permission_denied" {
		t.Error("a viewer set a profile")
	}
	got := rig.call(ann, "member.profile.get", map[string]any{})
	if got.Result.Name != nil || got.Result.Email != nil || len(rig.events.all()) != 0 {
		t.Error("a refused set stored or sent something")
	}
}

func TestF18_profileIsUnavailableWithTheSwitchOff(t *testing.T) {
	rig := newIdentityRig(t, identityOptions{off: true})
	ann := identityCaller{identityAnn, rpc.RoleMember}
	for method, params := range map[string]map[string]any{
		"member.profile.get": {},
		"member.profile.set": {"git_name": "Ann", "git_email": "ann@example.com"},
	} {
		if a := rig.call(ann, method, params); a.Error == nil || a.Error.Data.Code != "unavailable" {
			t.Errorf("%s did not answer unavailable", method)
		}
	}
	if len(rig.events.all()) != 0 {
		t.Error("a switched-off method sent an event")
	}
}

func TestF18_githubIsNeverAskedThroughAHelperOfTheMachine(t *testing.T) {
	const request = "protocol=https\nhost=github.com\n\n"
	rig := newIdentityRig(t, identityOptions{})

	tools := t.TempDir()
	marker := filepath.ToSlash(filepath.Join(tools, "asked"))
	script := func(name, body string) string {
		p := filepath.Join(tools, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(p)
	}
	stub := script("stub.sh", "echo asked >> \"$1\"\nprintf 'username=stub\\npassword=stub\\n'\n")
	// A gh that answers with the directory it was given, in place of the real one.
	script("gh", "[ \"$1 $2 $3\" = \"auth git-credential get\" ] || exit 0\ncat >/dev/null\n"+
		"printf 'username=member\\npassword=%s\\n' \"$GH_CONFIG_DIR\"\n")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	system := filepath.Join(tools, "system.gitconfig")
	helper := "!sh '" + stub + "' '" + marker + "'"
	for _, key := range []string{"credential.helper", "credential.https://github.com.helper"} {
		rig.git(rig.repo, "config", "--file", system, key, helper)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", system)

	// The stub does answer a git that reads the system configuration.
	control := exec.Command("git", "credential", "fill")
	control.Dir = rig.repo
	control.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=0", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	control.Stdin = strings.NewReader(request)
	if out, err := control.Output(); err != nil || !bytes.Contains(out, []byte("password=stub")) {
		t.Fatalf("the stub helper does not work: %v", err)
	}
	if err := os.Remove(filepath.FromSlash(marker)); err != nil {
		t.Fatal(err)
	}
	// The repository's own configuration names it too.
	rig.git(rig.repo, "config", "credential.https://github.com.helper", helper)

	fill := func(memberID string) (string, error) {
		res, err := rig.runner(memberID).Run(context.Background(), git.Cmd{
			Dir: rig.repo, Sub: "credential", Args: []string{"fill"}, Stdin: []byte(request),
		})
		return strings.ReplaceAll(string(res.Stdout), "\r\n", "\n"), err
	}
	rig.connect(identityAnn, true)
	out, err := fill(identityAnn)
	if err != nil {
		t.Fatalf("fill for a connected member: %v", err)
	}
	if !strings.Contains(out, "password="+rig.ghDir(identityAnn)+"\n") {
		t.Error("the sign-in did not come from gh with the member's directory")
	}
	if _, err := fill(identityBen); err == nil {
		t.Error("a member without GitHub got a sign-in for github.com")
	}
	if _, err := os.Lstat(filepath.FromSlash(marker)); !os.IsNotExist(err) {
		t.Errorf("the helper of the machine was asked: %v", err)
	}
}

func TestF18_theGlobalGitConfigIsTheSameAfterACommitAndAPush(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".gitconfig")
	content := []byte("[user]\n\tname = Global Person\n\temail = global@example.com\n[credential]\n\thelper = store\n")
	if err := os.WriteFile(config, content, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	rig := newIdentityRig(t, identityOptions{git: git.Options{AllowFileProtocol: true}})
	rig.connect(identityAnn, true)
	remote := t.TempDir()
	rig.git(remote, "init", "-q", "--bare", "-b", "main")
	rig.git(rig.repo, "remote", "add", "origin", remote)
	if err := os.WriteFile(filepath.Join(rig.repo, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rig.git(rig.repo, "add", "a.txt")

	committed := rig.call(identityCaller{identityAnn, rpc.RoleMember}, "git.commit",
		map[string]any{"project_id": changeProject, "root": "main", "message": "by Ann"})
	if committed.Error != nil {
		t.Fatalf("commit refused with %s", committed.Error.Data.Code)
	}
	_, err := rig.runner(identityAnn).Run(context.Background(), git.Cmd{
		Dir: rig.repo, Sub: "push", Args: []string{"--porcelain", "origin", "main:main"},
	})
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if rig.git(remote, "rev-parse", "main") != rig.git(rig.repo, "rev-parse", "HEAD") {
		t.Error("the commit did not reach the remote")
	}
	after, err := os.ReadFile(config)
	if err != nil || !bytes.Equal(after, content) {
		t.Errorf("the global git config changed: %v", err)
	}
}
