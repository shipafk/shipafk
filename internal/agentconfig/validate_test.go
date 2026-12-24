package agentconfig

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/rpc"
)

var (
	m25s5Settings = ID{Kind: KindSettings}
	m25s5MCP      = ID{Kind: KindMCP}
)

// m25s5Accept fails the test when the file is refused. It never prints the content.
func m25s5Accept(t *testing.T, label string, file ID, scope agent.Scope, previous, content string) Findings {
	t.Helper()
	found, err := Validate(file, scope, previous, content)
	if err != nil {
		t.Errorf("%s: refused: %v", label, err)
	}
	return found
}

// m25s5Refuse fails the test unless the file is refused with a message that holds want.
func m25s5Refuse(t *testing.T, label string, file ID, scope agent.Scope, content, want string) string {
	t.Helper()
	_, err := Validate(file, scope, "", content)
	var re *rpc.Error
	if !errors.As(err, &re) || re.DataCode != "invalid_argument" {
		t.Errorf("%s: got %v, want invalid_argument", label, err)
		return ""
	}
	if !strings.Contains(re.Message, want) {
		t.Errorf("%s: message %q does not hold %q", label, re.Message, want)
	}
	return re.Message
}

func TestF21_4_brokenJSONGivesLineAndColumn(t *testing.T) {
	samples := []struct {
		name, content string
		line, column  int
	}{
		{"trailing comma", "{\n\t\"a\": 1,\n}", 3, 1},
		{"bad word after tab and emoji", "{\t\"😀\": tru}", 1, 11},
		{"missing comma after emoji", "{\"e\":\"😀😀\" x}", 1, 11},
		{"comment", "{\n\t// note\n}", 2, 2},
		{"comma in a list after tabs", "{\n\t\t\"a\": [1, 2,]\n}", 2, 14},
		{"text after the object", "{\"a\":\"😀\"}\n\t}", 2, 2},
		{"single quotes", "{\n  \"😀\": 'x'\n}", 2, 8},
		{"line break in a string", "{\r\n\t\"a\": \"b\r\n", 2, 9},
		{"leading zero", "{\n\t\"😀\": 01}", 2, 8},
		{"missing comma between lines", "{\"a\": {\n\t\t\"b\": \"😀\"\n\t\t\"c\": 2}}", 3, 3},
		{"ends too early", "{\n\t\"a\": \"😀\"", 2, 10},
		{"not an object", "[1]", 1, 1},
		{"empty", "", 1, 1},
	}
	for _, s := range samples {
		want := fmt.Sprintf("Line %d, column %d:", s.line, s.column)
		for _, file := range []ID{m25s5Settings, m25s5MCP} {
			m25s5Refuse(t, s.name, file, agent.ScopeProject, s.content, want)
		}
	}
}

func TestF21_B_strictJSONAccepted(t *testing.T) {
	for i, content := range []string{
		"{}",
		" \r\n\t{ } \n",
		"\uFEFF{}",
		`{"a":[1,-0.5e+3,true,false,null,"\u00e9\n\"\/",{}],"😀":{}}`,
	} {
		m25s5Accept(t, fmt.Sprint(i), m25s5Settings, agent.ScopeGlobal, "", content)
	}
}

