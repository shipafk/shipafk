package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24 AC4 (slice S52a): the strict manifest decoder, the loader that skips what is
// invalid, and `<cli> integration validate DIR`. The manifest file is integration.json
// (SPEC 6.7, 4.5 and 3.7). Manifests are data: the tests use neutral names only, and the
// adapter id of an agent manifest is the placeholder "example-adapter".

// specExample is the manifest of SPEC 6.7 verbatim.
const specExample = `{
  "schema": 1,
  "id": "cloudflare",
  "name": "Cloudflare",
  "category": "cloud",
  "requires": ["runtime:node"],
  "detect": {"command": ["wrangler", "--version"], "version_regex": "(\\d+\\.\\d+\\.\\d+)", "min_version": "4.0.0"},
  "install": {
    "linux":   {"command": ["npm", "install", "-g", "wrangler"]},
    "darwin":  {"command": ["npm", "install", "-g", "wrangler"]},
    "windows": {"command": ["npm", "install", "-g", "wrangler"]}
  },
  "auth": {
    "scope": ["member", "server"],
    "methods": [
      {"id": "interactive", "type": "pty", "command": ["wrangler", "login"]},
      {"id": "token", "type": "secret", "fields": [
        {"key": "CLOUDFLARE_API_TOKEN", "label": "API token", "secret": true},
        {"key": "CLOUDFLARE_ACCOUNT_ID", "label": "Account ID", "secret": false}
      ]}
    ],
    "status": {"command": ["wrangler", "whoami"], "ok_exit": 0, "identity_regex": "associated with the email ([^\\s]+)"},
    "logout": {"command": ["wrangler", "logout"]}
  },
  "env": {"WRANGLER_HOME": "${member_dir}/wrangler"},
  "actions": [
    {"id": "deploy", "label": "Deploy", "command": "wrangler deploy", "params": [{"key": "env", "flag": "--env", "label": "Environment"}]}
  ]
}`

// ptyOnly is the shape of an agent manifest: one pty method, no requires, no actions, no
// install entry for linux, no min_version on nothing it does not need.
const ptyOnly = `{
  "schema": 1,
  "id": "ptytool",
  "name": "Pty Tool",
  "category": "agent",
  "adapter": "example-adapter",
  "detect": {"command": ["ptytool", "--version"], "version_regex": "(\\d+\\.\\d+\\.\\d+)", "min_version": "2.1.295"},
  "install": {"darwin": {"command": ["brew", "install", "ptytool"]}},
  "auth": {
    "scope": ["member"],
    "methods": [{"id": "interactive", "type": "pty", "command": ["ptytool", "auth", "login"]}],
    "status": {"command": ["ptytool", "auth", "status"], "ok_exit": 0, "identity_regex": "as ([^\\s]+)"},
    "logout": {"command": ["ptytool", "auth", "logout"]}
  },
  "env": {"PTY_HOME": "${member_dir}/pty"}
}`

// ---- helpers ----

// step is one element of a field path: a key, or an array index (idx >= 0).
type step struct {
	key string
	idx int
}

var pathPart = regexp.MustCompile(`([^.\[\]]+)|\[(\d+)\]`)

func parsePath(p string) []step {
	var out []step
	for _, m := range pathPart.FindAllStringSubmatch(p, -1) {
		if m[1] != "" {
			out = append(out, step{key: m[1], idx: -1})
			continue
		}
		n, _ := strconv.Atoi(m[2])
		out = append(out, step{idx: n})
	}
	return out
}

// mut changes one place of a generic manifest. path uses the same syntax the validator
// must report: auth.methods[1].type.
type mut struct {
	path string
	val  any
	del  bool
}

func set(path string, val any) mut { return mut{path: path, val: val} }
func del(path string) mut          { return mut{path: path, del: true} }

func apply(t testing.TB, base string, muts ...mut) []byte {
	t.Helper()
	var root any
	if err := json.Unmarshal([]byte(base), &root); err != nil {
		t.Fatalf("test fixture is not JSON: %v", err)
	}
	for _, m := range muts {
		steps := parsePath(m.path)
		cur := root
		for _, s := range steps[:len(steps)-1] {
			if s.idx >= 0 {
				l, ok := cur.([]any)
				if !ok || s.idx >= len(l) {
					t.Fatalf("test bug: %s has no element %d", m.path, s.idx)
				}
				cur = l[s.idx]
			} else {
				o, ok := cur.(map[string]any)
				if !ok {
					t.Fatalf("test bug: %s: %q is not inside an object", m.path, s.key)
				}
				cur = o[s.key]
			}
		}
		last := steps[len(steps)-1]
		if last.idx >= 0 {
			l, ok := cur.([]any)
			if !ok || last.idx >= len(l) || m.del {
				t.Fatalf("test bug: cannot change %s", m.path)
			}
			l[last.idx] = m.val
			continue
		}
		o, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("test bug: %s is not inside an object", m.path)
		}
		if m.del {
			delete(o, last.key)
		} else {
			o[last.key] = m.val
		}
	}
	out, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// namesPath reports whether msg holds path as a whole token (id is not found in invalid).
