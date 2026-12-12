package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/jsonschema"
)

// Tests for M3 slice S13 (protocol addendum C): the additive schema amendments
// adopted as TERMINAL-LIST, FS-LIST-FRAME, FS-RESUME and GITHUB-PICKER, and the
// PROTOCOL.md section 8 reword of APPS-SEC8. Black box: documents are checked
// through jsonschema.Set.Validate and the files of protocol/fixtures; the
// method table counts and metadata are in c3b_test.go (117 methods).
//
// Naming: the slice has no numbered acceptance criteria, so a test is named
// after the feature that owns the amendment (F-09 terminal, F-10 projects,
// F-11 files, F-02 protocol) and S13.

const (
	s13Fixtures = "../../fixtures"
	s13Vectors  = "../../vectors"
	s13Doc      = "../../PROTOCOL.md"
)

func s13Set(t *testing.T) *jsonschema.Set {
	t.Helper()
	set, err := jsonschema.Load(os.DirFS(c3bSchemaDir))
	if err != nil {
		t.Fatalf("loading the schemas: %v", err)
	}
	return set
}

// s13Fixture parses an existing top-level fixture file into an object.
func s13Fixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s13Fixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return m
}

// s13With returns base plus key=val as JSON (base is not changed).
func s13With(t *testing.T, base map[string]any, key string, val any) []byte {
	t.Helper()
	m := map[string]any{}
	for k, v := range base {
		m[k] = v
	}
	m[key] = val
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func s13Accepts(t *testing.T, set *jsonschema.Set, target string, doc []byte, what string) {
	t.Helper()
	if err := set.Validate(target, doc); err != nil {
		t.Errorf("%s: %s rejects %s: %v", what, target, doc, err)
	}
}

func s13Rejects(t *testing.T, set *jsonschema.Set, target string, doc []byte, what string) {
	t.Helper()
	if err := set.Validate(target, doc); err == nil {
		t.Errorf("%s: %s accepts %s", what, target, doc)
	}
}

// s13Files returns the fixture files of a target ("fs.list.params"): the valid
// ones of protocol/fixtures, or the ones of protocol/fixtures/invalid.
func s13Files(t *testing.T, target string, invalid bool) map[string][]byte {
	t.Helper()
	dir := s13Fixtures
	if invalid {
		dir = filepath.Join(s13Fixtures, "invalid")
	}
	var paths []string
	for _, pat := range []string{target + ".json", target + ".*.json"} {
		p, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p...)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = b
	}
	return out
}

// ---- F-09, TERMINAL-LIST: terminal.list takes a nullable project_id ----

