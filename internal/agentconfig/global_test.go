package agentconfig

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	database "github.com/shipafk/shipafk/internal/store"
)

const (
	m25s3Var    = "M25S3_DIR"
	m25s3Secret = "m25s3-secret"
	m25s3Skill  = "---\nname: deploy\ndescription: Deploys the project.\n---\nDeploy it.\n"
)

// m25s3Plain is an adapter that cannot say where a member's files are.
type m25s3Plain struct {
	agent.AgentAdapter
	files []agent.ConfigFile
}

func (a m25s3Plain) ConfigFiles(agent.Scope, string, agent.Env) []agent.ConfigFile { return a.files }

// m25s3Agent is an adapter with a layout of neutral names.
type m25s3Agent struct {
	m25s3Plain
	owner string
}

func (a m25s3Agent) ConfigFolder(env agent.Env) (string, error) {
	dir := a.owner
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, m25s3Var+"="); ok {
			dir = v
		}
	}
	return dir, nil
}

func (a m25s3Agent) ConfigPath(kind, name string) (string, bool) {
	switch Kind(kind) {
	case KindInstructions:
		return "guide.md", true
	case KindSettings:
		return "prefs.json", true
	case KindRule:
		return "rules/" + name + ".md", true
	case KindSkill:
		return "skills/" + name + "/main.md", true
	case KindCommand:
		return "commands/" + name + ".md", true
	case KindAgent:
		return "agents/" + name + ".md", true
	}
	return "", false
}

// m25s3Env gives each member the folder in dirs, and nothing for a member without one.
type m25s3Env map[string]string

func (e m25s3Env) MemberEnv(_ context.Context, memberID string) (agent.Env, error) {
	if dir, ok := e[memberID]; ok {
		return agent.Env{m25s3Var + "=" + dir}, nil
	}
	return nil, nil
}

type m25s3Rig struct {
	t       *testing.T
	db      *sql.DB
	gen     *id.Generator
	data    string
	env     m25s3Env
	adapter *m25s3Agent
	store   store
}

func m25s3New(t *testing.T) *m25s3Rig {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clk := clock.NewFake(time.UnixMilli(1765000000000))
	r := &m25s3Rig{
		t: t, db: db, gen: id.NewGenerator(clk.Now), data: t.TempDir(), env: m25s3Env{},
		adapter: &m25s3Agent{owner: t.TempDir()},
	}
	r.store = New(Config{Env: r.env, DB: db, DataDir: r.data, Clock: clk}).global
	return r
}

