package claudecode_test

import (
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/agent/claudecode"
	"github.com/shipafk/shipafk/internal/agentconfig"
)

var _ agentconfig.Layout = (*claudecode.Adapter)(nil)

func TestF21_B_configFolderOrder(t *testing.T) {
	home, daemon, first, last := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	a := claudecode.New(claudecode.Options{Home: home})
	v := claudecode.ConfigDirVar + "="
	cases := []struct {
		name, daemon string
		env          agent.Env
		want         string
	}{
		{"the last entry of the environment", daemon, agent.Env{v + first, "OTHER=x", v + last}, last},
		{"the daemon's value", daemon, agent.Env{"OTHER=x"}, daemon},
		{"an empty entry is not set", daemon, agent.Env{v}, daemon},
		{"the home folder", "", nil, filepath.Join(home, ".claude")},
		{"empty values are not set", "", agent.Env{v}, filepath.Join(home, ".claude")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(claudecode.ConfigDirVar, c.daemon)
			got, err := a.ConfigFolder(c.env)
			if err != nil {
				t.Fatalf("ConfigFolder: %v", err)
			}
			if got != c.want {
				t.Errorf("ConfigFolder = %q, want %q", got, c.want)
			}
		})
	}
}

func TestF21_B_configFolderRefusesARelativeValue(t *testing.T) {
	a := claudecode.New(claudecode.Options{Home: t.TempDir()})
	t.Setenv(claudecode.ConfigDirVar, "")
	if got, err := a.ConfigFolder(agent.Env{claudecode.ConfigDirVar + "=relative/folder"}); err == nil {
		t.Errorf("a relative value of the environment gave %q", got)
	}
	t.Setenv(claudecode.ConfigDirVar, "relative")
	if got, err := a.ConfigFolder(nil); err == nil {
		t.Errorf("a relative value of the daemon gave %q", got)
	}
	t.Setenv(claudecode.ConfigDirVar, "")
	relative := claudecode.New(claudecode.Options{Home: "home"})
	if got, err := relative.ConfigFolder(nil); err == nil {
		t.Errorf("a relative home gave %q", got)
	}
}

func TestF21_B_configPathOfEveryKind(t *testing.T) {
	a := claudecode.New(claudecode.Options{})
	for _, c := range []struct{ kind, name, want string }{
		{"instructions", "", "CLAUDE.md"},
		{"settings", "", "settings.json"},
		{"rule", "style", "rules/style.md"},
		{"skill", "deploy", "skills/deploy/SKILL.md"},
		{"command", "test", "commands/test.md"},
		{"agent", "reviewer", "agents/reviewer.md"},
	} {
		got, ok := a.ConfigPath(c.kind, c.name)
		if !ok || got != c.want {
			t.Errorf("ConfigPath(%q, %q) = %q, %v, want %q", c.kind, c.name, got, ok, c.want)
		}
	}
}

func TestF21_B_configPathRefuses(t *testing.T) {
	a := claudecode.New(claudecode.Options{})
	for _, c := range []struct{ kind, name string }{
		{"mcp", ""}, {"mcp", "server"}, {"hook", "x"}, {"", ""},
		{"instructions", "x"}, {"settings", "x"},
		{"rule", ""}, {"skill", ".."}, {"command", "a/b"}, {"agent", `a\b`},
	} {
		if got, ok := a.ConfigPath(c.kind, c.name); ok || got != "" {
			t.Errorf("ConfigPath(%q, %q) = %q, %v, want none", c.kind, c.name, got, ok)
		}
	}
}
