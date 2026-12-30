package claudecode

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

const (
	maxCommandHead        = 8 << 10 // bytes read of a file for its description
	maxCommandDescription = 300     // characters
)

// Commands lists the commands and skills of the project and of the member, and the one
// command of the agent itself that works without its own screen. A command of the member
// hides one of the project with the same name, as it does for the agent. Plugins are not
// listed; what they add can still be typed.
func (a *Adapter) Commands(projectDir string, memberEnv agent.Env) []agent.SlashCommand {
	var out []agent.SlashCommand
	seen := map[string]bool{}
	add := func(scope agent.Scope, source agent.CommandSource) {
		for _, f := range a.ConfigFiles(scope, projectDir, memberEnv) {
			if f.Pattern || f.Kind != kindCommand && f.Kind != kindSkill {
				continue
			}
			name := strings.TrimSuffix(path.Base(f.Path), markdownExt)
			if f.Kind == kindSkill {
				name = path.Base(path.Dir(f.Path))
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, agent.SlashCommand{Name: name, Source: source,
				Description: commandDescription(filepath.Join(f.Root, filepath.FromSlash(f.Path)))})
		}
	}
	add(agent.ScopeGlobal, agent.CommandOfMember)
	add(agent.ScopeProject, agent.CommandOfProject)
	slices.SortFunc(out, func(x, y agent.SlashCommand) int { return strings.Compare(x.Name, y.Name) })
	return append(out, agent.SlashCommand{Name: strings.TrimPrefix(compactCommand, "/"),
		Description: "Shorten the conversation, so that the agent can go on longer", Source: agent.CommandOfAgent})
}

// commandDescription is the description in the front matter of a file, else its first line
// of text, on one line.
func commandDescription(name string) string {
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, maxCommandHead)
	n, _ := f.Read(head)
	lines := strings.Split(strings.ReplaceAll(string(head[:n]), "\r\n", "\n"), "\n")
	body := lines
	if strings.TrimSpace(lines[0]) == "---" {
		if end := slices.IndexFunc(lines[1:], func(l string) bool { return strings.TrimSpace(l) == "---" }); end >= 0 {
			front := lines[1 : end+1]
			for i, l := range front {
				if v, ok := strings.CutPrefix(l, "description:"); ok {
					return oneLine(frontValue(v, front[i+1:]))
				}
			}
			body = lines[end+2:]
		}
	}
	for _, l := range body {
		if l = strings.TrimSpace(strings.TrimLeft(l, "# ")); l != "" {
			return oneLine(l)
		}
	}
	return ""
}

// frontValue reads a value of the front matter: quoted, plain, or on the indented lines
// that follow.
func frontValue(v string, next []string) string {
	v = strings.TrimSpace(v)
	if v == "" || v[0] == '|' || v[0] == '>' {
		v = ""
	} else if q := v[0]; (q == '"' || q == '\'') && len(v) > 1 && v[len(v)-1] == q {
		return v[1 : len(v)-1]
	}
	for _, l := range next {
		if !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "\t") {
			break
		}
		v += " " + strings.TrimSpace(l)
	}
	return v
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > maxCommandDescription {
		return string(r[:maxCommandDescription-1]) + "…"
	}
	return s
}
