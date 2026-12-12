package jsonschema

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/shipafk/shipafk/protocol"
)

// Tests for F-02 slice S04 (PLAN.md): the validator importable as a package,
// the schemas embedded by protocol/embed.go, and the caps on hostile input.
// The moved validator tests keep their TestF02_M0_ names; these cover only
// what the move adds. The slice has no numbered acceptance criterion, hence S04
// in the names.

const (
	s04SchemaDir  = "../../protocol/schema"
	s04FixtureDir = "../../protocol/fixtures"

	// s04Schema accepts nested objects and arrays of any depth, strings and
	// integers, so only the validator's own caps can reject a document.
	s04Schema = `{"$defs":{"any":{"type":["object","array","string","integer"],` +
		`"additionalProperties":{"$ref":"#/$defs/any"},"items":{"$ref":"#/$defs/any"}}},` +
		`"methods":{"ns.echo":{"description":"d","x-min-role":"member","x-proof":"never","x-scope":"server",` +
		`"params":{"type":"object","additionalProperties":{"$ref":"#/$defs/any"}},` +
		`"result":{"type":"object","additionalProperties":false}}},` +
		`"events":{"ns.changed":{"type":"object","additionalProperties":false}}}`

	s04Marker = "S04-PAYLOAD-MARKER"
	s04Echo   = "ns.echo.params"
)

func s04Load(t *testing.T) *Set {
	t.Helper()
	set, err := Load(fstest.MapFS{"ns.json": {Data: []byte(s04Schema)}})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if set == nil {
		t.Fatal("Load returned a nil set and no error")
	}
	// The twin every negative test below leans on.
	if err := set.Validate(s04Echo, []byte(`{"a":"x"}`)); err != nil {
		t.Fatalf("Validate rejects a valid document: %v", err)
	}
	return set
}

func s04Real(t *testing.T) *Set {
	t.Helper()
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := Load(sub)
	if err != nil {
		t.Fatalf("Load of the embedded schemas: %v", err)
	}
	if set == nil {
		t.Fatal("Load returned a nil set and no error")
	}
	return set
}