func TestF21_B_checkedSettingsKeys(t *testing.T) {
	good := []string{
		`{"permissions":{}}`,
		`{"permissions":{"allow":["Bash(npm test)","Read(./.env)","mcp__github__get_*"],"ask":[],"deny":["Bash(echo (a))","*"]}}`,
		`{"model":"opus"}`,
		`{"hooks":{"AnyName":"not checked"}}`,
		`{"env":{"A":"1"}}`,
		`{"env":{}}`,
	}
	for _, mode := range []string{"default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions", "manual"} {
		good = append(good, `{"permissions":{"defaultMode":"`+mode+`"}}`)
	}
	for _, content := range good {
		m25s5Accept(t, content, m25s5Settings, agent.ScopeProject, "", content)
	}

	bad := []struct{ content, want string }{
		{`{"permissions":[]}`, "permissions must be an object"},
		{`{"permissions":null}`, "permissions must be an object"},
		{`{"permissions":{"allow":"Bash"}}`, "permissions.allow"},
		{`{"permissions":{"ask":[1]}}`, "permissions.ask"},
		{`{"permissions":{"deny":null}}`, "permissions.deny"},
		{`{"permissions":{"allow":[""]}}`, "permissions.allow entry 1"},
		{`{"permissions":{"allow":["Bash()"]}}`, "Tool(pattern)"},
		{`{"permissions":{"ask":["Bash","Bash(ls) x"]}}`, "permissions.ask entry 2"},
		{`{"permissions":{"deny":["Bash(ls"]}}`, "permissions.deny entry 1"},
		{`{"permissions":{"deny":["(ls)"]}}`, "permissions.deny entry 1"},
		{`{"permissions":{"deny":["Stop Task"]}}`, "permissions.deny entry 1"},
		{`{"permissions":{"defaultMode":"yolo"}}`, "permissions.defaultMode"},
		{`{"permissions":{"defaultMode":null}}`, "bypassPermissions"},
		{`{"model":1}`, "model must be a string"},
		{`{"model":null}`, "model must be a string"},
		{`{"hooks":[]}`, "hooks must be an object"},
		{`{"hooks":null}`, "hooks must be an object"},
		{`{"env":[]}`, "env must be an object"},
		{`{"env":{"A":1}}`, "env must be an object"},
		{`{"env":null}`, "env must be an object"},
	}
	for _, c := range bad {
		m25s5Refuse(t, c.content, m25s5Settings, agent.ScopeProject, c.content, c.want)
	}
}

func TestF21_B_broadAllowRuleWarns(t *testing.T) {
	for _, rule := range []string{"Bash", "Bash(*)", "Bash(:*)"} {
		found := m25s5Accept(t, rule, m25s5Settings, agent.ScopeGlobal, "", `{"permissions":{"allow":["`+rule+`"]}}`)
		if len(found.Warnings) != 1 {
			t.Errorf("%s: %d warnings, want 1", rule, len(found.Warnings))
		}
	}
	found := m25s5Accept(t, "narrow", m25s5Settings, agent.ScopeGlobal, "",
		`{"permissions":{"allow":["Bash(npm test)"],"ask":["Bash"],"deny":["Bash(*)"]}}`)
	if len(found.Warnings) != 0 {
		t.Errorf("narrow: warnings %q", found.Warnings)
	}
}

func TestF21_B_changedHooksAreRecorded(t *testing.T) {
	one := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"a"}]}]}}`
	two := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"b"}]}]}}`
	cases := []struct {
		name, previous, content string
		changed                 bool
	}{
		{"added to a new file", "", one, true},
		{"added", `{}`, one, true},
		{"removed", one, `{}`, true},
		{"edited", one, two, true},
		{"same", one, "{\n  \"model\": \"opus\",\n  " + one[1:], false},
		{"never there", `{"model":"a"}`, `{"model":"b"}`, false},
		{"unreadable before, had hooks", `{"hooks":`, `{}`, true},
		{"unreadable before, has hooks", `{`, one, true},
		{"unreadable before, none", `{`, `{}`, false},
	}
	for _, c := range cases {
		found := m25s5Accept(t, c.name, m25s5Settings, agent.ScopeGlobal, c.previous, c.content)
		var want []string
		if c.changed {
			want = []string{"hooks"}
		}
		if !slices.Equal(found.Changed, want) {
			t.Errorf("%s: Changed = %q, want %q", c.name, found.Changed, want)
		}
	}
}

func TestF21_B_otherSettingsKeysSurvive(t *testing.T) {
	for _, content := range []string{
		`{"attribution":false,"forceLoginOrgUUID":"a","strictPluginOnlyCustomization":true,` +
			`"modelSettings":{"m":{"autoCompactWindow":"auto"}},"madeUpKey":null}`,
		`{"attribution":{"commit":"","pr":""},"forceLoginOrgUUID":["a","b"],"strictPluginOnlyCustomization":["skills"],` +
			`"modelSettings":{"m":{"autoCompactWindow":200000}},"madeUpKey":[1,{"x":true}],"permissions":{"madeUpKey":7}}`,
	} {
		found := m25s5Accept(t, "unknown keys", m25s5Settings, agent.ScopeProject, "", content)
		if len(found.Warnings) != 0 || len(found.Changed) != 0 {
			t.Errorf("unknown keys: findings %+v, want none", found)
		}
	}
}

