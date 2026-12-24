package claudecode

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
)

// cfgSetup isolates a test from the machine: no configuration variable in the daemon's
// environment and no managed file. It returns the adapter and the managed folder.
func cfgSetup(t *testing.T, home string) (*Adapter, string) {
	t.Helper()
	t.Setenv(ConfigDirVar, "")
	managed := t.TempDir()
	was := managedDir
	managedDir = func() string { return managed }
	t.Cleanup(func() { managedDir = was })
	return New(Options{Home: home}), managed
}

// cfgWrite creates the files, given with forward slashes, below root.
func cfgWrite(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func cfgEnv(dir string) agent.Env { return agent.Env{ConfigDirVar + "=" + dir} }

// cfgCheck compares the entries, all below root and writable, as "kind path" lines, with a
// leading "pattern " for a pattern entry.
func cfgCheck(t *testing.T, got []agent.ConfigFile, root string, want []string) {
	t.Helper()
	var lines []string
	for _, f := range got {
		if f.Root != root {
			t.Errorf("%s %s has root %q, want %q", f.Kind, f.Path, f.Root, root)
		}
		if f.ReadOnly {
			t.Errorf("%s %s is read-only", f.Kind, f.Path)
		}
		if strings.Contains(f.Path, `\`) {
			t.Errorf("path %q has a backslash", f.Path)
		}
		line := f.Kind + " " + f.Path
		if f.Pattern {
			line = "pattern " + line
		}
		lines = append(lines, line)
	}
	if !slices.Equal(lines, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

var cfgGlobalFiles = []string{
	"CLAUDE.md", "settings.json", "rules/style.md", "skills/deploy/SKILL.md",
	"skills/deploy/reference.md", "commands/test.md", "agents/reviewer.md",
}

var cfgGlobalWant = []string{
	"instructions CLAUDE.md",
	"pattern rule rules/*.md", "rule rules/style.md",
	"pattern skill skills/*/SKILL.md", "skill skills/deploy/SKILL.md",
	"pattern command commands/*.md", "command commands/test.md",
	"pattern agent agents/*.md", "agent agents/reviewer.md",
	"settings settings.json",
}

var cfgProjectFiles = []string{
	"CLAUDE.md", ".mcp.json", ".claude/settings.json", ".claude/rules/style.md",
	".claude/skills/deploy/SKILL.md", ".claude/commands/test.md", ".claude/agents/reviewer.md",
}

var cfgProjectWant = []string{
	"instructions CLAUDE.md",
	"pattern rule .claude/rules/*.md", "rule .claude/rules/style.md",
	"pattern skill .claude/skills/*/SKILL.md", "skill .claude/skills/deploy/SKILL.md",
	"pattern command .claude/commands/*.md", "command .claude/commands/test.md",
	"pattern agent .claude/agents/*.md", "agent .claude/agents/reviewer.md",
	"settings .claude/settings.json",
	"mcp .mcp.json",
}

func TestF21_configFilesGlobalEveryKindAndNoMCP(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	dir := t.TempDir()
	cfgWrite(t, dir, cfgGlobalFiles...)
	cfgWrite(t, dir, ".mcp.json", ".claude.json")
	cfgCheck(t, a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)), dir, cfgGlobalWant)
}

func TestF21_configFilesProjectEveryKind(t *testing.T) {
	a, managed := cfgSetup(t, t.TempDir())
	cfgWrite(t, managed, "managed-settings.json") // global only
	dir := t.TempDir()
	cfgWrite(t, dir, cfgProjectFiles...)
	cfgCheck(t, a.ConfigFiles(agent.ScopeProject, dir, nil), dir, cfgProjectWant)
	// The member's environment plays no part.
	cfgCheck(t, a.ConfigFiles(agent.ScopeProject, dir, cfgEnv(t.TempDir())), dir, cfgProjectWant)
}

// An empty folder, and one that does not exist, give the entries that are always there and
// one pattern for each named kind. Nothing is created.
func TestF21_configFilesEmptyFolders(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		cfgCheck(t, a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)), dir, []string{
			"instructions CLAUDE.md",
			"pattern rule rules/*.md", "pattern skill skills/*/SKILL.md",
			"pattern command commands/*.md", "pattern agent agents/*.md",
			"settings settings.json",
		})
		cfgCheck(t, a.ConfigFiles(agent.ScopeProject, dir, nil), dir, []string{
			"instructions CLAUDE.md",
			"pattern rule .claude/rules/*.md", "pattern skill .claude/skills/*/SKILL.md",
			"pattern command .claude/commands/*.md", "pattern agent .claude/agents/*.md",
			"settings .claude/settings.json",
			"mcp .mcp.json",
		})
	}
	missing := filepath.Join(t.TempDir(), "missing")
	a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(missing))
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("the folder was created: %v", err)
	}
}

func TestF21_configFilesDenyListIsNeverReturned(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	private := []string{
		".claude.json", ".claude.json.backup", ".credentials.json", ".config.json", "history.jsonl",
		"remote-settings.json", "projects/p/session.jsonl", "projects/p/memory/MEMORY.md",
		"backups/.claude.json.backup.1", "file-history/s/a.md", "sessions/1.json",
		"rules/history.jsonl", "rules/.credentials.json", "commands/.claude.json",
		"agents/session.jsonl", "skills/deploy/.credentials.json",
	}
	global := t.TempDir()
	cfgWrite(t, global, cfgGlobalFiles...)
	cfgWrite(t, global, private...)
	cfgCheck(t, a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(global)), global, cfgGlobalWant)

	project := t.TempDir()
	cfgWrite(t, project, cfgProjectFiles...)
	cfgWrite(t, project, private...)
	for _, f := range private {
		cfgWrite(t, project, ".claude/"+f)
	}
	cfgCheck(t, a.ConfigFiles(agent.ScopeProject, project, nil), project, cfgProjectWant)
}

func TestF21_configFilesDenied(t *testing.T) {
	for _, p := range []string{
		".claude.json", ".CLAUDE.JSON", ".claude.json.backup", ".credentials.json",
		".claude/.credentials.json", ".config.json", "history.jsonl", "remote-settings.json",
		"rules/a.jsonl", "projects/p/memory/MEMORY.md", "Projects/x.md", "backups/a", "sessions/a",
		"file-history/a", "paste-cache/a", "image-cache/a", "uploads/a", "shell-snapshots/a",
		"session-env/a", "debug/a", "todos/a", "tasks/a",
	} {
		if !denied(p) {
			t.Errorf("denied(%q) = false", p)
		}
	}
	for _, p := range []string{
		"CLAUDE.md", "settings.json", ".claude/settings.json", ".mcp.json", "skills/tasks/SKILL.md",
		".claude/skills/projects/SKILL.md", "rules/history.md", "commands/debug.md",
	} {
		if denied(p) {
			t.Errorf("denied(%q) = true", p)
		}
	}
}

func TestF21_configFilesOnlyRegularMarkdownAndSkillFolders(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	dir := t.TempDir()
	cfgWrite(t, dir,
		"rules/notes.txt", "rules/.hidden.md", "rules/sub/nested.md", "rules/folder.md/x",
		"skills/loose.md", "skills/empty/readme.md", "skills/.trash/SKILL.md",
		"skills/wrong/SKILL.md/x",
	)
	cfgCheck(t, a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)), dir, []string{
		"instructions CLAUDE.md",
		"pattern rule rules/*.md", "pattern skill skills/*/SKILL.md",
		"pattern command commands/*.md", "pattern agent agents/*.md",
		"settings settings.json",
	})
}

// Creating a link on Windows needs the symlink privilege, as in the confine tests.
func TestF21_configFilesNoLinks(t *testing.T) {
	a, managed := cfgSetup(t, t.TempDir())
	outside := t.TempDir()
	cfgWrite(t, outside, "file.md", "skill/SKILL.md", "folder/a.md", "claude/rules/a.md", "claude/skills/s/SKILL.md")
	link := func(target, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, filepath.FromSlash(target)), name); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}

	global := t.TempDir()
	link("file.md", filepath.Join(global, "rules", "linked.md"))
	link("skill", filepath.Join(global, "skills", "linked"))
	link("skill/SKILL.md", filepath.Join(global, "skills", "half", "SKILL.md"))
	link("folder", filepath.Join(global, "commands"))
	link("folder", filepath.Join(global, "agents"))
	link("file.md", filepath.Join(managed, "managed-settings.json"))
	cfgCheck(t, a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(global)), global, []string{
		"instructions CLAUDE.md",
		"pattern rule rules/*.md", "pattern skill skills/*/SKILL.md",
		"pattern command commands/*.md", "pattern agent agents/*.md",
		"settings settings.json",
	})

	project := t.TempDir()
	link("claude", filepath.Join(project, ".claude"))
	cfgCheck(t, a.ConfigFiles(agent.ScopeProject, project, nil), project, []string{
		"instructions CLAUDE.md",
		"pattern rule .claude/rules/*.md", "pattern skill .claude/skills/*/SKILL.md",
		"pattern command .claude/commands/*.md", "pattern agent .claude/agents/*.md",
		"settings .claude/settings.json",
		"mcp .mcp.json",
	})
}

func TestF21_configFilesAtMost200ExistingPerKind(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	dir := t.TempDir()
	for i := range maxPerKind + 5 {
		cfgWrite(t, dir,
			fmt.Sprintf("rules/r%03d.md", i), fmt.Sprintf("skills/s%03d/SKILL.md", i),
			fmt.Sprintf("commands/c%03d.md", i), fmt.Sprintf("agents/a%03d.md", i))
	}
	count, patterns := map[string]int{}, map[string]int{}
	for _, f := range a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)) {
		if f.Pattern {
			patterns[f.Kind]++
		} else {
			count[f.Kind]++
		}
	}
	for _, kind := range []string{"rule", "skill", "command", "agent"} {
		if count[kind] != 200 || patterns[kind] != 1 {
			t.Errorf("%s: %d files and %d patterns, want 200 and 1", kind, count[kind], patterns[kind])
		}
	}
}

func TestF21_configFilesManagedSettings(t *testing.T) {
	a, managed := cfgSetup(t, t.TempDir())
	dir := t.TempDir()
	find := func() []agent.ConfigFile {
		return slices.DeleteFunc(a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)),
			func(f agent.ConfigFile) bool { return f.Kind != "managed" })
	}
	if got := find(); len(got) != 0 {
		t.Errorf("without the file: %+v", got)
	}
	if err := os.Mkdir(filepath.Join(managed, "managed-settings.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := find(); len(got) != 0 {
		t.Errorf("with a folder of that name: %+v", got)
	}
	if err := os.Remove(filepath.Join(managed, "managed-settings.json")); err != nil {
		t.Fatal(err)
	}
	cfgWrite(t, managed, "managed-settings.json")
	want := []agent.ConfigFile{{Kind: "managed", Root: managed, Path: "managed-settings.json", ReadOnly: true}}
	if got := find(); !slices.Equal(got, want) {
		t.Errorf("with the file: %+v, want %+v", got, want)
	}
}

func TestF21_configFilesManagedFolderOfEachSystem(t *testing.T) {
	for goos, want := range map[string]string{
		"darwin":  "/Library/Application Support/ClaudeCode",
		"linux":   "/etc/claude-code",
		"windows": `C:\Program Files\ClaudeCode`,
	} {
		if got := managedDirFor(goos); got != want {
			t.Errorf("managedDirFor(%q) = %q, want %q", goos, got, want)
		}
	}
}

func TestF21_configFilesEachMemberHasTheirOwnRoot(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	t.Setenv(ConfigDirVar, t.TempDir()) // the member's variable wins over the daemon's
	one, two := t.TempDir(), t.TempDir()
	for _, dir := range []string{one, two} {
		got := a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir))
		if len(got) == 0 || got[0].Root != dir {
			t.Errorf("root of %+v, want %q", got, dir)
		}
	}
	env := agent.Env{ConfigDirVar + "=" + one, "OTHER=1", ConfigDirVar + "=" + two}
	if got := a.ConfigFiles(agent.ScopeGlobal, "", env); len(got) == 0 || got[0].Root != two {
		t.Errorf("the last entry must win: %+v", got)
	}
}

func TestF21_configFilesOwnerFallback(t *testing.T) {
	home := t.TempDir()
	a, _ := cfgSetup(t, home)
	root := func(a *Adapter) string {
		t.Helper()
		got := a.ConfigFiles(agent.ScopeGlobal, "", agent.Env{"OTHER=1"})
		if len(got) == 0 {
			t.Fatal("no entries")
		}
		return got[0].Root
	}
	if got, want := root(a), filepath.Join(home, ".claude"); got != want {
		t.Errorf("with Home: %q, want %q", got, want)
	}

	system := t.TempDir()
	t.Setenv("HOME", system)
	t.Setenv("USERPROFILE", system)
	if got, want := root(New(Options{})), filepath.Join(system, ".claude"); got != want {
		t.Errorf("without Home: %q, want %q", got, want)
	}

	daemon := t.TempDir()
	t.Setenv(ConfigDirVar, daemon)
	if got := root(a); got != daemon {
		t.Errorf("with the daemon's variable: %q, want %q", got, daemon)
	}
}

func TestF21_configFilesRefusesRelativeFolders(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	t.Setenv(ConfigDirVar, t.TempDir())
	// A variable the member has is final: the daemon's folder is not used instead.
	for _, dir := range []string{"", "relative/folder"} {
		if got := a.ConfigFiles(agent.ScopeGlobal, "", cfgEnv(dir)); got != nil {
			t.Errorf("global %q: %+v", dir, got)
		}
		if got := a.ConfigFiles(agent.ScopeProject, dir, nil); got != nil {
			t.Errorf("project %q: %+v", dir, got)
		}
	}
	if got := a.ConfigFiles(agent.Scope("other"), t.TempDir(), nil); got != nil {
		t.Errorf("unknown scope: %+v", got)
	}
	t.Setenv(ConfigDirVar, "relative")
	if got := a.ConfigFiles(agent.ScopeGlobal, "", nil); got != nil {
		t.Errorf("relative daemon variable: %+v", got)
	}
}

func TestF21_configFilesVariableNameCase(t *testing.T) {
	a, _ := cfgSetup(t, t.TempDir())
	daemon, member := t.TempDir(), t.TempDir()
	t.Setenv(ConfigDirVar, daemon)
	want := daemon
	if runtime.GOOS == "windows" {
		want = member
	}
	got := a.ConfigFiles(agent.ScopeGlobal, "", agent.Env{strings.ToLower(ConfigDirVar) + "=" + member})
	if len(got) == 0 || got[0].Root != want {
		t.Errorf("%+v, want root %q", got, want)
	}
}