func s04JSONFiles(t *testing.T, fsys fs.FS, dir string) []string {
	t.Helper()
	ents, err := fs.ReadDir(fsys, dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	return names
}

func s04Chain(depth int, open, closer, leaf string) []byte {
	return []byte(`{"a":` + strings.Repeat(open, depth) + leaf + strings.Repeat(closer, depth) + `}`)
}

// ---- embedding ----

func TestF02_S04_embedHoldsEveryDiskSchemaFile(t *testing.T) {
	disk := s04JSONFiles(t, os.DirFS(s04SchemaDir), ".")
	if len(disk) == 0 {
		t.Fatalf("no schema files in %s", s04SchemaDir)
	}
	emb := s04JSONFiles(t, protocol.Schemas, "schema")
	if !slices.Equal(disk, emb) {
		t.Fatalf("embedded files %v, want the files on disk %v", emb, disk)
	}
	for _, name := range disk {
		want, err := os.ReadFile(filepath.Join(s04SchemaDir, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := fs.ReadFile(protocol.Schemas, "schema/"+name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: embedded bytes differ from the file on disk", name)
		}
	}
}

func TestF02_S04_embeddedSetNamesMatchTheFiles(t *testing.T) {
	var methods, events []string
	for _, name := range s04JSONFiles(t, os.DirFS(s04SchemaDir), ".") {
		b, err := os.ReadFile(filepath.Join(s04SchemaDir, name))
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Methods map[string]json.RawMessage `json:"methods"`
			Events  map[string]json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for m := range f.Methods {
			methods = append(methods, m)
		}
		for e := range f.Events {
			events = append(events, e)
		}
	}
	if len(methods) == 0 || len(events) == 0 {
		t.Fatalf("the schema files define %d methods and %d events", len(methods), len(events))
	}
	set := s04Real(t)
	slices.Sort(methods)
	slices.Sort(events)
	if got := slices.Sorted(slices.Values(set.Methods())); !slices.Equal(got, methods) {
		t.Errorf("Methods() has %d names, the files define %d; they differ", len(got), len(methods))
	}
	if got := slices.Sorted(slices.Values(set.Events())); !slices.Equal(got, events) {
		t.Errorf("Events() has %d names, the files define %d; they differ", len(got), len(events))
	}
}

func TestF02_S04_embeddedSetLeavesEveryRealFixtureUnchanged(t *testing.T) {
	set := s04Real(t)
	target := func(file string) string {
		segs := strings.Split(strings.TrimSuffix(file, ".json"), ".")
		for i := len(segs) - 1; i >= 0; i-- {
			if s := segs[i]; s == "params" || s == "result" || s == "payload" {
				return strings.Join(segs[:i+1], ".")
			}
		}
		t.Fatalf("%s: no params, result or payload part", file)
		return ""
	}
	for _, invalid := range []bool{false, true} {
		dir := s04FixtureDir
		if invalid {
			dir = filepath.Join(dir, "invalid")
		}
		files := s04JSONFiles(t, os.DirFS(dir), ".")
		if len(files) == 0 {
			t.Fatalf("no fixtures in %s", dir)
		}
		for _, f := range files {
			b, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatal(err)
			}
			err = set.Validate(target(f), b)
			switch {
			case invalid && err == nil:
				t.Errorf("invalid/%s validates", f)
			case !invalid && err != nil:
				t.Errorf("%s: %v", f, err)
			}
		}
	}
}

// ---- the exported API ----

func TestF02_S04_validateUnknownDefIsAnError(t *testing.T) {
	set := s04Load(t)
	if err := set.Validate("no.such.params", []byte(`{}`)); err == nil {
		t.Error("an unknown def validated")
	}
	if got := set.Methods(); !slices.Equal(got, []string{"ns.echo"}) {
		t.Errorf("Methods() = %v, want [ns.echo]", got)
	}
	if got := set.Events(); !slices.Equal(got, []string{"ns.changed"}) {
		t.Errorf("Events() = %v, want [ns.changed]", got)
	}
}

func TestF02_S04_loadReportsBrokenSchemasWithoutPanicking(t *testing.T) {
	s04Load(t)
	for name, files := range map[string]fstest.MapFS{
		"not json":       {"ns.json": {Data: []byte(`{`)}},
		"unknown member": {"ns.json": {Data: []byte(`{"nope":{}}`)}},
	} {
		if set, err := Load(files); err == nil {
			t.Errorf("%s: Load succeeded (set %v)", name, set)
		}
	}
}

// ---- hostile pre-auth input (handshake.init reaches the validator) ----

// A real document is at most 65,514 bytes (one frame, PROTOCOL.md 4.1) and the
// deepest real fixture nests 9 levels, so none of this may be refused.
func TestF02_S04_capsDoNotChangeAcceptedDocuments(t *testing.T) {
	set := s04Load(t)
	for name, doc := range map[string][]byte{
		"depth 24 objects": s04Chain(24, `{"a":`, `}`, `1`),
		"depth 24 arrays":  s04Chain(24, `[`, `]`, `1`),
		"one full frame": func() []byte {
			const pre, post = `{"a":"`, `"}`
			return []byte(pre + strings.Repeat("a", 65514-len(pre)-len(post)) + post)
		}(),
	} {
		if err := set.Validate(s04Echo, doc); err != nil {
			t.Errorf("%s (%d bytes): %v", name, len(doc), err)
		}
	}
}

func TestF02_S04_hostileNestingIsRejectedQuietly(t *testing.T) {
	set := s04Load(t)
	leaf := `"` + s04Marker + `"`
	for name, doc := range map[string][]byte{
		"5,000 objects":            s04Chain(5000, `{"a":`, `}`, leaf),
		"5,000 arrays":             s04Chain(5000, `[`, `]`, leaf),
		"100,000 objects":          s04Chain(100000, `{"a":`, `}`, leaf),
		"1,000,000 arrays":         s04Chain(1000000, `[`, `]`, leaf),
		"1,000,000 never closed":   []byte(`{"a":` + strings.Repeat(`[`, 1000000) + leaf),
		"1,000,000 objects opened": []byte(strings.Repeat(`{"a":`, 1000000)),
	} {
		err := set.Validate(s04Echo, doc)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if msg := err.Error(); len(msg) > 1024 || strings.Contains(msg, s04Marker) {
			t.Errorf("%s: the error is %d bytes or repeats the payload", name, len(msg))
		}
	}
}

func TestF02_S04_hostileSizeIsRejectedQuietly(t *testing.T) {
	set := s04Load(t)
	const sz = 64 << 20
	str := func() []byte {
		b := make([]byte, 0, sz+16)
		b = append(b, `{"a":"`...)
		b = append(b, bytes.Repeat([]byte(s04Marker), sz/len(s04Marker))...)
		return append(b, `"}`...)
	}()
	pad := append([]byte(`{}`), bytes.Repeat([]byte(" "), sz)...)
	for name, doc := range map[string][]byte{"64 MiB string": str, "64 MiB of padding": pad} {
		err := set.Validate(s04Echo, doc)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if msg := err.Error(); len(msg) > 1024 || strings.Contains(msg, s04Marker) {
			t.Errorf("%s: the error is %d bytes or repeats the payload", name, len(msg))
		}
	}
}

func TestF02_S04_garbageIsAnErrorNotAPanic(t *testing.T) {
	set := s04Load(t)
	for name, doc := range map[string][]byte{
		"nil":           nil,
		"empty":         {},
		"blank":         []byte(" \n"),
		"null":          []byte(`null`),
		"array":         []byte(`[]`),
		"open brace":    []byte(`{`),
		"open member":   []byte(`{"a":`),
		"binary":        {0xff, 0xfe, 0x00},
		"two values":    []byte(`{"a":1}{"a":2}`),
		"trailing text": []byte(`{"a":1} x`),
		"hex number":    []byte(`{"a":0x1}`),
		"leading zero":  []byte(`{"a":01}`),
		"huge exponent": []byte(`{"a":1e99999999999999999999}`),
	} {
		if err := set.Validate(s04Echo, doc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