func TestF21_B_refusedEnvValueIsNotRepeated(t *testing.T) {
	const value = "m25s5-private-value"
	msg := m25s5Refuse(t, "env", m25s5Settings, agent.ScopeGlobal, `{"env":{"A":"`+value+`","B":["`+value+`"]}}`, "env")
	if strings.Contains(msg, value) {
		t.Error("the message repeats a value of env")
	}
}

func TestF21_B_mcpServers(t *testing.T) {
	for i, content := range []string{
		`{}`,
		`{"mcpServers":{}}`,
		`{"mcpServers":{"a":{"command":"npx","args":["-y","server"],"env":{"API_KEY":"${API_KEY}","MAX_TOKENS":"4000"}}}}`,
		`{"mcpServers":{"a":{"type":"stdio","command":"run","args":["--token","${TOKEN}","--key=./key.pem"]}}}`,
		`{"mcpServers":{"a":{"type":"http","url":"https://example.com/mcp","headers":{"Authorization":"Bearer ${API_KEY}"}}}}`,
		`{"mcpServers":{"a":{"type":"sse","url":"${BASE:-https://example.com}/mcp"}}}`,
		`{"mcpServers":{"a":{"type":"streamable-http","url":"${BASE}/mcp?token=${TOKEN}"}}}`,
		`{"mcpServers":{"a":{"type":"ws","url":"https://${USER}:${PASSWORD}@example.com"}}}`,
	} {
		m25s5Accept(t, fmt.Sprint(i), m25s5MCP, agent.ScopeProject, "", content)
	}

	for i, c := range []struct{ content, want string }{
		{`{"mcpServers":[]}`, "mcpServers must be an object"},
		{`{"mcpServers":{"a":1}}`, "mcpServers.a must be an object"},
		{`{"mcpServers":{"a":{}}}`, "needs a command"},
		{`{"mcpServers":{"a":{"command":" "}}}`, "needs a command"},
		{`{"mcpServers":{"a":{"url":"https://example.com"}}}`, "needs a command"},
		{`{"mcpServers":{"a":{"type":"http"}}}`, "https address"},
		{`{"mcpServers":{"a":{"type":"http","url":"http://example.com"}}}`, "https address"},
		{`{"mcpServers":{"a":{"type":"http","url":"https:///path"}}}`, "https address"},
		{`{"mcpServers":{"a":{"type":"sse","url":"${BASE:-http://example.com}"}}}`, "https address"},
		{`{"mcpServers":{"a":{"type":"pipe","command":"run"}}}`, "mcpServers.a.type"},
		{`{"mcpServers":{"a":{"command":"run","args":"x"}}}`, "mcpServers.a.args"},
		{`{"mcpServers":{"a":{"command":"run","env":{"A":1}}}}`, "mcpServers.a.env"},
	} {
		m25s5Refuse(t, fmt.Sprint(i), m25s5MCP, agent.ScopeGlobal, c.content, c.want)
	}
}