func namesPath(msg, path string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_.\[\]-])` + regexp.QuoteMeta(path) + `($|[^A-Za-z0-9_\[-])`)
	return re.MatchString(msg)
}

func short(s string) string {
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

// writeDir writes body as <tmp>/<id>/integration.json and returns the directory and the file.
func writeDir(t testing.TB, id string, body []byte) (dir, file string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "integration.json")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, file
}

// writeData writes body as <data>/integrations/<id>/integration.json.
func writeData(t testing.TB, data, id string, body []byte) string {
	t.Helper()
	dir := filepath.Join(data, "integrations", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "integration.json")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// forID is the SPEC example with another id and name.
func forID(t testing.TB, id, name string, muts ...mut) []byte {
	t.Helper()
	return apply(t, specExample, append([]mut{set("id", id), set("name", name)}, muts...)...)
}

func idsOf(ms []integration.Manifest) []string {
	var ids []string
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	return ids
}

func byID(ms []integration.Manifest, id string) (integration.Manifest, bool) {
	for _, m := range ms {
		if m.ID == id {
			return m, true
		}
	}
	return integration.Manifest{}, false
}

// logLines returns the lines of a captured text log that mention all of the needles.
func logLines(text string, needles ...string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		ok := line != ""
		for _, n := range needles {
			ok = ok && strings.Contains(line, n)
		}
		if ok {
			out = append(out, line)
		}
	}
	return out
}

func isolateHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
		t.Setenv(k, v)
	}
}

// ---- the whole SPEC 6.7 shape is accepted ----

func TestF24_A4_wholeSpec67ShapeIsAccepted(t *testing.T) {
	m, err := integration.Parse([]byte(specExample))
	if err != nil {
		t.Fatalf("the manifest of SPEC 6.7 was rejected: %v", err)
	}
	if m.ID != "cloudflare" || m.Name != "Cloudflare" || m.Category != "cloud" {
		t.Errorf("id, name, category = %q, %q, %q", m.ID, m.Name, m.Category)
	}
	if len(m.Auth.Methods) != 2 || m.Auth.Methods[0].Type != "pty" || m.Auth.Methods[1].Type != "secret" {
		t.Errorf("auth methods not decoded: %+v", m.Auth.Methods)
	}
	if len(m.Actions) != 1 || m.Actions[0].ID != "deploy" {
		t.Errorf("actions not decoded: %+v", m.Actions)
	}
	if len(m.Requires) != 1 || m.Requires[0] != "runtime:node" {
		t.Errorf("requires not decoded: %v", m.Requires)
	}
	dir, file := writeDir(t, "cloudflare", []byte(specExample))
	if err := integration.Validate(file); err != nil {
		t.Errorf("Validate(%s): %v", file, err)
	}
	var out bytes.Buffer
	if code := integration.RunValidate(dir, &out); code != 0 {
		t.Errorf("RunValidate exited %d on the SPEC example: %s", code, short(out.String()))
	}
}

func TestF24_A4_alternativesAreOptional(t *testing.T) {
	m, err := integration.Parse([]byte(specExample))
	if err != nil || len(m.Alternatives) != 0 {
		t.Fatalf("without a list: %v, %+v", err, m)
	}
	m, err = integration.Parse(apply(t, specExample, set("alternatives", altList(nil))))
	if err != nil {
		t.Fatalf("a valid list is rejected: %v", err)
	}
	if len(m.Alternatives) != 1 {
		t.Fatalf("alternatives = %+v, want one", m.Alternatives)
	}
	a := m.Alternatives[0]
	if !slices.Equal(a.Detect.Command, []string{"othertool", "--version"}) || a.Detect.VersionRegex != `(\d+)` ||
		!slices.Equal(a.Status.Command, []string{"othertool", "info"}) || a.Status.OKExit != 0 {
		t.Errorf("alternative not decoded: %+v", a)
	}
}

func TestF24_A4_paramPrefixIsOptional(t *testing.T) {
	for _, c := range []struct {
		name, want string
		muts       []mut
	}{
		{"without one", "", nil},
		{"with one", "node@", []mut{set("actions[0].params[0].prefix", "node@")}},
	} {
		m, err := integration.Parse(apply(t, specExample, c.muts...))
		if err != nil {
			t.Fatalf("%s: rejected: %v", c.name, err)
		}
		if got := m.Actions[0].Params[0].Prefix; got != c.want {
			t.Errorf("%s: Prefix = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestF24_A4_agentShapeKeepsTheAdapterIdAsData(t *testing.T) {
	m, err := integration.Parse([]byte(ptyOnly))
	if err != nil {
		t.Fatalf("pty-only agent manifest rejected: %v", err)
	}
	if m.Category != "agent" || m.Adapter != "example-adapter" {
		t.Errorf("category, adapter = %q, %q; the adapter id is parsed and kept as a string", m.Category, m.Adapter)
	}
	_, file := writeDir(t, "ptytool", []byte(ptyOnly))
	if err := integration.Validate(file); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestF24_A4_optionalPartsMayBeLeftOut(t *testing.T) {
	for _, c := range []struct {
		name string
		muts []mut
	}{
		{"no min_version", []mut{del("detect.min_version")}},
		{"no linux install", []mut{del("install.linux")}},
		{"member scope only", []mut{set("auth.scope", []any{"member"})}},
		{"no requires", []mut{del("requires")}},
		{"no actions", []mut{del("actions")}},
		{"agent with adapter", []mut{set("category", "agent"), set("adapter", "example-adapter")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := integration.Parse(apply(t, specExample, c.muts...)); err != nil {
				t.Errorf("rejected: %v", err)
			}
		})
	}
}

// ---- failure cases: one table, used for Parse, Validate, RunValidate ----

type badCase struct {
	want string // the field path the error must name
	muts []mut
}

func bad(want string, muts ...mut) badCase { return badCase{want: want, muts: muts} }

// altList is a valid "alternatives" value, changed by change when it is not nil.
func altList(change func(alt, detect, status map[string]any)) []any {
	detect := map[string]any{"command": []any{"othertool", "--version"}, "version_regex": `(\d+)`}
	status := map[string]any{"command": []any{"othertool", "info"}, "ok_exit": 0}
	alt := map[string]any{"detect": detect, "status": status}
	if change != nil {
		change(alt, detect, status)
	}
	return []any{alt}
}

var badCases = []badCase{
	// alternatives
	bad("alternatives", set("alternatives", map[string]any{})),
	bad("alternatives[0].bogus", set("alternatives", altList(func(a, _, _ map[string]any) { a["bogus"] = 1 }))),
	bad("alternatives[0].detect", set("alternatives", altList(func(a, _, _ map[string]any) { delete(a, "detect") }))),
	bad("alternatives[0].status", set("alternatives", altList(func(a, _, _ map[string]any) { delete(a, "status") }))),
	bad("alternatives[0].detect.version_regex", set("alternatives", altList(func(_, d, _ map[string]any) { d["version_regex"] = "(unclosed" }))),
	bad("alternatives[0].status.ok_exit", set("alternatives", altList(func(_, _, s map[string]any) { s["ok_exit"] = "0" }))),
	// top level
	bad("bogus", set("bogus", 1)),
	bad("ID", set("ID", "cloudflare")),
	bad("schema", set("schema", 2)),
	bad("schema", set("schema", "1")),
	bad("id", del("id")),
	bad("id", set("id", "")),
	bad("id", set("id", nil)),
	bad("id", set("id", 5)),
	bad("name", set("name", 5)),
	bad("category", set("category", 5)),
	bad("adapter", set("category", "agent")),
	bad("adapter", set("category", "agent"), set("adapter", "")),
	bad("adapter", set("adapter", 5)),
	bad("requires", set("requires", "runtime:node")),
	bad("requires[0]", set("requires[0]", 5)),
	// detect
	bad("detect", set("detect", "wrangler")),
	bad("detect.command", set("detect.command", "wrangler --version")),
	bad("detect.command", set("detect.command", []any{})),
	bad("detect.command[0]", set("detect.command[0]", 1)),
	bad("detect.version_regex", set("detect.version_regex", 3)),
	bad("detect.version_regex", set("detect.version_regex", "(unclosed")),
	bad("detect.min_version", set("detect.min_version", 4)),
	bad("detect.bogus", set("detect.bogus", true)),
	// install
	bad("install.freebsd", set("install.freebsd", map[string]any{"command": []any{"pkg"}})),
	bad("install.linux", set("install.linux", "npm")),
	bad("install.linux.command", set("install.linux.command", "npm install -g wrangler")),
	bad("install.darwin.command[1]", set("install.darwin.command[1]", false)),
	bad("install.windows.bogus", set("install.windows.bogus", 1)),
	// auth
	bad("auth", set("auth", []any{})),
	bad("auth.scope", set("auth.scope", "member")),
	bad("auth.scope[0]", set("auth.scope[0]", 5)),
	bad("auth.scope[1]", set("auth.scope[1]", "everyone")),
	bad("auth.methods", set("auth.methods", map[string]any{})),
	bad("auth.methods[0].id", del("auth.methods[0].id")),
	bad("auth.methods[0].id", set("auth.methods[0].id", 5)),
	bad("auth.methods[1].type", set("auth.methods[1].type", "oauth")),
	bad("auth.methods[1].type", set("auth.methods[1].type", 5)),
	bad("auth.methods[1].type", del("auth.methods[1].type")),
	bad("auth.methods[0].command", set("auth.methods[0].command", "wrangler login")),
	bad("auth.methods[0].command", del("auth.methods[0].command")),
	bad("auth.methods[0].bogus", set("auth.methods[0].bogus", 1)),
	bad("auth.methods[1].bogus", set("auth.methods[1].bogus", 1)),
	bad("auth.methods[1].fields", del("auth.methods[1].fields")),
	bad("auth.methods[1].fields", set("auth.methods[1].fields", "CLOUDFLARE_API_TOKEN")),
	bad("auth.methods[1].fields[0].key", del("auth.methods[1].fields[0].key")),
	bad("auth.methods[1].fields[0].key", set("auth.methods[1].fields[0].key", 5)),
	bad("auth.methods[1].fields[0].label", set("auth.methods[1].fields[0].label", 5)),
	bad("auth.methods[1].fields[1].secret", set("auth.methods[1].fields[1].secret", "no")),
	bad("auth.methods[1].fields[1].bogus", set("auth.methods[1].fields[1].bogus", 1)),
	bad("auth.status", set("auth.status", "wrangler whoami")),
	bad("auth.status.command", set("auth.status.command", "wrangler whoami")),
	bad("auth.status.ok_exit", set("auth.status.ok_exit", "0")),
	bad("auth.status.ok_exit", set("auth.status.ok_exit", 1.5)),
	bad("auth.status.identity_regex", set("auth.status.identity_regex", 5)),
	bad("auth.status.identity_regex", set("auth.status.identity_regex", "(unclosed")),
	bad("auth.status.bogus", set("auth.status.bogus", 1)),
	bad("auth.logout", set("auth.logout", []any{})),
	bad("auth.logout.command", set("auth.logout.command", 5)),
	bad("auth.logout.bogus", set("auth.logout.bogus", 1)),
	// env
	bad("env", set("env", []any{})),
	bad("env.WRANGLER_HOME", set("env.WRANGLER_HOME", 5)),
	// actions
	bad("actions", set("actions", map[string]any{})),
	bad("actions[0].id", del("actions[0].id")),
	bad("actions[0].label", set("actions[0].label", 5)),
	bad("actions[0].command", del("actions[0].command")),
	bad("actions[0].command", set("actions[0].command", []any{"wrangler", "deploy"})),
	bad("actions[0].params", set("actions[0].params", "env")),
	bad("actions[0].params[0].key", del("actions[0].params[0].key")),
	bad("actions[0].params[0].flag", set("actions[0].params[0].flag", 5)),
	bad("actions[0].params[0].label", set("actions[0].params[0].label", 5)),
	bad("actions[0].params[0].prefix", set("actions[0].params[0].prefix", 5)),
	bad("actions[0].params[0].bogus", set("actions[0].params[0].bogus", 1)),
	bad("actions[0].bogus", set("actions[0].bogus", 1)),
}

func TestF24_A4_parseRejectsEveryRuleNamingTheFieldPath(t *testing.T) {
	if _, err := integration.Parse([]byte(specExample)); err != nil {
		t.Fatalf("control: the SPEC example is rejected: %v", err)
	}
	for i, c := range badCases {
		t.Run(fmt.Sprintf("%02d_%s", i, c.want), func(t *testing.T) {
			m, err := integration.Parse(apply(t, specExample, c.muts...))
			if err == nil {
				t.Fatalf("accepted a manifest that breaks %s (%+v)", c.want, m)
			}
			if m != nil {
				t.Errorf("a rejected manifest still returned a value")
			}
			if !namesPath(err.Error(), c.want) {
				t.Errorf("error does not name the field %s: %s", c.want, short(err.Error()))
			}
		})
	}
}

func TestF24_A4_everyRuleNamesFileAndFieldInValidateAndRunValidate(t *testing.T) {
	for i, c := range badCases {
		t.Run(fmt.Sprintf("%02d_%s", i, c.want), func(t *testing.T) {
			dir, file := writeDir(t, "cloudflare", apply(t, specExample, c.muts...))
			err := integration.Validate(file)
			if err == nil {
				t.Fatalf("Validate accepted a manifest that breaks %s", c.want)
			}
			if !strings.Contains(err.Error(), file) || !namesPath(err.Error(), c.want) {
				t.Errorf("Validate error must name %s and %s: %s", file, c.want, short(err.Error()))
			}
			var out bytes.Buffer
			if code := integration.RunValidate(dir, &out); code != 1 {
				t.Errorf("RunValidate exited %d, want 1", code)
			}
			if !strings.Contains(out.String(), file) || !namesPath(out.String(), c.want) {
				t.Errorf("RunValidate output must name %s and %s: %s", file, c.want, short(out.String()))
			}
		})
	}
}

// ---- AC4: the named tests of the plan ----

func TestF24_A4_validateExitsNonZeroNamingFileAndField(t *testing.T) {
	// The nested case of the criterion: the second auth method has a type that is not
	// pty or secret, and the third has an unknown field.
	for _, c := range []struct {
		name  string
		muts  []mut
		field string
	}{
		{"nested enum", []mut{set("auth.methods[1].type", "oauth")}, "auth.methods[1].type"},
		{"nested unknown field", []mut{set("auth.methods[1].bogus", 1)}, "auth.methods[1].bogus"},
		{"top level unknown field", []mut{set("colour", "red")}, "colour"},
		{"missing id", []mut{del("id")}, "id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, file := writeDir(t, "cloudflare", apply(t, specExample, c.muts...))
			var out bytes.Buffer
			code := integration.RunValidate(dir, &out)
			if code == 0 {
				t.Fatal("RunValidate exited 0 on an invalid manifest")
			}
			if code != 1 {
				t.Errorf("exit code %d, want 1 for an invalid manifest", code)
			}
			if !strings.Contains(out.String(), file) {
				t.Errorf("output does not name the file %s: %s", file, short(out.String()))
			}
			if !namesPath(out.String(), c.field) {
				t.Errorf("output does not name the field %s: %s", c.field, short(out.String()))
			}
		})
	}
}

func TestF24_A4_loaderSkipsInvalidWithSlogLineValidSiblingsStillLoad(t *testing.T) {
	data := t.TempDir()
	writeData(t, data, "goodone", forID(t, "goodone", "Good One"))
	writeData(t, data, "goodtwo", forID(t, "goodtwo", "Good Two"))
	writeData(t, data, "brokenauth", forID(t, "brokenauth", "Broken", set("auth.methods[1].bogus", 1)))
	writeData(t, data, "noidtool", apply(t, specExample, del("id")))
	writeData(t, data, "mismatchtool", forID(t, "othername", "Mismatch"))
	writeData(t, data, "garbagejson", []byte("{{ not json"))
	embedded := fstest.MapFS{
		"embgood/integration.json":   {Data: forID(t, "embgood", "Embedded Good")},
		"embgood/setup.sh":           {Data: []byte("#!/bin/sh\n")},
		"embbroken/integration.json": {Data: forID(t, "embbroken", "Broken", set("detect.bogus", 1))},
	}
	capture := testkit.NewSecrets().NewCapture()

	got := integration.Load(embedded, data, capture.Logger())

	if want := []string{"embgood", "goodone", "goodtwo"}; !slices.Equal(idsOf(got), want) {
		t.Fatalf("loaded %v, want %v (invalid manifests skipped, valid siblings kept)", idsOf(got), want)
	}
	log := capture.Text()
	for _, c := range []struct{ id, field string }{
		{"brokenauth", "auth.methods[1].bogus"},
		{"noidtool", "id"},
		{"mismatchtool", "id"},
		{"garbagejson", ""},
		{"embbroken", "detect.bogus"},
	} {
		lines := logLines(log, c.id, "integration.json")
		if len(lines) == 0 {
			t.Errorf("no log line names the file of %s:\n%s", c.id, log)
			continue
		}
		if c.field != "" && !slices.ContainsFunc(lines, func(l string) bool { return namesPath(l, c.field) }) {
			t.Errorf("no log line for %s names the field %s:\n%s", c.id, c.field, strings.Join(lines, "\n"))
		}
	}
	for _, id := range []string{"goodone", "goodtwo", "embgood"} {
		if lines := logLines(log, id, "skip"); len(lines) > 0 {
			t.Errorf("valid manifest %s was logged as skipped: %s", id, lines[0])
		}
	}
}

// ---- AC4 and slice rules: id and directory, file errors ----

func TestF24_A4_idMustEqualItsDirectoryName(t *testing.T) {
	dir, file := writeDir(t, "cloudflare", forID(t, "othername", "Other"))
	err := integration.Validate(file)
	if err == nil {
		t.Fatal("a manifest whose id differs from its directory name was accepted")
	}
	if !strings.Contains(err.Error(), file) || !namesPath(err.Error(), "id") {
		t.Errorf("error must name the file and the field id: %s", short(err.Error()))
	}
	var out bytes.Buffer
	if code := integration.RunValidate(dir, &out); code != 1 {
		t.Errorf("RunValidate exited %d, want 1", code)
	}
}

func TestF24_A4_validateMissingOrBrokenFileNamesTheFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cloudflare")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "integration.json")
	err := integration.Validate(file)
	if err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("a missing file must give an error that names it, got %v", err)
	}
	var out bytes.Buffer
	if code := integration.RunValidate(dir, &out); code == 0 || !strings.Contains(out.String(), file) {
		t.Errorf("RunValidate on a folder without integration.json: exit %d, output %q", code, short(out.String()))
	}
	if err := os.WriteFile(file, []byte("{ nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := integration.Validate(file); err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("a file that is not JSON must give an error that names it, got %v", err)
	}
}

func TestF24_A4_runValidateWithoutADirIsAUsageError(t *testing.T) {
	var out bytes.Buffer
	if code := integration.RunValidate("", &out); code != 2 {
		t.Errorf("RunValidate(\"\") exited %d, want 2 (usage)", code)
	}
}

func TestF24_A4_runValidateUsesTheDirectoryNameOfRelativeDirs(t *testing.T) {
	dir, _ := writeDir(t, "cloudflare", []byte(specExample))
	t.Chdir(dir)
	for _, arg := range []string{".", "./", dir + string(filepath.Separator)} {
		var out bytes.Buffer
		if code := integration.RunValidate(arg, &out); code != 0 {
			t.Errorf("RunValidate(%q) exited %d: %s", arg, code, short(out.String()))
		}
	}
}

// ---- no field value in errors or logs ----

func TestF24_A4_errorsAndLogsNeverEchoFieldValues(t *testing.T) {
	secrets := testkit.NewSecrets()
	sec := secrets.New(t, "manifest-value")
	cases := []struct {
		name string
		muts []mut
	}{
		{"bad enum", []mut{set("auth.methods[1].type", sec)}},
		{"wrong type", []mut{set("schema", sec)}},
		{"wrong type in list", []mut{set("name", []any{sec})}},
		{"wrong type in map", []mut{set("env.WRANGLER_HOME", map[string]any{"k": sec})}},
		{"unknown field value", []mut{set("bogus", sec)}},
		{"id mismatch", []mut{set("id", sec)}},
		{"bad regex", []mut{set("detect.version_regex", sec+"(")}},
		{"empty id with secret name", []mut{set("id", ""), set("name", sec)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := apply(t, specExample, c.muts...)
			_, perr := integration.Parse(body)
			// Parse alone cannot see the directory, so a wrong id is only Validate's finding.
			if perr == nil && c.name != "id mismatch" {
				t.Fatal("Parse accepted the manifest")
			}
			if perr != nil {
				secrets.AssertAbsent(t, "Parse error", []byte(perr.Error()))
			}
			dir, file := writeDir(t, "cloudflare", body)
			verr := integration.Validate(file)
			if verr == nil {
				t.Fatal("Validate accepted the manifest")
			}
			secrets.AssertAbsent(t, "Validate error", []byte(verr.Error()))
			var out bytes.Buffer
			if code := integration.RunValidate(dir, &out); code != 1 {
				t.Errorf("RunValidate exited %d, want 1", code)
			}
			secrets.AssertAbsent(t, "RunValidate output", out.Bytes())

			data := t.TempDir()
			writeData(t, data, "cloudflare", body)
			capture := secrets.NewCapture()
			if got := integration.Load(fstest.MapFS{}, data, capture.Logger()); len(got) != 0 {
				t.Errorf("Load kept an invalid manifest: %v", idsOf(got))
			}
			capture.AssertNoSecrets(t)
			if len(logLines(capture.Text(), "cloudflare")) == 0 {
				t.Errorf("the skip was not logged:\n%s", short(capture.Text()))
			}
		})
	}
}

// ---- merging, duplicates, odd directory contents ----

func TestF24_A4_loaderMergesEmbeddedAndDataDirAndEmbeddedWinsOnDuplicateIds(t *testing.T) {
	data := t.TempDir()
	writeData(t, data, "sharedtool", forID(t, "sharedtool", "Local Copy"))
	writeData(t, data, "localonly", forID(t, "localonly", "Local Only"))
	embedded := fstest.MapFS{
		"sharedtool/integration.json": {Data: forID(t, "sharedtool", "Embedded Copy")},
		"embonly/integration.json":    {Data: forID(t, "embonly", "Embedded Only")},
	}
	capture := testkit.NewSecrets().NewCapture()

	got := integration.Load(embedded, data, capture.Logger())

	if want := []string{"embonly", "localonly", "sharedtool"}; !slices.Equal(idsOf(got), want) {
		t.Fatalf("loaded %v, want %v", idsOf(got), want)
	}
	if m, _ := byID(got, "sharedtool"); m.Name != "Embedded Copy" {
		t.Errorf("duplicate id: the %q copy won, the embedded one must", m.Name)
	}
	if lines := logLines(capture.Text(), "sharedtool", "integrations", "integration.json"); len(lines) == 0 {
		t.Errorf("the skipped local duplicate is not logged with its file:\n%s", capture.Text())
	}
}

func TestF24_A4_loaderToleratesMissingDataDirEmptyFsAndStrayEntries(t *testing.T) {
	capture := testkit.NewSecrets().NewCapture()
	if got := integration.Load(fstest.MapFS{}, filepath.Join(t.TempDir(), "absent"), capture.Logger()); len(got) != 0 {
		t.Errorf("loaded %v from nothing", idsOf(got))
	}
	data := t.TempDir()
	root := filepath.Join(data, "integrations")
	if err := os.MkdirAll(filepath.Join(root, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "readme.txt"), []byte("not a manifest"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeData(t, data, "survivor", forID(t, "survivor", "Survivor"))
	embedded := fstest.MapFS{"loosefile.json": {Data: []byte("{}")}, "dirnoman/other.txt": {Data: []byte("x")}}
	got := integration.Load(embedded, data, capture.Logger())
	if want := []string{"survivor"}; !slices.Equal(idsOf(got), want) {
		t.Errorf("loaded %v, want %v", idsOf(got), want)
	}
	// A control: the loader really reads the data dir.
	if m, ok := byID(got, "survivor"); !ok || m.Name != "Survivor" {
		t.Errorf("survivor not loaded: %+v", got)
	}
}

// ---- hostile input never panics ----

type hostile struct {
	name   string
	data   []byte
	reject bool // Validate and Load must refuse it
	parse  bool // Parse must refuse it too
}

func hostileCases() []hostile {
	valid := strings.Replace(specExample, `"id": "cloudflare"`, `"id": "hostile"`, 1)
	nest := func(open, closer string, n int) string { return strings.Repeat(open, n) + strings.Repeat(closer, n) }
	var cases []hostile
	add := func(name string, data string, reject, parse bool) {
		cases = append(cases, hostile{name, []byte(data), reject, parse})
	}
	add("empty", "", true, true)
	add("whitespace", " \n\t ", true, true)
	add("null", "null", true, true)
	add("array", "[]", true, true)
	add("string", `"hostile"`, true, true)
	add("number", "42", true, true)
	add("openBrace", "{", true, true)
	add("truncated", valid[:len(valid)/2], true, true)
	add("trailingGarbage", valid+" garbage", true, true)
	add("twoDocuments", valid+"\n"+valid, true, true)
	add("trailingNUL", valid+"\x00", true, true)
	add("rawNULInString", strings.Replace(valid, `"Cloudflare"`, "\"Cloud\x00flare\"", 1), true, true)
	add("NULEscapeInID", strings.Replace(valid, `"id": "hostile"`, `"id": "hostile\u0000"`, 1), true, false)
	add("NULEscapeInKey", strings.Replace(valid, `"schema": 1,`, `"schema": 1, "bo\u0000gus": 1,`, 1), true, true)
	add("NULEscapeInName", strings.Replace(valid, `"Cloudflare"`, `"Cloud\u0000flare"`, 1), false, false)
	add("NULEscapeInCommand", strings.Replace(valid, `"wrangler", "login"`, `"wrangler\u0000", "login"`, 1), false, false)
	add("caseVariantKey", strings.Replace(valid, `"schema": 1,`, `"schema": 1, "Name": "x",`, 1), true, true)
	add("nullID", strings.Replace(valid, `"id": "hostile"`, `"id": null`, 1), true, true)
	add("deepArrayInUnknownField", `{"schema":1,"id":"hostile","bogus":`+nest("[", "]", 200000)+`}`, true, true)
	add("deepArrayAsRequires", strings.Replace(valid, `["runtime:node"]`, nest("[", "]", 200000), 1), true, true)
	add("deepObjectInEnv", strings.Replace(valid, `{"WRANGLER_HOME": "${member_dir}/wrangler"}`, strings.Repeat(`{"a":`, 100000)+"1"+strings.Repeat("}", 100000), 1), true, true)
	add("unterminatedDeepArray", strings.Repeat("[", 1_000_000), true, true)
	add("unterminatedDeepObject", strings.Repeat(`{"a":`, 300000), true, true)
	add("hugeUnknownKey", `{"`+strings.Repeat("k", 1<<20)+`": 1}`, true, true)
	add("hugeNumber", strings.Replace(valid, `"schema": 1`, `"schema": 1e999999`, 1), true, true)
	add("longDigits", strings.Replace(valid, `"ok_exit": 0`, `"ok_exit": `+strings.Repeat("9", 1<<20), 1), true, true)
	add("hugeName", strings.Replace(valid, `"Cloudflare"`, `"`+strings.Repeat("a", 8<<20)+`"`, 1), false, false)
	add("hugeRequires", strings.Replace(valid, `["runtime:node"]`, "["+strings.Repeat(`"a",`, 1_000_000)+`"a"]`, 1), false, false)
	add("hugeActions", strings.Replace(valid, `"actions": [`, `"actions": [`+strings.Repeat(`{"id":"a","label":"A","command":"a"},`, 100000), 1), false, false)
	add("duplicateKeys", strings.Replace(valid, `"schema": 1,`, `"schema": 1, "id": "hostile", "id": "hostile",`, 1), false, false)
	add("duplicateNestedKeys", strings.Replace(valid, `"ok_exit": 0`, `"ok_exit": 0, "ok_exit": 7`, 1), false, false)
	add("BOM", "\xef\xbb\xbf"+valid, false, false)
	add("invalidUTF8", strings.Replace(valid, `"Cloudflare"`, "\"\xff\xfe\"", 1), false, false)
	return cases
}

func TestF24_A4_hostileManifestsNeverPanicAndAreSkippedNotFatal(t *testing.T) {
	good := forID(t, "goodsibling", "Good Sibling")
	for _, c := range hostileCases() {
		t.Run(c.name, func(t *testing.T) {
			var perr, verr error
			var loaded []integration.Manifest
			survived := func(what string, f func()) {
				t.Helper()
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("%s panicked: %v", what, r)
					}
				}()
				f()
			}
			survived("Parse", func() {
				m, err := integration.Parse(c.data)
				perr = err
				if (m == nil) == (err == nil) {
					t.Errorf("Parse returned manifest nil=%v with error nil=%v", m == nil, err == nil)
				}
			})
			if c.parse && perr == nil {
				t.Error("Parse accepted it")
			}
			_, file := writeDir(t, "hostile", c.data)
			survived("Validate", func() { verr = integration.Validate(file) })
			if c.reject && verr == nil {
				t.Error("Validate accepted it")
			}
			survived("RunValidate", func() {
				var out bytes.Buffer
				code := integration.RunValidate(filepath.Dir(file), &out)
				if c.reject && code != 1 {
					t.Errorf("RunValidate exited %d, want 1", code)
				}
			})
			data := t.TempDir()
			writeData(t, data, "hostile", c.data)
			writeData(t, data, "goodsibling", good)
			survived("Load", func() {
				loaded = integration.Load(fstest.MapFS{}, data, testkit.NewSecrets().NewCapture().Logger())
			})
			if _, ok := byID(loaded, "goodsibling"); !ok {
				t.Errorf("the valid sibling did not load next to hostile input: %v", idsOf(loaded))
			}
			if _, ok := byID(loaded, "hostile"); ok && c.reject {
				t.Error("Load kept the hostile manifest")
			}
		})
	}
	// Control: hostile input left no state behind.
	if _, err := integration.Parse([]byte(specExample)); err != nil {
		t.Errorf("the SPEC example is rejected after the hostile inputs: %v", err)
	}
}

func FuzzF24_A4_parseNeverPanics(f *testing.F) {
	f.Add([]byte(specExample))
	f.Add([]byte(ptyOnly))
	f.Add([]byte(`{"schema":1,"id":"x","auth":{"methods":[{"type":"pty"}]}}`))
	f.Add([]byte("[[[[[[[["))
	f.Add([]byte("{\"id\":\"a\\u0000\"}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := integration.Parse(data)
		if (m == nil) == (err == nil) {
			t.Fatalf("Parse returned manifest nil=%v with error nil=%v", m == nil, err == nil)
		}
		if bytes.Equal(data, []byte(specExample)) && err != nil {
			t.Fatalf("the SPEC example is rejected: %v", err)
		}
	})
}

// ---- the command: <cli> integration validate DIR ----

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = cli.Main(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestF24_A4_cliValidateExitsNonZeroNamingFileAndField(t *testing.T) {
	isolateHome(t)
	dir, file := writeDir(t, "cloudflare", apply(t, specExample, set("auth.methods[1].type", "oauth")))
	code, out, errOut := runCLI(t, "integration", "validate", dir)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(errOut, file) || !namesPath(errOut, "auth.methods[1].type") {
		t.Errorf("stderr must name %s and auth.methods[1].type: %s", file, short(errOut))
	}
	if strings.Contains(out, "auth.methods[1].type") {
		t.Errorf("the finding went to stdout, not stderr: %s", short(out))
	}
	dir2, file2 := writeDir(t, "cloudflare", apply(t, specExample, del("id")))
	code, _, errOut = runCLI(t, "integration", "validate", dir2)
	if code != 1 || !strings.Contains(errOut, file2) || !namesPath(errOut, "id") {
		t.Errorf("missing id: exit %d, stderr %s", code, short(errOut))
	}
}

func TestF24_A4_cliValidateValidDirExitsZeroOffline(t *testing.T) {
	// HOME points to an empty directory: there is no daemon and no data directory, and
	// validate must not need either.
	isolateHome(t)
	dir, _ := writeDir(t, "cloudflare", []byte(specExample))
	code, _, errOut := runCLI(t, "integration", "validate", dir)
	if code != 0 {
		t.Errorf("exit code %d on a valid manifest: %s", code, short(errOut))
	}
}

func TestF24_A4_cliValidateUsageErrorsExitTwoAndTheCommandIsListed(t *testing.T) {
	isolateHome(t)
	code, out, _ := runCLI(t, "help")
	listed := false
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "integration" {
			listed = true
		}
	}
	if code != 0 || !listed {
		t.Fatalf("help (exit %d) does not list the integration command:\n%s", code, out)
	}
	dir, _ := writeDir(t, "cloudflare", []byte(specExample))
	for _, args := range [][]string{
		{"integration", "validate"},
		{"integration", "validate", dir, dir},
	} {
		code, out, errOut := runCLI(t, args...)
		if code != 2 {
			t.Errorf("%q exited %d, want 2 (usage)", args, code)
		}
		if !strings.Contains(errOut, "validate") || strings.Contains(errOut, "unknown command") {
			t.Errorf("%q: stderr must be a usage text for validate: %s", args, short(errOut))
		}
		if out != "" {
			t.Errorf("%q printed to stdout: %s", args, short(out))
		}
	}
}
