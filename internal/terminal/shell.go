package terminal

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
)

func realLookups(lk Lookups) Lookups {
	if lk.Getenv == nil {
		lk.Getenv = os.Getenv
	}
	if lk.LookPath == nil {
		lk.LookPath = exec.LookPath
	}
	if lk.FileExists == nil {
		lk.FileExists = func(p string) bool {
			st, err := os.Stat(p)
			return err == nil && st.Mode().IsRegular()
		}
	}
	return lk
}

func notInstalled(name string) error {
	return fmt.Errorf("%w: %s is not installed", ErrFailedPrecondition, name)
}

func unknownShell(shell string) error {
	return fmt.Errorf("%w: unknown shell id %q", ErrInvalidArgument, shell)
}

func resolveUnix(shell string, lk Lookups) (Resolved, error) {
	switch shell {
	case "":
		if p := lk.Getenv("SHELL"); path.IsAbs(p) && safeName(path.Base(p)) {
			return Resolved{ID: path.Base(p), Path: p}, nil
		}
		return Resolved{ID: "sh", Path: "/bin/sh"}, nil
	case "bash", "zsh":
		p, err := lk.LookPath(shell)
		if err != nil {
			return Resolved{}, notInstalled(shell)
		}
		return Resolved{ID: shell, Path: p}, nil
	}
	return Resolved{}, unknownShell(shell)
}

func resolveWindows(shell string, lk Lookups) (Resolved, error) {
	switch {
	case shell == "":
		// No SPEC default: PowerShell when it is there, else cmd, which always is.
		if r, err := resolveWindows("pwsh", lk); err == nil {
			return r, nil
		}
		return resolveWindows("cmd", lk)
	case shell == "pwsh":
		for _, prog := range []string{"pwsh", "powershell"} {
			if p, err := lk.LookPath(prog); err == nil {
				return Resolved{ID: "pwsh", Path: p}, nil
			}
		}
		return Resolved{}, notInstalled("PowerShell")
	case shell == "cmd":
		p := "cmd.exe"
		if root := lk.Getenv("SystemRoot"); root != "" {
			p = strings.TrimRight(root, `\/`) + `\System32\cmd.exe`
		}
		return Resolved{ID: "cmd", Path: p}, nil
	case shell == "git-bash":
		for _, p := range gitBashCandidates(lk) {
			if lk.FileExists(p) {
				return Resolved{ID: "git-bash", Path: p, Args: []string{"--login", "-i"}}, nil
			}
		}
		return Resolved{}, notInstalled("Git Bash")
	case strings.HasPrefix(shell, "wsl:"):
		distro := strings.TrimPrefix(shell, "wsl:")
		if !validDistro(distro) {
			return Resolved{}, unknownShell(shell)
		}
		p, err := lk.LookPath("wsl")
		if err != nil {
			return Resolved{}, notInstalled("WSL")
		}
		return Resolved{ID: shell, Path: p, Args: []string{"-d", distro}}, nil
	}
	return Resolved{}, unknownShell(shell)
}

// gitBashCandidates lists where Git for Windows keeps bash.exe: next to the git found on
// PATH, then in the usual install folders. bin\bash.exe comes first because it prepares
// the environment that usr\bin\bash.exe expects.
func gitBashCandidates(lk Lookups) []string {
	var roots []string
	if g, err := lk.LookPath("git"); err == nil {
		// <root>\cmd\git.exe or <root>\bin\git.exe
		if i := strings.LastIndexAny(g, `\/`); i > 0 {
			if j := strings.LastIndexAny(g[:i], `\/`); j > 0 {
				roots = append(roots, g[:j])
			}
		}
	}
	for _, v := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
		if d := lk.Getenv(v); d != "" {
			roots = append(roots, strings.TrimRight(d, `\/`)+`\Git`)
		}
	}
	if d := lk.Getenv("LOCALAPPDATA"); d != "" {
		roots = append(roots, strings.TrimRight(d, `\/`)+`\Programs\Git`)
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range roots {
		for _, rel := range []string{`\bin\bash.exe`, `\usr\bin\bash.exe`} {
			if p := r + rel; !seen[strings.ToLower(p)] {
				seen[strings.ToLower(p)] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// validDistro accepts letters, digits, '-', '_' and '.', starting with a letter or digit,
// so the name can never read as an option or carry shell syntax.
func validDistro(s string) bool {
	if s == "" || len(s) > 64 || !safeName(s) {
		return false
	}
	return s[0] != '-' && s[0] != '.' && s[0] != '_'
}

func safeName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}
