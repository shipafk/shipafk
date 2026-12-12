package terminal_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/terminal"
)

var winFound = map[string]string{
	"pwsh":       `C:\Program Files\PowerShell\7\pwsh.exe`,
	"powershell": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
	"wsl":        `C:\Windows\System32\wsl.exe`,
	"git":        `C:\Program Files\Git\cmd\git.exe`,
}

func without(m map[string]string, drop ...string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	for _, d := range drop {
		delete(out, d)
	}
	return out
}

// TestF09_A3_shellIdResolverTableAllGOOS is the Go leg of F-09 AC3 (the real PowerShell
// and Git Bash run is manual, S48): the pure resolver for linux, darwin and windows.
func TestF09_A3_shellIdResolverTableAllGOOS(t *testing.T) {
	const (
		ok = iota
		invalid
		missing
	)
	cases := []struct {
		name, goos, shell string
		lk                terminal.Lookups
		want              int
		wantID            string // reported id
		wantBase          string // lower-case file name of Path
		wantArgs          []string
	}{
		{"linux default is $SHELL", "linux", "", unixLookups("/usr/bin/zsh"), ok, "zsh", "zsh", nil},
		{"linux default without $SHELL is /bin/sh", "linux", "", unixLookups(""), ok, "sh", "sh", nil},
		{"linux bash", "linux", "bash", unixLookups("/bin/zsh"), ok, "bash", "bash", nil},
		{"linux zsh", "linux", "zsh", unixLookups("/bin/bash"), ok, "zsh", "zsh", nil},
		{"linux bash not installed", "linux", "bash", terminal.Lookups{
			Getenv: func(string) string { return "" }, LookPath: func(string) (string, error) { return "", errors.New("no") },
			FileExists: func(string) bool { return false }}, missing, "", "", nil},
		{"linux rejects pwsh", "linux", "pwsh", unixLookups("/bin/bash"), invalid, "", "", nil},
		{"linux rejects cmd", "linux", "cmd", unixLookups("/bin/bash"), invalid, "", "", nil},
		{"linux rejects git-bash", "linux", "git-bash", unixLookups("/bin/bash"), invalid, "", "", nil},
		{"linux rejects wsl", "linux", "wsl:Ubuntu", unixLookups("/bin/bash"), invalid, "", "", nil},
		{"linux rejects unknown", "linux", "nonsense", unixLookups("/bin/bash"), invalid, "", "", nil},
		{"darwin default is $SHELL", "darwin", "", unixLookups("/bin/zsh"), ok, "zsh", "zsh", nil},
		{"darwin bash", "darwin", "bash", unixLookups("/bin/zsh"), ok, "bash", "bash", nil},
		{"darwin rejects pwsh", "darwin", "pwsh", unixLookups("/bin/zsh"), invalid, "", "", nil},
		{"darwin rejects wsl", "darwin", "wsl:Ubuntu", unixLookups("/bin/zsh"), invalid, "", "", nil},
		{"darwin rejects unknown", "darwin", "nonsense", unixLookups("/bin/zsh"), invalid, "", "", nil},
		{"windows pwsh", "windows", "pwsh", winLookups(winFound, true), ok, "pwsh", "pwsh.exe", nil},
		{"windows pwsh falls back to powershell.exe", "windows", "pwsh", winLookups(without(winFound, "pwsh"), true), ok, "pwsh", "powershell.exe", nil},
		{"windows pwsh with no PowerShell", "windows", "pwsh", winLookups(without(winFound, "pwsh", "powershell"), true), missing, "", "", nil},
		{"windows cmd", "windows", "cmd", winLookups(nil, false), ok, "cmd", "cmd.exe", nil},
		{"windows git-bash", "windows", "git-bash", winLookups(winFound, true), ok, "git-bash", "bash.exe", nil},
		{"windows git-bash not installed", "windows", "git-bash", winLookups(without(winFound, "git"), false), missing, "", "", nil},
		{"windows wsl distro", "windows", "wsl:Ubuntu", winLookups(winFound, true), ok, "wsl:Ubuntu", "wsl.exe", []string{"-d", "Ubuntu"}},
		{"windows wsl distro with dots", "windows", "wsl:Ubuntu-22.04", winLookups(winFound, true), ok, "wsl:Ubuntu-22.04", "wsl.exe", []string{"-d", "Ubuntu-22.04"}},
		{"windows wsl without a distro", "windows", "wsl:", winLookups(winFound, true), invalid, "", "", nil},
		{"windows wsl distro injection", "windows", "wsl:Ubuntu;calc", winLookups(winFound, true), invalid, "", "", nil},
		{"windows wsl distro with a space", "windows", "wsl:Ubuntu 22", winLookups(winFound, true), invalid, "", "", nil},
		{"windows wsl not installed", "windows", "wsl:Ubuntu", winLookups(without(winFound, "wsl"), true), missing, "", "", nil},
		{"windows rejects bash", "windows", "bash", winLookups(winFound, true), invalid, "", "", nil},
		{"windows rejects zsh", "windows", "zsh", winLookups(winFound, true), invalid, "", "", nil},
		{"windows rejects unknown", "windows", "nonsense", winLookups(winFound, true), invalid, "", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := terminal.ResolveShell(c.goos, c.shell, c.lk)
			switch c.want {
			case invalid:
				if !errors.Is(err, terminal.ErrInvalidArgument) {
					t.Fatalf("ResolveShell(%q, %q) = %+v, %v; want invalid_argument", c.goos, c.shell, got, err)
				}
				return
			case missing:
				if !errors.Is(err, terminal.ErrFailedPrecondition) {
					t.Fatalf("ResolveShell(%q, %q) = %+v, %v; want failed_precondition", c.goos, c.shell, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveShell(%q, %q): %v", c.goos, c.shell, err)
			}
			if got.ID != c.wantID {
				t.Errorf("ID = %q, want %q", got.ID, c.wantID)
			}
			if baseName(got.Path) != c.wantBase {
				t.Errorf("Path = %q, want file name %q", got.Path, c.wantBase)
			}
			if c.wantArgs != nil {
				found := false
				for i := 0; i+1 < len(got.Args); i++ {
					if got.Args[i] == c.wantArgs[0] && got.Args[i+1] == c.wantArgs[1] {
						found = true
					}
				}
				if !found {
					t.Errorf("Args = %q, want %q inside", got.Args, c.wantArgs)
				}
			}
		})
	}
}

// TestF09_A3_windowsDefaultShellIsAWindowsId: SPEC and PLAN name no Windows default (a
// null shell is "the project or OS default"); whatever it is must be a Windows id.
func TestF09_A3_windowsDefaultShellIsAWindowsId(t *testing.T) {
	got, err := terminal.ResolveShell("windows", "", winLookups(winFound, true))
	if err != nil {
		t.Fatalf("ResolveShell(windows, default): %v", err)
	}
	if got.ID != "pwsh" && got.ID != "cmd" && got.ID != "git-bash" && !strings.HasPrefix(got.ID, "wsl:") {
		t.Fatalf("Windows default shell id = %q, want pwsh, cmd, git-bash or wsl:<distro>", got.ID)
	}
}

// TestF09_A3_listReportsResolvedShellIdPerOS: terminal.list and the terminals row carry the
// resolved shell id, so S-21 shows "the right shell".
func TestF09_A3_listReportsResolvedShellIdPerOS(t *testing.T) {
	cases := []struct {
		name, goos, shell string
		lk                terminal.Lookups
		want              string
	}{
		{"linux default zsh", "linux", "", unixLookups("/usr/bin/zsh"), "zsh"},
		{"linux default without $SHELL", "linux", "", unixLookups(""), "sh"},
		{"darwin explicit bash", "darwin", "bash", unixLookups("/bin/zsh"), "bash"},
		{"windows pwsh", "windows", "pwsh", winLookups(winFound, true), "pwsh"},
		{"windows pwsh via powershell.exe", "windows", "pwsh", winLookups(without(winFound, "pwsh"), true), "pwsh"},
		{"windows git-bash", "windows", "git-bash", winLookups(winFound, true), "git-bash"},
		{"windows cmd", "windows", "cmd", winLookups(winFound, true), "cmd"},
		{"windows wsl", "windows", "wsl:Debian", winLookups(winFound, true), "wsl:Debian"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(cfg *terminal.Config) { cfg.GOOS, cfg.Lookups = c.goos, c.lk })
			info, _ := e.open("alice", func(r *terminal.OpenRequest) { r.Shell = c.shell })
			if info.Shell != c.want {
				t.Errorf("Open: Shell = %q, want %q", info.Shell, c.want)
			}
			listed, ok := e.info("alice", info.ID)
			if !ok || listed.Shell != c.want || listed.Kind != terminal.KindShell || listed.State != terminal.StateRunning {
				t.Errorf("List: %+v (found %v), want a running shell terminal with Shell %q", listed, ok, c.want)
			}
			if r, ok := e.row(info.ID); !ok || r.Shell.String != c.want {
				t.Errorf("terminals.shell = %q (row found %v), want %q", r.Shell.String, ok, c.want)
			}
			if got := e.sp.Spec(0).Shell.ID; got != c.want {
				t.Errorf("SpawnSpec.Shell.ID = %q, want %q", got, c.want)
			}
		})
	}
}

// TestF09_A3_unknownShellIdOpensNothing: an id the OS does not know is invalid_argument and
// no process starts and no row is written; a missing program is failed_precondition.
func TestF09_A3_unknownShellIdOpensNothing(t *testing.T) {
	e := newEnv(t, func(cfg *terminal.Config) { cfg.GOOS, cfg.Lookups = "linux", unixLookups("/bin/bash") })
	for _, shell := range []string{"pwsh", "cmd", "git-bash", "wsl:Ubuntu", "fish;rm", "nonsense"} {
		if _, err := e.tryOpen("alice", func(r *terminal.OpenRequest) { r.Shell = shell }); !errors.Is(err, terminal.ErrInvalidArgument) {
			t.Errorf("Open(shell %q) on linux: %v, want invalid_argument", shell, err)
		}
	}
	if n := e.sp.Count(); n != 0 {
		t.Errorf("%d processes started for invalid shell ids, want 0", n)
	}
	var rows int
	if err := e.db.QueryRow(`SELECT count(*) FROM terminals`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("terminals rows = %d (%v), want 0", rows, err)
	}
}