// member adds a member. Everyone but the owner gets a folder of their own.
func (r *m25s3Rig) member(role rpc.Role) (Target, string) {
	r.t.Helper()
	member := r.gen.ULID()
	if _, err := r.db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, ?, ?, 1)`,
		member, "Member", role.String()); err != nil {
		r.t.Fatalf("seed member: %v", err)
	}
	folder := r.adapter.owner
	if role != rpc.RoleOwner {
		folder = filepath.Join(r.data, "members", member, "conf")
		if err := os.MkdirAll(folder, 0o700); err != nil {
			r.t.Fatal(err)
		}
		r.env[member] = folder
	}
	return Target{MemberID: member, Agent: r.adapter}, folder
}

func m25s3ID(t *testing.T, s string) ID {
	t.Helper()
	file, err := ParseID(s)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", s, err)
	}
	return file
}

func (r *m25s3Rig) write(tg Target, spelled, content string) Written {
	r.t.Helper()
	w, err := r.store.write(r.t.Context(), tg, m25s3ID(r.t, spelled), content, nil)
	if err != nil {
		r.t.Fatalf("write %s: %v", spelled, err)
	}
	return w
}

func (r *m25s3Rig) read(tg Target, spelled string) (string, string) {
	r.t.Helper()
	content, etag, err := r.store.read(r.t.Context(), tg, m25s3ID(r.t, spelled))
	if err != nil {
		r.t.Fatalf("read %s: %v", spelled, err)
	}
	return content, etag
}

// refused checks that read, write and, for a kind that can be deleted, delete all give code.
func (r *m25s3Rig) refused(tg Target, spelled, code string) {
	r.t.Helper()
	file := m25s3ID(r.t, spelled)
	content, _, err := r.store.read(r.t.Context(), tg, file)
	m25s3Code(r.t, "read "+spelled, err, code)
	if content != "" {
		r.t.Errorf("read %s returned content with its refusal", spelled)
	}
	_, err = r.store.write(r.t.Context(), tg, file, "{}", nil)
	m25s3Code(r.t, "write "+spelled, err, code)
	if file.Name != "" {
		_, err = r.store.remove(r.t.Context(), tg, file)
		m25s3Code(r.t, "delete "+spelled, err, code)
	}
}

func m25s3Code(t *testing.T, doing string, err error, code string) {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) || re.DataCode != code {
		t.Errorf("%s: error %v, want %s", doing, err, code)
	}
}

func m25s3Put(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// m25s3Holds checks a file without printing what is in it.
func m25s3Holds(t *testing.T, p, want string) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Errorf("reading %s: %v", p, err)
		return
	}
	if string(got) != want {
		t.Errorf("%s does not hold what was expected (%d bytes, want %d)", p, len(got), len(want))
	}
}

func m25s3Link(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func m25s3Mode(t *testing.T, p string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return // Windows has no permission bits
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != want {
		t.Errorf("%s has mode %o, want %o", p, fi.Mode().Perm(), want)
	}
}

// versions is the content of every kept version of one file, oldest first.
func (r *m25s3Rig) versions(tg Target, parts ...string) []string {
	r.t.Helper()
	dir := filepath.Join(append([]string{r.data, "backups", "agent-config", tg.MemberID}, parts...)...)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		m25s3Mode(r.t, p, 0o600)
		b, err := os.ReadFile(p)
		if err != nil {
			r.t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

func TestF21_1_instructionIsInTheFileTheSessionsRead(t *testing.T) {
	r := m25s3New(t)
	for _, role := range []rpc.Role{rpc.RoleOwner, rpc.RoleMember} {
		tg, _ := r.member(role)
		text := "Answer briefly, " + role.String() + ".\n"
		w := r.write(tg, "instructions", text)
		if w.LandingID != nil {
			t.Error("a member's own file has a landing")
		}
		env, err := r.env.MemberEnv(t.Context(), tg.MemberID)
		if err != nil {
			t.Fatal(err)
		}
		folder, err := r.adapter.ConfigFolder(env)
		if err != nil {
			t.Fatal(err)
		}
		m25s3Holds(t, filepath.Join(folder, "guide.md"), text)
		content, etag := r.read(tg, "instructions")
		if content != text || etag != w.Etag {
			t.Errorf("%s: read does not give what was written (etag %q, want %q)", role, etag, w.Etag)
		}
	}
}

func TestF21_B_twoMembersHaveSeparateFiles(t *testing.T) {
	r := m25s3New(t)
	owner, ownerDir := r.member(rpc.RoleOwner)
	admin, adminDir := r.member(rpc.RoleAdmin)
	member, memberDir := r.member(rpc.RoleMember)
	r.write(owner, "instructions", "owner")
	r.write(admin, "instructions", "admin")
	r.write(member, "instructions", "member")
	m25s3Holds(t, filepath.Join(ownerDir, "guide.md"), "owner")
	m25s3Holds(t, filepath.Join(adminDir, "guide.md"), "admin")
	m25s3Holds(t, filepath.Join(memberDir, "guide.md"), "member")
	if got, _ := r.read(admin, "instructions"); got != "admin" {
		t.Error("an admin does not read their own file")
	}
}

func TestF21_B_memberWithoutAFolderNeverReachesTheOwners(t *testing.T) {
	r := m25s3New(t)
	_, ownerDir := r.member(rpc.RoleOwner)
	m25s3Put(t, filepath.Join(ownerDir, "guide.md"), m25s3Secret)
	m25s3Put(t, filepath.Join(ownerDir, "rules", "style.md"), m25s3Secret)
	for _, role := range []rpc.Role{rpc.RoleAdmin, rpc.RoleMember} {
		tg, own := r.member(role)
		for name, folder := range map[string]string{"no variable": "", "the owner's folder": ownerDir, "the member directory itself": filepath.Dir(own)} {
			if folder == "" {
				delete(r.env, tg.MemberID)
			} else {
				r.env[tg.MemberID] = folder
			}
			t.Run(role.String()+" "+name, func(t *testing.T) {
				r.t = t
				r.refused(tg, "instructions", "unavailable")
				r.refused(tg, "rule:style", "unavailable")
				_, err := r.store.list(t.Context(), tg)
				m25s3Code(t, "list", err, "unavailable")
			})
		}
	}
	r.t = t
	m25s3Holds(t, filepath.Join(ownerDir, "guide.md"), m25s3Secret)
	m25s3Holds(t, filepath.Join(ownerDir, "rules", "style.md"), m25s3Secret)
}

func TestF21_B_memberFolderThatLinksToTheOwnersIsRefused(t *testing.T) {
	r := m25s3New(t)
	_, ownerDir := r.member(rpc.RoleOwner)
	m25s3Put(t, filepath.Join(ownerDir, "guide.md"), m25s3Secret)
	tg, own := r.member(rpc.RoleMember)
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	m25s3Link(t, ownerDir, own)
	r.refused(tg, "instructions", "unavailable")
	m25s3Holds(t, filepath.Join(ownerDir, "guide.md"), m25s3Secret)
}

func TestF21_B_unknownMemberIsAnError(t *testing.T) {
	r := m25s3New(t)
	tg := Target{MemberID: r.gen.ULID(), Agent: r.adapter}
	if _, err := r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, "x", nil); err == nil {
		t.Error("a member without a role could write")
	}
	if _, err := os.Stat(filepath.Join(r.adapter.owner, "guide.md")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the owner's folder was written")
	}
}

func TestF21_B_adapterWithoutLayoutIsUnavailable(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	m25s3Put(t, filepath.Join(dir, "guide.md"), m25s3Secret)
	tg.Agent = m25s3Plain{}
	r.refused(tg, "instructions", "unavailable")
	_, err := r.store.list(t.Context(), tg)
	m25s3Code(t, "list", err, "unavailable")
	m25s3Holds(t, filepath.Join(dir, "guide.md"), m25s3Secret)
}

func TestF21_B_kindWithoutAPathIsUnavailable(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	r.refused(tg, "mcp", "unavailable")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("the folder was touched: %d entries, %v", len(entries), err)
	}
}

func TestF21_B_missingFileReadsEmpty(t *testing.T) {
	r := m25s3New(t)
	tg, _ := r.member(rpc.RoleOwner)
	r.adapter.owner = filepath.Join(t.TempDir(), "not-yet")
	for _, spelled := range []string{"instructions", "settings", "rule:style", "skill:deploy"} {
		content, etag := r.read(tg, spelled)
		if content != "" || etag != missingEtag {
			t.Errorf("%s: %d bytes with etag %q, want empty with %q", spelled, len(content), etag, missingEtag)
		}
	}
	if _, err := os.Stat(r.adapter.owner); !errors.Is(err, os.ErrNotExist) {
		t.Error("a read created the folder")
	}
	// The fixed etag is the one a first save sends.
	etag := missingEtag
	if _, err := r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, "new", &etag); err != nil {
		t.Fatalf("write: %v", err)
	}
	m25s3Holds(t, filepath.Join(r.adapter.owner, "guide.md"), "new")
	m25s3Mode(t, r.adapter.owner, 0o700)
}

func TestF21_B_changedEtagIsAConflict(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	p := filepath.Join(dir, "guide.md")
	w := r.write(tg, "instructions", "first")
	m25s3Put(t, p, "changed in a terminal")
	for _, stale := range []string{w.Etag, missingEtag} {
		_, err := r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, "from the app", &stale)
		m25s3Code(t, "write", err, "conflict")
	}
	m25s3Holds(t, p, "changed in a terminal")
	if got := r.versions(tg, "instructions"); len(got) != 0 {
		t.Errorf("a refused save kept %d versions", len(got))
	}
	_, etag := r.read(tg, "instructions")
	if _, err := r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, "from the app", &etag); err != nil {
		t.Fatalf("write with the current etag: %v", err)
	}
	m25s3Holds(t, p, "from the app")
}

func TestF21_B_sizeLimit(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	p := filepath.Join(dir, "guide.md")
	most := strings.Repeat("a", maxConfig)
	r.write(tg, "instructions", most)
	if got, _ := r.read(tg, "instructions"); got != most {
		t.Errorf("read %d bytes, want %d", len(got), maxConfig)
	}
	_, err := r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, most+"a", nil)
	m25s3Code(t, "write", err, "invalid_argument")
	m25s3Holds(t, p, most)
	m25s3Put(t, p, most+"a")
	_, _, err = r.store.read(t.Context(), tg, ID{Kind: KindInstructions})
	m25s3Code(t, "read", err, "invalid_argument")
	_, err = r.store.write(t.Context(), tg, ID{Kind: KindInstructions}, "short", nil)
	m25s3Code(t, "write over a file that is too large", err, "invalid_argument")
	m25s3Holds(t, p, most+"a")
}

func TestF21_B_writeKeepsTheModeAndMakesOwnerOnlyFolders(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	p := filepath.Join(dir, "guide.md")
	m25s3Put(t, p, "old")
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	r.write(tg, "instructions", "new")
	m25s3Mode(t, p, 0o640)
	r.write(tg, "skill:deploy", m25s3Skill)
	m25s3Mode(t, filepath.Join(dir, "skills"), 0o700)
	m25s3Mode(t, filepath.Join(dir, "skills", "deploy"), 0o700)
	m25s3Mode(t, filepath.Join(dir, "skills", "deploy", "main.md"), 0o600)
	for _, folder := range []string{dir, filepath.Join(dir, "skills", "deploy")} {
		left, err := filepath.Glob(filepath.Join(folder, ".*.tmp"))
		if err != nil || len(left) != 0 {
			t.Errorf("temporary files left: %v, %v", left, err)
		}
	}
}

func TestF21_B_previousVersionsAreKept(t *testing.T) {
	r := m25s3New(t)
	tg, _ := r.member(rpc.RoleMember)
	r.write(tg, "instructions", "0")
	if got := r.versions(tg, "instructions"); len(got) != 0 {
		t.Errorf("a new file has %d previous versions", len(got))
	}
	for i := 1; i <= 25; i++ {
		r.write(tg, "instructions", strconv.Itoa(i))
	}
	r.write(tg, "instructions", "25") // the same content again keeps nothing
	var want []string
	for i := 5; i < 25; i++ {
		want = append(want, strconv.Itoa(i))
	}
	if got := r.versions(tg, "instructions"); !slices.Equal(got, want) {
		t.Errorf("kept %d versions, want the newest %d", len(got), len(want))
	}
	m25s3Mode(t, filepath.Join(r.data, "backups", "agent-config", tg.MemberID, "instructions"), 0o700)
	r.write(tg, "rule:style", "a")
	r.write(tg, "rule:style", "b")
	if got := r.versions(tg, "rule", "style"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("a named file kept %d versions, want 1", len(got))
	}
}

func TestF21_B_deleteRemovesAndKeeps(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	for spelled, p := range map[string]string{
		"rule:style": "rules/style.md", "command:test": "commands/test.md", "agent:reviewer": "agents/reviewer.md",
	} {
		full := filepath.Join(dir, filepath.FromSlash(p))
		m25s3Put(t, full, spelled)
		file := m25s3ID(t, spelled)
		landing, err := r.store.remove(t.Context(), tg, file)
		if err != nil || landing != nil {
			t.Fatalf("delete %s: %v, %v", spelled, landing, err)
		}
		if _, err := os.Stat(full); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there", spelled)
		}
		if got := r.versions(tg, string(file.Kind), file.Name); !slices.Equal(got, []string{spelled}) {
			t.Errorf("%s: kept %d versions, want 1", spelled, len(got))
		}
		_, err = r.store.remove(t.Context(), tg, file)
		m25s3Code(t, "delete again", err, "not_found")
	}
}

func TestF21_B_deletedSkillFolderGoesToTheTrash(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	skill := filepath.Join(dir, "skills", "deploy")
	m25s3Put(t, filepath.Join(skill, "main.md"), m25s3Skill)
	m25s3Put(t, filepath.Join(skill, "scripts", "run.sh"), "echo")
	if _, err := r.store.remove(t.Context(), tg, m25s3ID(t, "skill:deploy")); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(skill); !errors.Is(err, os.ErrNotExist) {
		t.Error("the skill folder is still there")
	}
	kept, err := filepath.Glob(filepath.Join(r.data, "trash", tg.MemberID, "*-deploy"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("trash entries: %v, %v", kept, err)
	}
	m25s3Holds(t, filepath.Join(kept[0], "main.md"), m25s3Skill)
	m25s3Holds(t, filepath.Join(kept[0], "scripts", "run.sh"), "echo")
	_, err = r.store.remove(t.Context(), tg, m25s3ID(t, "skill:deploy"))
	m25s3Code(t, "delete again", err, "not_found")
}

func TestF21_B_singleFilesCannotBeDeleted(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	m25s3Put(t, filepath.Join(dir, "guide.md"), "keep")
	m25s3Put(t, filepath.Join(dir, "prefs.json"), "{}")
	for _, spelled := range []string{"instructions", "settings", "mcp"} {
		_, err := r.store.remove(t.Context(), tg, m25s3ID(t, spelled))
		m25s3Code(t, "delete "+spelled, err, "failed_precondition")
	}
	m25s3Holds(t, filepath.Join(dir, "guide.md"), "keep")
	m25s3Holds(t, filepath.Join(dir, "prefs.json"), "{}")
}

func TestF21_B_linkThatPointsOutsideIsRefused(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	outside := t.TempDir()
	secret := filepath.Join(outside, "main.md")
	m25s3Put(t, secret, m25s3Secret)
	m25s3Link(t, secret, filepath.Join(dir, "guide.md"))
	m25s3Link(t, secret, filepath.Join(dir, "rules", "out.md"))
	m25s3Link(t, outside, filepath.Join(dir, "skills", "out"))
	m25s3Link(t, outside, filepath.Join(dir, "commands"))
	m25s3Link(t, filepath.Join(outside, "absent"), filepath.Join(dir, "prefs.json"))
	for _, spelled := range []string{"instructions", "settings", "rule:out", "skill:out", "command:main"} {
		r.refused(tg, spelled, "permission_denied")
	}
	m25s3Holds(t, secret, m25s3Secret)
	if _, err := os.Stat(filepath.Join(outside, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a dangling link was written through")
	}
}

func TestF21_B_denyListedNameCannotBeReadOrWritten(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	denied := []string{".credentials.json", "history.jsonl"}
	for _, name := range denied {
		m25s3Put(t, filepath.Join(dir, name), m25s3Secret)
	}
	// No id spells such a name.
	for _, name := range denied {
		for _, spelled := range []string{name, "rule:" + name, "skill:" + name, "command:../" + name, "agent:../" + name} {
			_, err := ParseID(spelled)
			m25s3Code(t, "ParseID "+spelled, err, "invalid_argument")
		}
	}
	// No id that does parse reaches one.
	for _, spelled := range []string{"instructions", "settings", "rule:history", "command:credentials"} {
		content, _ := r.read(tg, spelled)
		if strings.Contains(content, m25s3Secret) {
			t.Errorf("%s reached a denied file", spelled)
		}
		text := "{}"
		if spelled == "command:credentials" {
			text = "---\nname: credentials\ndescription: A command.\n---\nRun it.\n"
		}
		r.write(tg, spelled, text)
	}
	// Nor does a link that stays inside the folder.
	m25s3Link(t, filepath.Join("..", ".credentials.json"), filepath.Join(dir, "rules", "alias.md"))
	m25s3Link(t, "..", filepath.Join(dir, "skills", "alias"))
	r.refused(tg, "rule:alias", "permission_denied")
	r.refused(tg, "skill:alias", "permission_denied")
	for _, name := range denied {
		m25s3Holds(t, filepath.Join(dir, name), m25s3Secret)
	}
}

func TestF21_B_listKeepsOnlyFilesOfTheLayout(t *testing.T) {
	r := m25s3New(t)
	tg, dir := r.member(rpc.RoleOwner)
	m25s3Put(t, filepath.Join(dir, "rules", "style.md"), "a")
	m25s3Put(t, filepath.Join(dir, "skills", "deploy", "main.md"), m25s3Skill)
	m25s3Link(t, filepath.Join(dir, "rules", "style.md"), filepath.Join(dir, "rules", "linked.md"))
	r.adapter.files = []agent.ConfigFile{
		{Kind: "instructions", Path: "guide.md"},
		{Kind: "rule", Path: "rules/style.md"},
		{Kind: "skill", Path: "skills/deploy/main.md"},
		{Kind: "rule", Path: "rules/linked.md"},
		{Kind: "rule", Path: "elsewhere/style.md"},
		{Kind: "rule", Path: "rules/Capital.md"},
		{Kind: "mcp", Path: "servers.json"},
		{Kind: "settings", Path: filepath.ToSlash(filepath.Join(t.TempDir(), "managed.json"))},
		{Kind: "history", Path: "history.jsonl"},
	}
	got, err := r.store.list(t.Context(), tg)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []File{
		{ID: "instructions", Path: "guide.md", Exists: false},
		{ID: "rule:style", Path: "rules/style.md", Exists: true},
		{ID: "skill:deploy", Path: "skills/deploy/main.md", Exists: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("list = %+v, want %+v", got, want)
	}
}
