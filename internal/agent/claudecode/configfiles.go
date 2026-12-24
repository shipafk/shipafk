package claudecode

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

// The kinds of configuration files, as the ids of the protocol name them.
const (
	kindInstructions = "instructions"
	kindRule         = "rule"
	kindSkill        = "skill"
	kindCommand      = "command"
	kindAgent        = "agent"
	kindSettings     = "settings"
	kindMCP          = "mcp"
	kindManaged      = "managed"
)

// Where the agent keeps its configuration, per its public documentation:
// https://code.claude.com/docs/en/claude-directory (every file below),
// https://code.claude.com/docs/en/memory (instructions and rules),
// https://code.claude.com/docs/en/skills (skills and commands),
// https://code.claude.com/docs/en/sub-agents (agents),
// https://code.claude.com/docs/en/settings (settings),
// https://code.claude.com/docs/en/mcp (the project's MCP file) and
// https://code.claude.com/docs/en/managed-settings (the organisation's file).
const (
	instructionsFile    = "CLAUDE.md"
	settingsFile        = "settings.json"
	projectFolder       = ".claude"
	projectMCPFile      = ".mcp.json"
	skillFile           = "SKILL.md"
	managedSettingsFile = "managed-settings.json"
	markdownExt         = ".md"
)

// maxPerKind is the most existing files one kind lists.
const maxPerKind = 200

// The deny list: what holds credentials, account data, history or transcripts. None of it
// is ever listed. The user-level MCP servers live in .claude.json beside the account data,
// so a member's own configuration has no MCP file.
var (
	// deniedNames are refused wherever they are.
	deniedNames = []string{".claude.json", ".credentials.json", ".config.json", "history.jsonl", "remote-settings.json"}
	// deniedPrefixes cover the copies of the account file.
	deniedPrefixes = []string{".claude.json."}
	// deniedSuffixes cover transcripts.
	deniedSuffixes = []string{".jsonl"}
	// deniedFolders are refused at the top of a configuration folder only, so that a skill
	// may still have one of these names.
	deniedFolders = []string{
		"backups", "debug", "file-history", "image-cache", "paste-cache", "projects",
		"session-env", "sessions", "shell-snapshots", "tasks", "todos", "uploads",
	}
)

// denied reports whether rel, a slash-separated path below a root, is on the deny list.
// Case is ignored, as the file systems of macOS and Windows ignore it.
func denied(rel string) bool {
	parts := strings.Split(strings.ToLower(rel), "/")
	if len(parts) > 1 && slices.Contains(deniedFolders, parts[0]) {
		return true
	}
	for _, part := range parts {
		if slices.Contains(deniedNames, part) ||
			slices.ContainsFunc(deniedPrefixes, func(p string) bool { return strings.HasPrefix(part, p) }) ||
			slices.ContainsFunc(deniedSuffixes, func(s string) bool { return strings.HasSuffix(part, s) }) {
			return true
		}
	}
	return false
}

// managedDir is the system folder of the organisation's settings. Tests replace it.
var managedDir = func() string { return managedDirFor(runtime.GOOS) }

func managedDirFor(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	default:
		return "/etc/claude-code"
	}
}

// ConfigFiles lists the configuration files of one scope: the member's own, found through
// memberEnv, or those of the project in projectDir. It reads no file and creates nothing.
// The instructions and settings, and a project's MCP file, are listed whether or not they
// exist. Every other file is listed only when it is a regular file that no link leads to.
// It returns nil when the folder of the scope is not an absolute path.
func (a *Adapter) ConfigFiles(scope agent.Scope, projectDir string, memberEnv agent.Env) []agent.ConfigFile {
	var root, prefix string
	switch scope {
	case agent.ScopeGlobal:
		root = a.configDir(memberEnv)
	case agent.ScopeProject:
		root, prefix = projectDir, projectFolder
	default:
		return nil
	}
	if !filepath.IsAbs(root) {
		return nil
	}
	root = filepath.Clean(root)

	files := []agent.ConfigFile{{Kind: kindInstructions, Root: root, Path: instructionsFile}}
	files = append(files, markdownFiles(root, kindRule, path.Join(prefix, "rules"))...)
	files = append(files, skillFiles(root, path.Join(prefix, "skills"))...)
	files = append(files, markdownFiles(root, kindCommand, path.Join(prefix, "commands"))...)
	files = append(files, markdownFiles(root, kindAgent, path.Join(prefix, "agents"))...)
	files = append(files, agent.ConfigFile{Kind: kindSettings, Root: root, Path: path.Join(prefix, settingsFile)})
	if scope == agent.ScopeProject {
		files = append(files, agent.ConfigFile{Kind: kindMCP, Root: root, Path: projectMCPFile})
	} else if f, ok := managedSettings(); ok {
		files = append(files, f)
	}
	return slices.DeleteFunc(files, func(f agent.ConfigFile) bool { return denied(f.Path) })
}