func TestF21_B_projectMCPFileWithASecretIsRefused(t *testing.T) {
	// Made-up values, put together here so that no scanner takes this file for a leak.
	token := "gh" + "p_" + strings.Repeat("A", 36)
	const plain = "m25s5-private-value"
	cases := []struct{ name, server, where, secret string }{
		{"env token", `{"command":"run","env":{"GITHUB_TOKEN":"` + token + `"}}`, "mcpServers.a.env.GITHUB_TOKEN", token},
		{"env password", `{"command":"run","env":{"DB_PASSWORD":"` + plain + `"}}`, "env.DB_PASSWORD", plain},
		{"default value", `{"command":"run","env":{"API_KEY":"${API_KEY:-` + plain + `}"}}`, "env.API_KEY", plain},
		{"header", `{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ` + plain + `"}}`, "headers.Authorization", plain},
		{"token under another name", `{"command":"run","env":{"VALUE":"` + token + `"}}`, "env.VALUE", token},
		{"flag and value", `{"command":"run","args":["--api-key","` + plain + `"]}`, "args entry 2", plain},
		{"flag with value", `{"command":"run","args":["--token=` + plain + `"]}`, "args entry 1", plain},
		{"in the command", `{"command":"run --token ` + plain + `"}`, "mcpServers.a.command", plain},
		{"query", `{"type":"http","url":"https://example.com/mcp?api_key=` + plain + `"}`, "mcpServers.a.url", plain},
		{"sign-in in the address", `{"type":"http","url":"https://user:` + plain + `@example.com"}`, "mcpServers.a.url", plain},
	}
	for _, c := range cases {
		content := `{"mcpServers":{"a":` + c.server + `}}`
		msg := m25s5Refuse(t, c.name, m25s5MCP, agent.ScopeProject, content, c.where)
		if !strings.Contains(msg, "environment variable") {
			t.Errorf("%s: the message does not suggest an environment variable", c.name)
		}
		if strings.Contains(msg, c.secret) {
			t.Errorf("%s: the message repeats the secret", c.name)
		}
		m25s5Accept(t, c.name+" (own file)", m25s5MCP, agent.ScopeGlobal, "", content)
	}
}

func TestF21_B_frontMatter(t *testing.T) {
	for _, kind := range []Kind{KindSkill, KindCommand, KindAgent} {
		file := ID{Kind: kind, Name: "deploy"}
		long := strings.Repeat("é", 1024)
		for i, content := range []string{
			"---\nname: deploy\ndescription: Ships it\n---\nBody\n",
			"\uFEFF---\r\nname: \"deploy\"\r\ndescription: 'It''s here'\r\n---\r\n",
			"---\n# note\nname: deploy\ndescription: >-\n  Ships\n  it\nallowed-tools:\n- Read\n  - Bash\n---",
			"---\nname: deploy\ndescription: " + long + "\n---\n",
		} {
			m25s5Accept(t, fmt.Sprintf("%s %d", kind, i), file, agent.ScopeProject, "", content)
		}
		for i, c := range []struct{ content, want string }{
			{"Body only", "Line 1:"},
			{"\n---\nname: deploy\ndescription: x\n---\n", "Line 1:"},
			{"---\nname: deploy\ndescription: x\n", "closing ---"},
			{"---\nname: deploy\nnot a pair\n---\n", "Line 3:"},
			{"---\nname:deploy\ndescription: x\n---\n", "Line 2:"},
			{"---\nname: deploy\nname: deploy\ndescription: x\n---\n", "Line 3:"},
			{"---\nname: other\ndescription: x\n---\n", "name must be"},
			{"---\ndescription: x\n---\n", "name must be"},
			{"---\nname: deploy\n---\n", "description"},
			{"---\nname: deploy\ndescription: \"\"\n---\n", "description"},
			{"---\nname: deploy\ndescription: >\n---\n", "description"},
			{"---\nname: deploy\ndescription: \"open\n---\n", "quote"},
			{"---\nname: deploy\ndescription: " + long + "é\n---\n", "1,024"},
		} {
			m25s5Refuse(t, fmt.Sprintf("%s %d", kind, i), file, agent.ScopeProject, c.content, c.want)
		}
	}
}

func TestF21_B_textMustBeUTF8WithoutNUL(t *testing.T) {
	files := []ID{
		{Kind: KindInstructions}, {Kind: KindRule, Name: "a"}, {Kind: KindSkill, Name: "a"},
		{Kind: KindCommand, Name: "a"}, {Kind: KindAgent, Name: "a"}, m25s5Settings, m25s5MCP,
	}
	for _, file := range files {
		m25s5Refuse(t, file.String()+" NUL", file, agent.ScopeProject, "a\n😀\x00", "Line 2, column 2:")
		m25s5Refuse(t, file.String()+" bytes", file, agent.ScopeProject, "\t\xff", "Line 1, column 2:")
	}
	for _, file := range files[:2] {
		m25s5Accept(t, file.String(), file, agent.ScopeProject, "", "# Title\n\t😀 {not json\n")
		m25s5Accept(t, file.String()+" empty", file, agent.ScopeProject, "", "")
	}
}
