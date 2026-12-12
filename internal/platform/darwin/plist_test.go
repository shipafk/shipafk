package darwin_test

import (
	"encoding/xml"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/darwin"
)

// Untagged: the plist text and the launchctl argument lists are pure and are checked on
// every OS. Names come from the brand constants at run time.

const plistHeader = `<?xml version="1.0" encoding="UTF-8"?>`
const plistDoctype = `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`

func agentSpec(home string, args ...string) platform.ServiceSpec {
	return platform.ServiceSpec{
		Name:    brand.LaunchAgentLabel,
		Program: home + "/.local/bin/" + brand.DaemonBinary,
		Args:    args,
	}
}

// checkAgentPlist asserts the launchd keys every LaunchAgent plist must carry for spec.
func checkAgentPlist(t *testing.T, got map[string]any, spec platform.ServiceSpec) {
	t.Helper()
	if got["Label"] != spec.Name {
		t.Errorf("Label = %#v, want %q", got["Label"], spec.Name)
	}
	wantArgs := append([]any{spec.Program}, toAny(spec.Args)...)
	if !reflect.DeepEqual(got["ProgramArguments"], wantArgs) {
		t.Errorf("ProgramArguments = %#v, want %#v", got["ProgramArguments"], wantArgs)
	}
	if got["RunAtLoad"] != true {
		t.Errorf("RunAtLoad = %#v, want true", got["RunAtLoad"])
	}
	if got["KeepAlive"] != true {
		t.Errorf("KeepAlive = %#v, want true", got["KeepAlive"])
	}
	if got["ThrottleInterval"] != int64(5) {
		t.Errorf("ThrottleInterval = %#v, want 5 (launchd's default is 10 s)", got["ThrottleInterval"])
	}
	env, ok := got["EnvironmentVariables"].(map[string]any)
	if !ok {
		t.Fatalf("EnvironmentVariables = %#v, want a dict holding an explicit PATH", got["EnvironmentVariables"])
	}
	path, _ := env["PATH"].(string)
	if path == "" {
		t.Fatalf("EnvironmentVariables.PATH = %#v, want an explicit PATH", env["PATH"])
	}
	dirs := strings.Split(path, ":")
	for _, d := range dirs {
		if !strings.HasPrefix(d, "/") {
			t.Errorf("PATH entry %q is not absolute (PATH %q)", d, path)
		}
	}
	for _, need := range []string{"/usr/bin", "/bin"} {
		if !contains(dirs, need) {
			t.Errorf("PATH %q lacks %s", path, need)
		}
	}
}

func TestF05_A1_plistTextBuiltAtRunTimeKeepAliveThrottle5(t *testing.T) {
	spec := agentSpec("/Users/alice", "--flag", "two words")
	text, err := darwin.PlistText(spec)
	if err != nil {
		t.Fatalf("PlistText: %v", err)
	}
	if !strings.HasPrefix(text, plistHeader+"\n"+plistDoctype+"\n") {
		t.Errorf("plist does not start with the XML header and the plist DOCTYPE:\n%s", text)
	}
	if !strings.Contains(text, `<plist version="1.0">`) {
		t.Errorf("plist lacks <plist version=\"1.0\">:\n%s", text)
	}
	checkAgentPlist(t, decodePlist(t, text), spec)

	again, err := darwin.PlistText(spec)
	if err != nil || again != text {
		t.Errorf("PlistText is not deterministic: second call differs (err %v)", err)
	}
}

func TestF05_A1_plistEscapesProgramAndArgsNoKeyInjection(t *testing.T) {
	spec := agentSpec(`/Users/a&b/<x>/"q'`, "</string><key>Injected</key><string>x", "]]>", "&amp;")
	text, err := darwin.PlistText(spec)
	if err != nil {
		t.Fatalf("PlistText: %v", err)
	}
	got := decodePlist(t, text)
	if _, ok := got["Injected"]; ok {
		t.Errorf("an argument injected a plist key:\n%s", text)
	}
	checkAgentPlist(t, got, spec)
}

func TestF05_A1_plistRefusesSpecsItCannotRepresent(t *testing.T) {
	cases := map[string]platform.ServiceSpec{
		"empty label":       {Name: "", Program: "/Users/alice/bin/d"},
		"relative program":  {Name: brand.LaunchAgentLabel, Program: "bin/d"},
		"empty program":     {Name: brand.LaunchAgentLabel, Program: ""},
		"NUL in argument":   {Name: brand.LaunchAgentLabel, Program: "/Users/alice/bin/d", Args: []string{"a\x00b"}},
		"control character": {Name: brand.LaunchAgentLabel, Program: "/Users/alice/bin/d", Args: []string{"a\x01b"}},
	}
	for name, spec := range cases {
		if text, err := darwin.PlistText(spec); err == nil {
			t.Errorf("%s: PlistText = nil error, want a refusal; text:\n%s", name, text)
		}
	}
}

