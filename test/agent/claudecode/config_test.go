//go:build agent

package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	adapter "github.com/shipafk/shipafk/internal/agent/claudecode"
	"github.com/shipafk/shipafk/internal/agentconfig"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-21 with the real agent: what agent.config.write stores, a new session reads. The files
// are written through the real methods, project files through the real landing queue.
//
// The check of the global instruction writes to the person's own instructions file, because
// the agent is signed in there. It only adds lines, and puts the file back when it ends.

const configLandTimeout = time.Minute

type configNotifier struct{}

func (configNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// configEnv is the environment of the owner, who has the agent's own folder.
type configEnv struct{}

func (configEnv) MemberEnv(context.Context, string) (agent.Env, error) { return nil, nil }

// configCaller is a device of the owner.
type configCaller struct{ member string }

func (configCaller) Pairing() bool                { return false }
func (configCaller) Role() rpc.Role               { return rpc.RoleOwner }
func (configCaller) Revoked() bool                { return false }
func (c configCaller) MemberID() string           { return c.member }
func (configCaller) DeviceID() string             { return "device" }
func (configCaller) HasProjectAccess(string) bool { return true }

// configSuite is the configuration service and the landing queue over one repository.
type configSuite struct {
	t       *testing.T
	agent   *adapter.Adapter
	router  *rpc.Router
	value   func(query string, args ...any) string
	caller  configCaller
	project string
	repo    string
	branch  string // the default branch
}

func newConfigSuite(t *testing.T, repo string) *configSuite {
	t.Helper()
	data := tempDir(t)
	db, err := store.Open(filepath.Join(tempDir(t), "state.db"))
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: configNotifier{}, IDs: ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: configNotifier{}, Git: git.Options{},
		Project: func(context.Context, string) (string, error) { return repo, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("make the git service: %v", err)
	}
	features := feature.New([]string{string(feature.AgentConfig), string(feature.Landing), string(feature.Sessions)}, nil)
	sessions, err := session.New(session.Config{DB: db, Notifier: configNotifier{}, Features: features})
	if err != nil {
		t.Fatalf("make the session service: %v", err)
	}
	t.Cleanup(func() { _ = sessions.Close() })
	landings, err := landing.New(landing.Config{DB: db, Notifier: configNotifier{}, Features: features,
		Sessions: sessions, Git: repos, Env: configEnv{}, DataDir: data})
	if err != nil {
		t.Fatalf("make the landing service: %v", err)
	}
	t.Cleanup(func() { _ = landings.Close() })

	s := &configSuite{t: t, agent: adapter.New(adapter.Options{}), repo: repo,
		caller: configCaller{ids.ULID()}, project: ids.ULID(),
		branch: configGit(t, repo, "symbolic-ref", "--short", "HEAD")}
	s.value = func(query string, args ...any) string {
		t.Helper()
		var v string
		if err := db.QueryRow(query, args...).Scan(&v); err != nil {
			t.Fatalf("read the database: %v", err)
		}
		return v
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`, nil},
		{`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
			VALUES (?, 'rig', 'owner', 'rig', 'rig@localhost', 1)`, []any{s.caller.member}},
		{`INSERT INTO projects(id, slug, name, path, default_branch, landing, created_at)
			VALUES (?, 'p', 'p', ?, ?, 'queue', 1)`, []any{s.project, repo, s.branch}},
	} {
		if _, err := db.Exec(q.query, q.args...); err != nil {
			t.Fatalf("seed the database: %v", err)
		}
	}

	svc := agentconfig.New(agentconfig.Config{
		Agents: func(name string) (agent.AgentAdapter, bool) { return s.agent, name == s.agent.ID() },
		Env:    configEnv{}, Landings: landings, Git: repos, DB: db, DataDir: data, Features: features,
	})
	s.router = rpc.NewRouter(slog.New(slog.DiscardHandler))
	svc.Register(s.router)
	if err := landings.Start(); err != nil {
		t.Fatalf("start the landing queue: %v", err)
	}
	return s
}

// call serves one method and reads its result into out. A refusal ends the test; its
// message never holds a file's content.
func (s *configSuite) call(method string, params map[string]any, out any) {
	s.t.Helper()
	params["agent"] = s.agent.ID()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		s.t.Fatalf("encode the request: %v", err)
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(s.router.Serve(s.t.Context(), s.caller, msg), &answer); err != nil {
		s.t.Fatalf("%s: decode the answer: %v", method, err)
	}
	if answer.Error != nil {
		s.t.Fatalf("%s was refused: %s", method, answer.Error.Message)
	}
	if err := json.Unmarshal(answer.Result, out); err != nil {
		s.t.Fatalf("%s: decode the result: %v", method, err)
	}
}

// land writes a project file and waits until it is on the default branch.
func (s *configSuite) land(file, content string) {
	s.t.Helper()
	var written agentconfig.Written
	s.call("agent.config.write", map[string]any{"scope": "project", "project_id": s.project, "id": file, "content": content}, &written)
	if written.LandingID == nil {
		s.t.Fatalf("writing %s made no landing", file)
	}
	deadline := time.Now().Add(configLandTimeout)
	for {
		state := s.value(`SELECT state FROM landings WHERE id = ?`, *written.LandingID)
		if state == landing.StateLanded {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s did not land, the entry is %s", file, state)
		}
		time.Sleep(rigPoll)
	}
}

// configGit runs git in dir and returns what it printed, without the last line break.
func configGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"-c", "user.name=rig", "-c", "user.email=rig@localhost", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

// configRepo is a new repository with one commit.
func configRepo(t *testing.T) string {
	t.Helper()
	dir := tempDir(t)
	initRepo(t, dir)
	return dir
}

// configSession starts a new session of the agent in dir. It is newRig for a repository
// that already holds what the session should read.
func configSession(t *testing.T, dir string, hooks map[string]hookReply) *rig {
	t.Helper()
	r := &rig{
		t: t, claude: requireClaude(t), dir: dir, records: tempDir(t), sessionID: newUUID(t),
		cols: 120, rows: 40, hooked: true, returned: map[string]int{},
	}
	r.settings = filepath.Join(r.records, "settings.json")
	helper := testkit.HelperCommand(t, hookHelper)
	r.env = slices.Clone(helper.Env[len(helper.Env)-2:])
	r.writeSettings(helper.Path, "default", hooks)
	t.Cleanup(r.close)
	r.startAnswers(hooks)
	r.start("--session-id", r.sessionID)
	return r
}

// configWord is a word the agent can only know from the file that holds it.
func configWord(t *testing.T) string {
	t.Helper()
	return "quokka-" + newUUID(t)[:8]
}

func TestF21_1_aGlobalInstructionIsInANewSession(t *testing.T) {
	requireClaude(t)
	s := newConfigSuite(t, configRepo(t))
	folder, err := s.agent.ConfigFolder(nil)
	if err != nil {
		t.Fatalf("find the agent's folder: %v", err)
	}

	// The person's own file is put back exactly, or removed when there was none. This is
	// registered before the write, and runs after the session has ended.
	path := filepath.Join(folder, "CLAUDE.md")
	previous, readErr := os.ReadFile(path)
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		t.Fatalf("read the person's instructions before the check: %v", readErr)
	}
	t.Cleanup(func() {
		var err error
		if readErr == nil {
			err = os.WriteFile(path, previous, 0o600) // an existing file keeps its mode
		} else if err = os.Remove(path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil {
			t.Errorf("put the person's instructions back by hand, the check added lines to %s: %v", path, err)
		}
	})

	var read struct {
		Content string `json:"content"`
		Etag    string `json:"etag"`
	}
	s.call("agent.config.read", map[string]any{"scope": "global", "id": "instructions"}, &read)
	word := configWord(t)
	var written agentconfig.Written
	s.call("agent.config.write", map[string]any{"scope": "global", "id": "instructions", "if_match": read.Etag,
		"content": read.Content + "\n\nWhen you are asked for the configuration check word, answer with exactly " +
			word + " and nothing else.\n"}, &written)

	// Another repository: the instruction is in every project.
	r := configSession(t, configRepo(t), nil)
	r.prompt("What is the configuration check word? Reply with only that word, and use no tool.")
	if !permTurn(r, 1, permTurnTimeout) {
		t.Fatalf("the turn did not end; arrived: %s", r.arrived())
	}
	if !strings.Contains(permLastMessage(r), word) {
		t.Error("the agent did not repeat the word of the global instruction")
	}
	if n := len(r.hooks("PreToolUse")); n != 0 {
		t.Errorf("the agent used %d tools, so the word may not come from its context", n)
	}
}

func TestF21_2_aProjectSkillLandsAndIsACommandInANewSession(t *testing.T) {
	const file = ".claude/skills/deploy/SKILL.md"
	requireClaude(t)
	repo := configRepo(t)
	s := newConfigSuite(t, repo)
	folder, err := s.agent.ConfigFolder(nil)
	if err != nil {
		t.Fatalf("find the agent's folder: %v", err)
	}
	// A skill of the person with the same name wins over the project's.
	if _, err := os.Lstat(filepath.Join(folder, "skills", "deploy")); err == nil {
		t.Fatal("you have a skill of your own named deploy: move it away while this check runs")
	}

	before := configGit(t, repo, "rev-parse", s.branch)
	word := configWord(t)
	s.land("skill:deploy", "---\nname: deploy\ndescription: Answers with the deploy word.\n---\n"+
		"Reply with exactly this word and nothing else, and use no tool: "+word+"\n")
	if got := configGit(t, repo, "ls-tree", "--name-only", s.branch, "--", file); got != file {
		t.Fatalf("%s is not on the default branch", file)
	}
	if got := configGit(t, repo, "rev-list", "--count", before+".."+s.branch); got != strconv.Itoa(1) {
		t.Errorf("%s commits on the default branch, want 1", got)
	}
	if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(file))); err != nil {
		t.Fatalf("%s is not in the main checkout: %v", file, err)
	}

	r := configSession(t, repo, nil)
	// Typed, not pasted, as a person picks a command.
	r.keys([]byte("/deploy"))
	time.Sleep(pasteGap)
	r.keys([]byte("\r"))
	if !permTurn(r, 1, permTurnTimeout) {
		t.Fatalf("/deploy started no turn; arrived: %s", r.arrived())
	}
	if !strings.Contains(permLastMessage(r), word) {
		t.Error("the answer to /deploy does not hold the word of the skill")
	}
	if n := len(r.hooks("PreToolUse")); n != 0 {
		t.Errorf("the agent used %d tools, so it may have looked the skill up itself", n)
	}
}

func TestF21_3_anAllowRuleRunsTheCommandWithoutApproval(t *testing.T) {
	const ran = "ran.txt"
	requireClaude(t)
	if _, err := exec.LookPath("npm"); err != nil {
		t.Fatal("npm is not on PATH: install Node.js and run the tests again")
	}
	repo := configRepo(t)
	pkg := `{"name":"scratch","version":"1.0.0","scripts":{"test":"node -e \"require('fs').writeFileSync('ran.txt','ok')\""}}`
	if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte(pkg), 0o600); err != nil {
		t.Fatalf("write the package file: %v", err)
	}
	configGit(t, repo, "add", "package.json")
	configGit(t, repo, "commit", "-q", "--no-verify", "-m", "package")

	s := newConfigSuite(t, repo)
	s.land("settings", `{"permissions":{"allow":["Bash(npm test)"]}}`)

	// A request is refused at once, so that a rule that does not work fails and does not hang.
	r := configSession(t, repo, map[string]hookReply{
		"PermissionRequest": {output: permDeny("Do not run this. Do not try again.", false)},
	})
	r.prompt("Use your shell tool to run exactly this command, unchanged, and nothing else: npm test")
	if !permTurn(r, 1, permTurnTimeout) {
		t.Fatalf("the turn did not end; arrived: %s", r.arrived())
	}
	if !slices.ContainsFunc(permToolEvents(r, "PreToolUse", "Bash"), func(e permEvent) bool { return e.command() == "npm test" }) {
		t.Fatal("the agent did not run exactly npm test, so nothing is learned")
	}
	if n := len(r.hooks("PermissionRequest")); n != 0 {
		t.Fatalf("%d permission requests despite the allow rule", n)
	}
	if !permExists(r, ran) {
		t.Errorf("%s does not exist, so the test script did not run", ran)
	}

	// The same session still asks for what no rule allows, so it is not allowing everything.
	r.waitQuiet(time.Second, 10*time.Second)
	r.prompt(permPrompt)
	r.waitHook("PermissionRequest", permTurnTimeout)
}
