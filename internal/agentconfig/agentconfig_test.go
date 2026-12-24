package agentconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

func TestF21_B_parseIDAcceptsEachKind(t *testing.T) {
	longest := strings.Repeat("a", 64)
	cases := []struct {
		in   string
		want ID
	}{
		{"instructions", ID{Kind: KindInstructions}},
		{"settings", ID{Kind: KindSettings}},
		{"mcp", ID{Kind: KindMCP}},
		{"managed", ID{Kind: KindManaged}},
		{"rule:style", ID{Kind: KindRule, Name: "style"}},
		{"skill:deploy", ID{Kind: KindSkill, Name: "deploy"}},
		{"command:run-tests", ID{Kind: KindCommand, Name: "run-tests"}},
		{"agent:reviewer2", ID{Kind: KindAgent, Name: "reviewer2"}},
		{"skill:9", ID{Kind: KindSkill, Name: "9"}},
		{"skill:" + longest, ID{Kind: KindSkill, Name: longest}},
	}
	for _, c := range cases {
		got, err := ParseID(c.in)
		if err != nil {
			t.Errorf("ParseID(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseID(%q) = %+v, want %+v", c.in, got, c.want)
		}
		if got.String() != c.in {
			t.Errorf("ParseID(%q).String() = %q", c.in, got.String())
		}
	}
}

func TestF21_B_parseIDRefusesEverythingElse(t *testing.T) {
	cases := []string{
		// Empty ids and names.
		"", ":", "skill", "rule", "command", "agent", "skill:", "rule:", "command:", "agent:", ":deploy",
		// Unknown kinds.
		"hook:deploy", "skills:deploy", "memory", "credentials",
		// A kind that exists once takes no name.
		"instructions:", "settings:local", "mcp:server", "managed:x",
		// Capitals.
		"Instructions", "MCP", "Skill:deploy", "skill:Deploy", "skill:dePloy",
		// Dots, slashes and other characters.
		"skill:.", "skill:..", "skill:.hidden", "skill:deploy.md", "skill:a/b", "skill:../deploy",
		"skill:/deploy", `skill:a\b`, "skill:a:b", "skill:a_b", "skill:a b", "skill:-deploy",
		"skill:deploy\n", "skill:deploy\x00", " skill:deploy", "skill :deploy",
		// Too long.
		"skill:" + strings.Repeat("a", 65),
	}
	for _, in := range cases {
		got, err := ParseID(in)
		var re *rpc.Error
		if !errors.As(err, &re) || re.DataCode != "invalid_argument" {
			t.Errorf("ParseID(%q) = %+v, %v, want invalid_argument", in, got, err)
		}
		if got != (ID{}) {
			t.Errorf("ParseID(%q) returned %+v with its refusal", in, got)
		}
	}
}

func TestF21_B_etagMtimeMsDashSize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(p, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(1765000000000)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("m%d-5", at.UnixMilli()); Etag(fi) != want {
		t.Errorf("Etag = %q, want %q", Etag(fi), want)
	}
}