func TestF05_A1_launchctlArgumentListsGolden(t *testing.T) {
	label := brand.LaunchAgentLabel
	plist := "/Users/alice/Library/LaunchAgents/" + label + ".plist"
	cases := []struct {
		name string
		got  []string
		want []string
	}{
		{"bootstrap", darwin.BootstrapArgs(501, plist), []string{"bootstrap", "gui/501", plist}},
		{"bootout", darwin.BootoutArgs(501, label), []string{"bootout", "gui/501/" + label}},
		{"kickstart", darwin.KickstartArgs(501, label, false), []string{"kickstart", "gui/501/" + label}},
		{"kickstart -k", darwin.KickstartArgs(501, label, true), []string{"kickstart", "-k", "gui/501/" + label}},
		{"other uid", darwin.BootoutArgs(1234, label), []string{"bootout", "gui/1234/" + label}},
	}
	for _, c := range cases {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

func TestF05_A1_defaultConfigUsesAbsoluteSystemToolsAndForceFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	c := darwin.DefaultConfig(get, "/Users/alice")
	if c.Security != "/usr/bin/security" {
		t.Errorf("Security = %q, want /usr/bin/security (absolute, never looked up on PATH)", c.Security)
	}
	if c.Launchctl != "/bin/launchctl" {
		t.Errorf("Launchctl = %q, want /bin/launchctl (absolute, never looked up on PATH)", c.Launchctl)
	}
	if c.Home != "/Users/alice" {
		t.Errorf("Home = %q, want /Users/alice", c.Home)
	}
	if c.Force {
		t.Errorf("Force = true without %sFORCE_ROOT", brand.EnvPrefix)
	}
	env[brand.EnvPrefix+"FORCE_ROOT"] = "1"
	if !darwin.DefaultConfig(get, "/Users/alice").Force {
		t.Errorf("Force = false with %sFORCE_ROOT set", brand.EnvPrefix)
	}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// decodePlist parses an XML property list whose root is a dict into maps, slices,
// strings, int64 and bools. Anything else, or a duplicate key, fails the test.
func decodePlist(t *testing.T, text string) map[string]any {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(text))
	for {
		tok, err := d.Token()
		if err != nil {
			t.Fatalf("plist: no <plist> element: %v\n%s", err, text)
		}
		if se, ok := tok.(xml.StartElement); ok {
			if se.Name.Local != "plist" {
				t.Fatalf("plist: root element is <%s>", se.Name.Local)
			}
			break
		}
	}
	root, ok := plistValue(t, d, nextStart(t, d)).(map[string]any)
	if !ok {
		t.Fatalf("plist: root value is not a dict\n%s", text)
	}
	return root
}

// nextStart returns the next start element, failing on an end element or EOF.
func nextStart(t *testing.T, d *xml.Decoder) xml.StartElement {
	t.Helper()
	se, end := nextStartOrEnd(t, d)
	if end {
		t.Fatalf("plist: unexpected end element")
	}
	return se
}

func nextStartOrEnd(t *testing.T, d *xml.Decoder) (xml.StartElement, bool) {
	t.Helper()
	for {
		tok, err := d.Token()
		if err != nil {
			t.Fatalf("plist: %v", err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			return v, false
		case xml.EndElement:
			return xml.StartElement{}, true
		case xml.CharData:
			if strings.TrimSpace(string(v)) != "" {
				t.Fatalf("plist: stray text %q", string(v))
			}
		}
	}
}

func elementText(t *testing.T, d *xml.Decoder) string {
	t.Helper()
	var b strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			t.Fatalf("plist: %v", err)
		}
		switch v := tok.(type) {
		case xml.CharData:
			b.Write(v)
		case xml.EndElement:
			return b.String()
		case xml.StartElement:
			t.Fatalf("plist: element <%s> inside a scalar", v.Name.Local)
		}
	}
}

func plistValue(t *testing.T, d *xml.Decoder, se xml.StartElement) any {
	t.Helper()
	switch se.Name.Local {
	case "dict":
		m := map[string]any{}
		for {
			k, end := nextStartOrEnd(t, d)
			if end {
				return m
			}
			if k.Name.Local != "key" {
				t.Fatalf("plist: <%s> where a <key> belongs", k.Name.Local)
			}
			key := elementText(t, d)
			if _, dup := m[key]; dup {
				t.Fatalf("plist: duplicate key %q", key)
			}
			m[key] = plistValue(t, d, nextStart(t, d))
		}
	case "array":
		a := []any{}
		for {
			v, end := nextStartOrEnd(t, d)
			if end {
				return a
			}
			a = append(a, plistValue(t, d, v))
		}
	case "string":
		return elementText(t, d)
	case "integer":
		s := elementText(t, d)
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			t.Fatalf("plist: integer %q: %v", s, err)
		}
		return n
	case "true", "false":
		if s := elementText(t, d); strings.TrimSpace(s) != "" {
			t.Fatalf("plist: <%s> holds text %q", se.Name.Local, s)
		}
		return se.Name.Local == "true"
	}
	t.Fatalf("plist: unsupported element <%s>", se.Name.Local)
	return nil
}