// configDir is the member's configuration folder: the one memberEnv names, else the one the
// daemon's environment names (the owner's sessions inherit it), else the default under the
// home folder. A variable that memberEnv sets is final, even when its value is unusable, so
// that a member never gets the owner's folder by mistake.
func (a *Adapter) configDir(memberEnv agent.Env) string {
	for _, kv := range slices.Backward(memberEnv) {
		name, value, ok := strings.Cut(kv, "=")
		// Windows ignores the case of a variable's name.
		if ok && (name == ConfigDirVar || runtime.GOOS == "windows" && strings.EqualFold(name, ConfigDirVar)) {
			return value
		}
	}
	if dir := os.Getenv(ConfigDirVar); dir != "" {
		return dir
	}
	home := a.opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, projectFolder)
}

// markdownFiles is the pattern entry of a kind kept as <dir>/<name>.md, followed by the
// files that exist, in name order.
func markdownFiles(root, kind, dir string) []agent.ConfigFile {
	files := []agent.ConfigFile{{Kind: kind, Root: root, Path: dir + "/*" + markdownExt, Pattern: true}}
	for _, e := range entries(root, dir) {
		if len(files) > maxPerKind { // the pattern is not counted
			break
		}
		name := e.Name()
		rel := dir + "/" + name
		if !e.Type().IsRegular() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, markdownExt) || denied(rel) {
			continue
		}
		files = append(files, agent.ConfigFile{Kind: kind, Root: root, Path: rel})
	}
	return files
}

// skillFiles is the pattern entry of the skills, followed by the SKILL.md of each folder in
// dir that has one, in name order.
func skillFiles(root, dir string) []agent.ConfigFile {
	files := []agent.ConfigFile{{Kind: kindSkill, Root: root, Path: dir + "/*/" + skillFile, Pattern: true}}
	for _, e := range entries(root, dir) {
		if len(files) > maxPerKind { // the pattern is not counted
			break
		}
		// A link or a Windows junction is not a folder here.
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		rel := dir + "/" + e.Name() + "/" + skillFile
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() || denied(rel) {
			continue
		}
		files = append(files, agent.ConfigFile{Kind: kindSkill, Root: root, Path: rel})
	}
	return files
}

// entries reads the folder dir below root. It returns nothing when the folder is missing or
// unreadable, or when it or a folder between it and root is a link.
func entries(root, dir string) []os.DirEntry {
	full := root
	for _, elem := range strings.Split(dir, "/") {
		full = filepath.Join(full, elem)
		if fi, err := os.Lstat(full); err != nil || !fi.IsDir() {
			return nil
		}
	}
	list, err := os.ReadDir(full)
	if err != nil {
		return nil
	}
	return list
}

// managedSettings is the organisation's settings file, when it exists as a regular file.
func managedSettings() (agent.ConfigFile, bool) {
	dir := managedDir()
	fi, err := os.Lstat(filepath.Join(dir, managedSettingsFile))
	if err != nil || !fi.Mode().IsRegular() {
		return agent.ConfigFile{}, false
	}
	return agent.ConfigFile{Kind: kindManaged, Root: dir, Path: managedSettingsFile, ReadOnly: true}, true
}
