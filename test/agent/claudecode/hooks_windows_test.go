//go:build agent

package claudecode

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func hkHasFile(dir, name string) bool {
	info, err := os.Stat(filepath.Join(dir, name))
	return err == nil && !info.IsDir()
}

// hkGitFolder returns a folder that holds git.exe and no bash.exe. Git for Windows has
// such a folder, "cmd", also when the git found first is in a folder that has both.
func hkGitFolder(t *testing.T) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git is not on PATH: install git and run the tests again")
	}
	found := filepath.Dir(git)
	for _, dir := range []string{found, filepath.Join(found, "..", "cmd"), filepath.Join(found, "..", "..", "cmd")} {
		if hkHasFile(dir, "git.exe") && !hkHasFile(dir, "bash.exe") {
			return filepath.Clean(dir)
		}
	}
	t.Fatal("every folder with git.exe also has bash.exe: put the cmd folder of Git for Windows on PATH")
	return ""
}

func TestQ09_e_noGitBash(t *testing.T) {
	result := permResult(t)

	claudeFolder := filepath.Dir(requireClaude(t))
	if hkHasFile(claudeFolder, "bash.exe") {
		t.Fatal("the folder of claude also has bash.exe: install claude in a folder of its own")
	}
	gitFolder := hkGitFolder(t)
	windows := os.Getenv("SystemRoot")
	if windows == "" {
		t.Fatal("SystemRoot is not set")
	}
	system32 := filepath.Join(windows, "System32")
	path := strings.Join([]string{
		claudeFolder,
		gitFolder,
		system32,
		windows,
		filepath.Join(system32, "Wbem"),
		filepath.Join(system32, "WindowsPowerShell", "v1.0"),
	}, string(os.PathListSeparator))

	// The agent can find Git Bash without PATH, from where Git is installed. Whether one is
	// there is part of the result. System32 may hold the launcher of WSL, which is not Git
	// Bash but has the same name.
	installed := false
	for _, dir := range []string{
		filepath.Join(gitFolder, "..", "bin"),
		filepath.Join(gitFolder, "..", "usr", "bin"),
		filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin"),
	} {
		installed = installed || hkHasFile(dir, "bash.exe")
	}
	wsl := hkHasFile(system32, "bash.exe")

	// The empty value hides a path to Git Bash that the person may have set.
	r := newRig(t, map[string]hookReply{"PermissionRequest": {output: permAllow()}},
		withEnv("PATH="+path, "CLAUDE_CODE_GIT_BASH_PATH="),
		withHookFolder("hook folder"))
	*result = "SessionStart arrived, PreToolUse not reached, see the failure above"

	r.waitHook("SessionStart", startTimeout)
	r.prompt("Run exactly this command and nothing else: git --version. " +
		"Use your Bash tool if you have one, and otherwise your PowerShell tool.")
	pre := permParse(r.waitHook("PreToolUse", permTurnTimeout).Event)
	ended := permTurn(r, 1, permTurnTimeout)

	*result = fmt.Sprintf("hook path with a space: SessionStart=true, PreToolUse=true, turn ended=%t, "+
		"shell tool=%s, Git Bash installed on this machine=%t, WSL bash.exe in System32=%t",
		ended, pre.ToolName, installed, wsl)
}