func TestF09_S13_terminalListProjectIdNullableServerScope(t *testing.T) {
	tr := c3bLoad(t)
	e, ok := tr.methods["terminal.list"]
	if !ok {
		t.Fatal("terminal.list is not defined")
	}
	for key, want := range map[string]string{"x-min-role": "member", "x-proof": "never", "x-scope": "server"} {
		if got := c3bMethodField(e, key); got != want {
			t.Errorf("terminal.list %s = %q, want %q", key, got, want)
		}
	}
	set := s13Set(t)
	const target = "terminal.list.params"
	base := s13Fixture(t, "terminal.list.params.json")
	s13Accepts(t, set, target, s13With(t, base, "project_id", base["project_id"]), "a project id (unchanged)")
	s13Accepts(t, set, target, []byte(`{"project_id":null}`), "null means every terminal the caller may see")
	s13Rejects(t, set, target, []byte(`{"project_id":7}`), "a number")
	s13Rejects(t, set, target, []byte(`{"project_id":"not-a-ulid"}`), "a string that is no ULID")
	s13Rejects(t, set, target, []byte(`{"project_id":null,"extra":1}`), "an unknown member")
	s13Accepts(t, set, "terminal.list.result", mustRead(t, filepath.Join(s13Fixtures, "terminal.list.result.json")), "the existing result")
	// invalid/terminal.list.params.project-id-null.json says null is invalid
	// today; with TERMINAL-LIST that fixture must go (or be replaced by a
	// still-invalid case such as a number), so no invalid fixture may hold null.
	for name, b := range s13Files(t, target, true) {
		s13Rejects(t, set, target, b, "invalid/"+name)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---- F-11: FS-LIST-FRAME and FS-RESUME, additive optional members ----

// s13Member is one new optional member of a params or result schema: the
// unchanged fixture stays valid, a value of the right type is accepted, wrong
// types and unknown members are rejected.
type s13Member struct {
	target, fixture, key string
	good                 []any
	bad                  []any
}

func (c s13Member) run(t *testing.T) {
	t.Helper()
	set := s13Set(t)
	base := s13Fixture(t, c.fixture)
	if _, has := base[c.key]; has {
		t.Fatalf("%s already holds %s; the oracle expects an existing fixture without it", c.fixture, c.key)
	}
	s13Accepts(t, set, c.target, mustRead(t, filepath.Join(s13Fixtures, c.fixture)), "the existing fixture, additive")
	for _, g := range c.good {
		s13Accepts(t, set, c.target, s13With(t, base, c.key, g), c.key+" good value")
	}
	for _, b := range c.bad {
		s13Rejects(t, set, c.target, s13With(t, base, c.key, b), c.key+" bad value")
	}
	s13Rejects(t, set, c.target, s13With(t, base, "s13_unknown_member", 1), "an unknown member (closed object)")
}

func TestF11_S13_fsListCursorAndNextCursor(t *testing.T) {
	for _, c := range []s13Member{
		{"fs.list.params", "fs.list.params.json", "cursor", []any{"Y3Vyc29y", "0"}, []any{12, true, []any{}}},
		{"fs.list.result", "fs.list.result.truncated.json", "next_cursor", []any{"Y3Vyc29y"}, []any{12, true}},
	} {
		t.Run(c.target, c.run)
	}
}

func TestF11_S13_fsSearchCursorAndNextCursor(t *testing.T) {
	for _, c := range []s13Member{
		{"fs.search.params", "fs.search.params.name.json", "cursor", []any{"Y3Vyc29y", "0"}, []any{12, true, []any{}}},
		{"fs.search.result", "fs.search.result.name.json", "next_cursor", []any{"Y3Vyc29y"}, []any{12, true}},
	} {
		t.Run(c.target, c.run)
	}
}

func TestF11_S13_uploadBeginResultOffset(t *testing.T) {
	s13Member{
		"fs.upload.begin.result", "fs.upload.begin.result.json", "offset",
		[]any{0, 1048576}, []any{"1048576", 1.5, true},
	}.run(t)
	// The request side already carries offset (resume point) and is unchanged.
	set := s13Set(t)
	base := s13Fixture(t, "fs.upload.begin.params.json")
	s13Accepts(t, set, "fs.upload.begin.params", s13With(t, base, "offset", 1048576), "params offset")
}

func TestF11_S13_downloadBeginResultEtag(t *testing.T) {
	s13Member{
		"fs.download.begin.result", "fs.download.begin.result.json", "etag",
		[]any{"m1765000000000-1048576"}, []any{12, true},
	}.run(t)
	set := s13Set(t)
	base := s13Fixture(t, "fs.download.begin.params.resume.json")
	s13Accepts(t, set, "fs.download.begin.params", s13With(t, base, "offset", 1048576), "params offset")
}

// ---- F-10, GITHUB-PICKER: one member-role repository-list method ----

// The name is the slice's choice (PLAN.md leaves it open): it follows
// github.pr.list and github.runs.list.
func TestF10_S13_githubReposListMethodDefinedWithFixtures(t *testing.T) {
	tr := c3bLoad(t)
	e, ok := tr.methods["github.repos.list"]
	if !ok {
		t.Fatal("github.repos.list is not defined")
	}
	if e.file != "github.json" {
		t.Errorf("github.repos.list is in %s, want github.json", e.file)
	}
	for key, want := range map[string]string{"x-min-role": "member", "x-proof": "never", "x-scope": "server"} {
		if got := c3bMethodField(e, key); got != want {
			t.Errorf("github.repos.list %s = %q, want %q", key, got, want)
		}
	}
	set := s13Set(t)
	s13Rejects(t, set, "github.repos.list.params", []byte(`{"s13_unknown_member":1}`), "an unknown member (closed object)")
	s13Rejects(t, set, "github.repos.list.params", []byte(`[]`), "an array")
	for _, part := range []string{"params", "result"} {
		target := "github.repos.list." + part
		valid, invalid := s13Files(t, target, false), s13Files(t, target, true)
		if len(valid) == 0 {
			t.Errorf("no valid fixture for %s", target)
		}
		if len(invalid) == 0 {
			t.Errorf("no invalid fixture for %s (protocol/fixtures/invalid/%s.<case>.json)", target, target)
		}
		for name, b := range valid {
			s13Accepts(t, set, target, b, name)
		}
		for name, b := range invalid {
			s13Rejects(t, set, target, b, "invalid/"+name)
		}
	}
}

// ---- every new member has a valid and an invalid fixture ----

func TestF10_S13_newMembersHaveValidAndInvalidFixtures(t *testing.T) {
	for _, c := range []struct {
		target, key string
		nullValid   bool // the valid fixture carries the member as null
	}{
		{"terminal.list.params", "project_id", true},
		{"fs.list.params", "cursor", false},
		{"fs.list.result", "next_cursor", false},
		{"fs.search.params", "cursor", false},
		{"fs.search.result", "next_cursor", false},
		{"fs.upload.begin.result", "offset", false},
		{"fs.download.begin.result", "etag", false},
	} {
		t.Run(c.target+"/"+c.key, func(t *testing.T) {
			has := func(files map[string][]byte, wantNull bool) bool {
				for _, b := range files {
					var m map[string]any
					if json.Unmarshal(b, &m) != nil {
						continue
					}
					if v, ok := m[c.key]; ok && (!wantNull || v == nil) {
						return true
					}
				}
				return false
			}
			if !has(s13Files(t, c.target, false), c.nullValid) {
				what := "a valid fixture holding " + c.key
				if c.nullValid {
					what += " as null"
				}
				t.Errorf("no %s for %s", what, c.target)
			}
			if !has(s13Files(t, c.target, true), false) {
				t.Errorf("no invalid fixture holding %s for %s", c.key, c.target)
			}
		})
	}
}

// ---- F-02, APPS-SEC8: PROTOCOL.md section 8 certificate paragraph ----

func TestF02_S13_certificateParagraphRewordedForVerifyAndRebuild(t *testing.T) {
	var para string
	for _, line := range strings.Split(string(mustRead(t, s13Doc)), "\n") {
		if strings.Contains(line, "`tampered` is `certificate`") {
			para = line
		}
	}
	if para == "" {
		t.Fatal("the certificate.json paragraph (with `tampered` is `certificate`) is not in PROTOCOL.md")
	}
	if strings.Contains(para, "Ed25519 is deterministic, so implementations reproduce both byte-exact") {
		t.Error("the paragraph still says every implementation reproduces the signature byte-exact")
	}
	low := strings.ToLower(para)
	for _, w := range []string{"rebuild", "verif", "deterministic", "64", "`signed`", "`certificate`", "`tampered`"} {
		if !strings.Contains(low, w) {
			t.Errorf("the paragraph does not mention %q: it must say implementations verify `certificate` and rebuild `signed` and the body bytes byte-exact, and that reproducing the 64-byte signature is required only where Ed25519 signing is deterministic", w)
		}
	}
}

// ---- freeze: no vector byte changes (APPS-FREEZE) ----

// The five frozen vector files (S09 and S11 keep them byte-identical to
// ad6f22a) and the three later ones; the gate also runs git diff against
// ad6f22a, this test does not need git.
func TestF02_S13_vectorFilesStayByteIdentical(t *testing.T) {
	for name, want := range map[string]string{
		"handshake.json":   "808f88165f2fe58fa09bfd3e0c169aca099b31bc84670c44340ecef3b25f516e",
		"transport.json":   "75796e57386f291acbf2d63b3246fa57468378c9634e14de3e7dd600959cc870",
		"frames.json":      "5b5eaecd0b12cf3d4f5c31c49ad628ad76b6ac9d1a42512babbd9294e08b8758",
		"proof.json":       "e2a0bd23ef91427286361439f67439dc2a21efbff12fc6bab81292415b4bcf95",
		"certificate.json": "f93c5577f0f9dc457bb8589ec21e118441480c6ea9a741d07d92043e502d16e6",
		"relay.json":       "6d073639c93714325bf637f5c3860570a20500a14d51b6c1b4eecf4f3a711077",
		"pairing.json":     "1786e96592f1ef7661bec33015ddce052fd6d085941b5562cae144269613c182",
		"push.json":        "d77fa66452a7d17070ea7f102ced0fd27c9024fc2d496e7060d23418aabe66cf",
	} {
		sum := sha256.Sum256(mustRead(t, filepath.Join(s13Vectors, name)))
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("protocol/vectors/%s changed (sha256 %s); no vector byte may change in S13", name, got)
		}
	}
}
