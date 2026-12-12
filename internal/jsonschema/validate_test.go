package jsonschema

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Tests for F-02 M0 slice C3a: the schema validator and --check-fixtures
// (PROTOCOL.md section 7). Every negative test first loads or checks its
// unmodified twin, so a validator that rejects everything cannot pass.

// ---- helpers ----

// JSON escapes, assembled from pieces so that no editor or tool turns them into
// literal characters.
const (
	bs        = `\`
	eAcute    = bs + `u00e9`                // U+00E9: one code point
	eCombined = `e` + bs + `u0301`          // e and U+0301: two code points
	grin      = bs + `ud83d` + bs + `ude00` // U+1F600 as a surrogate pair: one code point
)

// q returns the JSON string literal made of parts.
func q(parts ...string) string { return `"` + strings.Join(parts, "") + `"` }

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// merge returns base with over applied; an empty value in over deletes the file.
func merge(base, over map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

func dirOf(t *testing.T, files map[string]string) string {
	t.Helper()
	d := t.TempDir()
	writeTree(t, d, files)
	return d
}

func mustLoad(t *testing.T, files map[string]string) *Set {
	t.Helper()
	set, err := loadSchemas(dirOf(t, files))
	if err != nil {
		t.Fatalf("loadSchemas: %v", err)
	}
	if set == nil {
		t.Fatal("loadSchemas returned a nil set and no error")
	}
	return set
}

// loadFails checks that the base set loads, then that base+over does not and
// that the error mentions want.
func loadFails(t *testing.T, over map[string]string, want string) {
	t.Helper()
	mustLoad(t, baseSchema)
	_, err := loadSchemas(dirOf(t, merge(baseSchema, over)))
	if err == nil {
		t.Fatalf("loadSchemas succeeded, want an error mentioning %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("loadSchemas error %q does not mention %q", err, want)
	}
}

func okDoc(t *testing.T, set *Set, target, doc string) {
	t.Helper()
	if err := set.Validate(target, []byte(doc)); err != nil {
		t.Errorf("%s: %s should validate, got %v", target, doc, err)
	}
}

func badDoc(t *testing.T, set *Set, target, doc string) {
	t.Helper()
	if err := set.Validate(target, []byte(doc)); err == nil {
		t.Errorf("%s: %s should not validate", target, doc)
	}
}

func jsonKeys(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- base schema set: one file per kind of definition ----

const (
	objA = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`
	objB = `{"type":"object","properties":{"b":{"type":"integer"}},"required":["b"],"additionalProperties":false}`
	meta = `"x-min-role":"member","x-proof":"never","x-scope":"server",`
)

func entry(metaKeys, params, result string) string {
	return `{"description":"d",` + metaKeys + `"params":` + params + `,"result":` + result + `}`
}

func nsFile(methodEntry string) string {
	return `{"methods":{"ns.echo":` + methodEntry + `}}`
}

var baseSchema = map[string]string{
	"ns.json":          nsFile(entry(meta, objA, objB)),
	"events.json":      `{"events":{"ns.changed":` + objA + `}}`,
	"event-kinds.json": `{"kinds":{"note":` + objA + `}}`,
	"common.json":      `{"$defs":{"id":{"type":"string"}},"messages":{"envelope":` + objA + `}}`,
}

// positions lists the places a schema may appear; files builds a schema set
// override with bad in that place.
var positions = []struct {
	name  string
	files func(bad string) map[string]string
}{
	{"message", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":` + b + `}}`}
	}},
	{"property", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":{"type":"object","properties":{"p":` + b + `},"additionalProperties":false}}}`}
	}},
	{"items", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":{"type":"array","items":` + b + `}}}`}
	}},
	{"oneOf", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":{"oneOf":[{"type":"integer"},` + b + `]}}}`}
	}},
	{"additionalProperties", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":{"type":"object","additionalProperties":` + b + `}}}`}
	}},
	{"defs", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"$defs":{"d":` + b + `}}`}
	}},
	{"method params", func(b string) map[string]string {
		return map[string]string{"ns.json": nsFile(entry(meta, b, objB))}
	}},
	{"method result", func(b string) map[string]string {
		return map[string]string{"ns.json": nsFile(entry(meta, objA, b))}
	}},
	{"method params property", func(b string) map[string]string {
		return map[string]string{"ns.json": nsFile(entry(meta, `{"type":"object","properties":{"p":`+b+`},"additionalProperties":false}`, objB))}
	}},
	{"nested defs", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"messages":{"bad":{"type":"string","$defs":{"d":` + b + `}}}}`}
	}},
	{"event", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"events":{"bad.ev":` + b + `}}`}
	}},
	{"kind", func(b string) map[string]string {
		return map[string]string{"bad.json": `{"kinds":{"bad":` + b + `}}`}
	}},
}

func eachPosition(t *testing.T, bad, want string) {
	t.Helper()
	for _, p := range positions {
		t.Run(p.name, func(t *testing.T) { loadFails(t, p.files(bad), want) })
	}
}

// ---- 1. every keyword of the subset, positive and negative ----

var keywordCases = []struct {
	name, schema   string
	valid, invalid []string
}{
	{"type_string", `{"type":"string"}`,
		[]string{`""`, `"a"`}, []string{`1`, `true`, `null`, `[]`, `{}`}},
	{"type_integer", `{"type":"integer"}`,
		[]string{`0`, `-3`, `100`, `9007199254740991`},
		[]string{`1.0`, `1.5`, `1e2`, `1E2`, `-1.0`, `"1"`, `true`, `null`}},
	{"type_number", `{"type":"number"}`,
		[]string{`1`, `1.5`, `1e2`, `-0.5`}, []string{`"1"`, `null`, `true`, `[]`}},
	{"type_boolean", `{"type":"boolean"}`,
		[]string{`true`, `false`}, []string{`0`, `"true"`, `null`}},
	{"type_null", `{"type":"null"}`,
		[]string{`null`}, []string{`0`, `""`, `false`, `{}`}},
	{"type_array", `{"type":"array"}`,
		[]string{`[]`, `[1,"a"]`}, []string{`{}`, `"a"`, `null`}},
	{"type_object", `{"type":"object","additionalProperties":{}}`,
		[]string{`{}`, `{"a":1}`}, []string{`[]`, `"a"`, `null`, `1`}},
	{"type_list", `{"type":["string","null"]}`,
		[]string{`"a"`, `null`}, []string{`1`, `[]`, `true`}},
	{"type_list_integer_string", `{"type":["integer","string"]}`,
		[]string{`1`, `"x"`}, []string{`1.5`, `null`}},
	{"properties", `{"type":"object","properties":{"a":{"type":"integer"}},"additionalProperties":false}`,
		[]string{`{}`, `{"a":1}`}, []string{`{"a":"x"}`, `{"a":1.5}`, `{"b":1}`}},
	{"required", `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"],"additionalProperties":false}`,
		[]string{`{"a":"x"}`, `{"a":"x","b":"y"}`}, []string{`{}`, `{"b":"y"}`, `{"a":null}`}},
	{"required_present_null", `{"type":"object","required":["a"],"additionalProperties":{}}`,
		[]string{`{"a":null}`, `{"a":1,"b":2}`}, []string{`{}`, `{"b":1}`}},
	{"additionalProperties_false", `{"type":"object","properties":{"a":{}},"additionalProperties":false}`,
		[]string{`{}`, `{"a":1}`}, []string{`{"b":1}`, `{"a":1,"b":1}`}},
	{"additionalProperties_true", `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true}`,
		[]string{`{"a":"x"}`, `{"a":"x","b":1}`}, []string{`{"a":1}`}},
	{"additionalProperties_schema", `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":{"type":"boolean"}}`,
		[]string{`{}`, `{"x":true,"a":"s"}`}, []string{`{"x":"s"}`, `{"x":1}`, `{"a":true}`}},
	{"additionalProperties_empty_schema", `{"type":"object","additionalProperties":{}}`,
		[]string{`{}`, `{"x":[1],"y":null}`}, []string{`[]`}},
	{"items", `{"type":"array","items":{"type":"integer"}}`,
		[]string{`[]`, `[1,2]`}, []string{`[1,"a"]`, `["a"]`, `[1.5]`}},
	{"items_any", `{"type":"array","items":{}}`,
		[]string{`[]`, `[1,"a",null,{}]`}, []string{`{}`}},
	{"enum", `{"enum":["a","b"]}`,
		[]string{`"a"`, `"b"`}, []string{`"c"`, `1`, `null`, `["a"]`}},
	{"enum_mixed", `{"enum":[1,null,"x"]}`,
		[]string{`1`, `null`, `"x"`, `1.0`, `1e0`}, []string{`2`, `true`, `"1"`, `0`}},
	{"enum_integers", `{"enum":[-32700,-32000]}`,
		[]string{`-32700`, `-32000`, `-32000.0`, `-3.2e4`, `-32e3`}, []string{`-32001`, `-32000.5`}},
	{"enum_integers_typed", `{"type":"integer","enum":[-32700,-32000]}`,
		[]string{`-32700`, `-32000`}, []string{`-32000.0`, `-3.2e4`, `-32e3`, `-32001`}},
	{"const_string", `{"const":"x"}`,
		[]string{`"x"`}, []string{`"y"`, `1`, `null`}},
	{"const_bool", `{"const":true}`,
		[]string{`true`}, []string{`false`, `1`, `"true"`}},
	{"const_integer", `{"const":1}`,
		[]string{`1`, `1.0`, `1e0`, `1E0`, `10e-1`}, []string{`2`, `true`, `"1"`, `1.5`, `0.9`}},
	{"const_integer_typed", `{"type":"integer","const":1}`,
		[]string{`1`}, []string{`1.0`, `1e0`, `1E0`, `2`}},
	{"const_null", `{"const":null}`,
		[]string{`null`}, []string{`0`, `false`, `""`, `{}`}},
	{"pattern_unanchored", `{"type":"string","pattern":"ab"}`,
		[]string{`"ab"`, `"xaby"`}, []string{`"a"`, `"ba"`, `""`}},
	{"pattern_anchored", `{"type":"string","pattern":"^ab$"}`,
		[]string{`"ab"`}, []string{`"xab"`, `"abx"`, `"ab\n"`, `""`}},
	{"pattern_ulid", `{"type":"string","pattern":"^[0-9A-HJKMNP-TV-Z]{26}$"}`,
		[]string{`"01J9ZX3K8Q4V7M2N5B6C1D0E8F"`},
		[]string{`"01j9zx3k8q4v7m2n5b6c1d0e8f"`, `"01J9ZX3K8Q4V7M2N5B6C1D0E8"`, `"01J9ZX3K8Q4V7M2N5B6C1D0E8FG"`, `"U1J9ZX3K8Q4V7M2N5B6C1D0E8F"`, `"I1J9ZX3K8Q4V7M2N5B6C1D0E8F"`}},
	{"minLength", `{"type":"string","minLength":2}`,
		[]string{`"ab"`, `"abc"`}, []string{`"a"`, `""`}},
	{"maxLength", `{"type":"string","maxLength":2}`,
		[]string{`""`, `"ab"`}, []string{`"abc"`}},
	{"length_counts_code_points", `{"type":"string","minLength":1,"maxLength":1}`,
		[]string{q(eAcute), q(grin), q("x")},
		[]string{q(eCombined), q("ab"), q(grin, grin), q(eAcute, eAcute), `""`}},
	{"minLength_code_points", `{"type":"string","minLength":2}`,
		[]string{q(grin, grin), q(eCombined), q(eAcute, "x")}, []string{q(grin), q(eAcute)}},
	{"maxLength_code_points", `{"type":"string","maxLength":2}`,
		[]string{q(grin, grin), q(eAcute), q(eCombined)}, []string{q(grin, grin, grin), q(eCombined, "x")}},
	{"minimum", `{"type":"integer","minimum":0}`,
		[]string{`0`, `5`}, []string{`-1`}},
	{"minimum_fraction", `{"type":"number","minimum":0.5}`,
		[]string{`0.5`, `1`}, []string{`0.4`, `0`}},
	{"maximum", `{"type":"integer","maximum":10}`,
		[]string{`10`, `-5`}, []string{`11`}},
	{"id_range", `{"type":"integer","minimum":0,"maximum":9007199254740991}`,
		[]string{`0`, `9007199254740991`},
		[]string{`-1`, `9007199254740992`, `9007199254740993`, `99999999999999999999`, `1e3`}},
	{"type_integer_range", `{"type":"integer"}`,
		[]string{`0`, `9007199254740991`, `-9007199254740991`},
		[]string{`9007199254740992`, `-9007199254740992`, `9007199254740993`, `99999999999999999999`, `-99999999999999999999`}},
	{"type_integer_range_with_minimum_only", `{"type":"integer","minimum":0}`,
		[]string{`9007199254740991`}, []string{`9007199254740992`}},
	{"type_integer_range_nested", `{"type":"object","properties":{"a":{"type":"integer"},"l":{"type":"array","items":{"type":"integer"}},"n":{"type":["integer","null"]}},"additionalProperties":false}`,
		[]string{`{"a":9007199254740991,"l":[-9007199254740991],"n":null}`},
		[]string{`{"a":9007199254740992}`, `{"l":[1,9007199254740992]}`, `{"n":-9007199254740992}`}},
	{"type_integer_range_additional_properties", `{"type":"object","additionalProperties":{"type":"integer"}}`,
		[]string{`{"x":9007199254740991}`}, []string{`{"x":9007199254740992}`}},
	{"minItems", `{"type":"array","minItems":1}`,
		[]string{`[1]`, `[1,2]`}, []string{`[]`}},
	{"maxItems", `{"type":"array","maxItems":1}`,
		[]string{`[]`, `[1]`}, []string{`[1,2]`}},
	{"oneOf_zero_or_one", `{"oneOf":[{"type":"string"},{"type":"integer"}]}`,
		[]string{`"a"`, `1`}, []string{`null`, `1.5`, `true`}},
	{"oneOf_two_branches_match", `{"oneOf":[{"type":"integer"},{"type":"number"}]}`,
		[]string{`1.5`}, []string{`1`, `"x"`}},
	{"oneOf_exclusive_objects",
		`{"oneOf":[` +
			`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"null"}},"required":["a","b"],"additionalProperties":false},` +
			`{"type":"object","properties":{"a":{"type":"null"},"b":{"type":"string"}},"required":["a","b"],"additionalProperties":false}]}`,
		[]string{`{"a":"x","b":null}`, `{"a":null,"b":"y"}`},
		[]string{`{"a":null,"b":null}`, `{"a":"x","b":"y"}`, `{"a":"x"}`}},
	{"description", `{"type":"string","description":"words"}`,
		[]string{`"a"`}, []string{`1`}},
	{"description_nested", `{"type":"object","description":"d","properties":{"a":{"type":"integer","description":"e"}},"additionalProperties":false}`,
		[]string{`{"a":1}`}, []string{`{"a":"x"}`}},
}

func TestF02_M0_keywords(t *testing.T) {
	for _, c := range keywordCases {
		t.Run(c.name, func(t *testing.T) {
			set := mustLoad(t, map[string]string{"t.json": `{"messages":{"t":` + c.schema + `}}`})
			for _, d := range c.valid {
				okDoc(t, set, "t.payload", d)
			}
			for _, d := range c.invalid {
				badDoc(t, set, "t.payload", d)
			}
		})
	}
}

// Keyword names used as data (property names, $defs names, const and enum
// values) are not keywords.
func TestF02_M0_keyword_names_as_data(t *testing.T) {
	set := mustLoad(t, map[string]string{"m.json": `{
"$defs":{"title":{"type":"string"},"format":{"type":"integer"}},
"messages":{
 "t":{"type":"object","properties":{"format":{"$ref":"#/$defs/title"},"title":{"$ref":"#/$defs/format"}},"required":["format"],"additionalProperties":false},
 "c":{"const":{"format":"x","allOf":[1]}},
 "e":{"enum":[{"title":"x"},"format"]}}}`})
	for _, d := range []string{`{"format":"x","title":3}`, `{"format":"x"}`} {
		okDoc(t, set, "t.payload", d)
	}
	for _, d := range []string{`{"title":3}`, `{"format":1}`, `{"format":"x","title":"3"}`} {
		badDoc(t, set, "t.payload", d)
	}
	okDoc(t, set, "c.payload", `{"format":"x","allOf":[1]}`)
	badDoc(t, set, "c.payload", `{"format":"y","allOf":[1]}`)
	okDoc(t, set, "e.payload", `{"title":"x"}`)
	okDoc(t, set, "e.payload", `"format"`)
	badDoc(t, set, "e.payload", `"title"`)
}

func TestF02_M0_validate_rejects_non_json(t *testing.T) {
	set := mustLoad(t, baseSchema)
	okDoc(t, set, "envelope.payload", `{"a":"x"}`)
	for _, d := range []string{``, `{`, `{"a":"x"} x`, `{'a':'x'}`, `{"a":"x",}`, `NaN`} {
		badDoc(t, set, "envelope.payload", d)
	}
}

func TestF02_M0_validate_targets(t *testing.T) {
	set := mustLoad(t, baseSchema)
	for target, doc := range map[string]string{
		"ns.echo.params":    `{"a":"x"}`,
		"ns.echo.result":    `{"b":1}`,
		"ns.changed.params": `{"a":"x"}`,
		"note.payload":      `{"a":"x"}`,
		"envelope.payload":  `{"a":"x"}`,
	} {
		okDoc(t, set, target, doc)
	}
	// params and result are separate schemas
	badDoc(t, set, "ns.echo.params", `{"b":1}`)
	badDoc(t, set, "ns.echo.result", `{"a":"x"}`)
	// unknown or wrong-part targets fail even for a document that fits a real target
	for _, target := range []string{
		"ns.echo.payload", "ns.changed.result", "ns.changed.payload", "note.params", "note.result",
		"envelope.params", "envelope.result", "nope.params", "nope.payload", "ns.echo", "ns", "",
		".params", "params", "envelope", "ns.params", "ns.echo.params.extra",
	} {
		badDoc(t, set, target, `{"a":"x"}`)
	}
}

// ---- $ref ----

var refCases = []struct {
	name           string
	files          map[string]string
	target         string
	valid, invalid []string
}{
	{"within_file", map[string]string{"m.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}},"messages":{"t":{"type":"object","properties":{"x":{"$ref":"#/$defs/id","description":"the id"}},"required":["x"],"additionalProperties":false}}}`},
		"t.payload", []string{`{"x":"a"}`}, []string{`{"x":"b"}`, `{"x":1}`, `{}`}},
	{"whole_schema", map[string]string{"m.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}},"messages":{"t":{"$ref":"#/$defs/id"}}}`},
		"t.payload", []string{`"a"`}, []string{`"b"`, `1`}},
	{"in_items_oneOf_additionalProperties", map[string]string{"m.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}},"messages":{"t":{"type":"object","properties":{"list":{"type":"array","items":{"$ref":"#/$defs/id"}},"alt":{"oneOf":[{"$ref":"#/$defs/id"},{"type":"integer"}]}},"additionalProperties":{"$ref":"#/$defs/id"}}}}`},
		"t.payload",
		[]string{`{"list":["a","a"],"alt":"a","extra":"a"}`, `{"alt":3}`, `{}`},
		[]string{`{"list":["a","b"]}`, `{"alt":"b"}`, `{"extra":"b"}`, `{"alt":1.5}`}},
	{"nested_pointer", map[string]string{"m.json": `{"$defs":{"obj":{"type":"object","properties":{"n":{"type":"integer","minimum":1}},"additionalProperties":false}},"messages":{"t":{"$ref":"#/$defs/obj/properties/n"}}}`},
		"t.payload", []string{`1`, `7`}, []string{`0`, `"x"`}},
	{"chain", map[string]string{"m.json": `{"$defs":{"a":{"$ref":"#/$defs/b"},"b":{"type":"integer"}},"messages":{"t":{"$ref":"#/$defs/a"}}}`},
		"t.payload", []string{`3`}, []string{`"3"`, `1.5`}},
	{"to_message", map[string]string{"m.json": `{"messages":{"t1":{"type":"string"},"t":{"$ref":"#/messages/t1"}}}`},
		"t.payload", []string{`"x"`}, []string{`1`}},
	{"nested_defs_in_message", map[string]string{"m.json": `{"messages":{"t":{"type":"object","properties":{"x":{"$ref":"#/messages/t/$defs/id"}},"required":["x"],"additionalProperties":false,"$defs":{"id":{"type":"string","pattern":"^a$"}}}}}`},
		"t.payload", []string{`{"x":"a"}`}, []string{`{"x":"b"}`, `{}`}},
	{"nested_defs_on_non_object", map[string]string{"m.json": `{"messages":{"t":{"$defs":{"a":{"type":"integer"}},"oneOf":[{"$ref":"#/messages/t/$defs/a"},{"type":"string"}]}}}`},
		"t.payload", []string{`1`, `"x"`}, []string{`null`, `1.5`, `true`}},
	{"nested_defs_in_property", map[string]string{"m.json": `{"messages":{"t":{"type":"object","properties":{"p":{"type":"string","$defs":{"d":{"type":"string","pattern":"^a$"}}},"q":{"$ref":"#/messages/t/properties/p/$defs/d"}},"additionalProperties":false}}}`},
		"t.payload", []string{`{"p":"zzz","q":"a"}`, `{}`}, []string{`{"q":"b"}`}},
	{"nested_defs_across_files", map[string]string{
		"common.json": `{"$defs":{"holder":{"type":"string","$defs":{"id":{"type":"string","pattern":"^a$"}}}}}`,
		"m.json":      `{"messages":{"t":{"$ref":"common.json#/$defs/holder/$defs/id"}}}`},
		"t.payload", []string{`"a"`}, []string{`"b"`}},
	{"nested_defs_in_method_params", map[string]string{
		"ns.json": nsFile(entry(meta,
			`{"type":"object","properties":{"x":{"$ref":"#/methods/ns.echo/params/$defs/id"}},"required":["x"],"additionalProperties":false,"$defs":{"id":{"type":"string","pattern":"^a$"}}}`, objB))},
		"ns.echo.params", []string{`{"x":"a"}`}, []string{`{"x":"b"}`, `{}`}},
	{"across_files", map[string]string{
		"common.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}}}`,
		"m.json":      `{"messages":{"t":{"type":"object","properties":{"x":{"$ref":"common.json#/$defs/id"}},"required":["x"],"additionalProperties":false}}}`},
		"t.payload", []string{`{"x":"a"}`}, []string{`{"x":"b"}`, `{"x":1}`, `{}`}},
	{"across_files_whole_schema", map[string]string{
		"common.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}}}`,
		"m.json":      `{"messages":{"t":{"$ref":"common.json#/$defs/id"}}}`},
		"t.payload", []string{`"a"`}, []string{`"b"`}},
	// the inner #/$defs/base is read in common.json, not in m.json (which defines its own)
	{"across_files_inner_ref_resolves_in_defining_file", map[string]string{
		"common.json": `{"$defs":{"base":{"type":"string","pattern":"^a$"},"id":{"$ref":"#/$defs/base"}}}`,
		"m.json":      `{"$defs":{"base":{"type":"string","pattern":"^b$"}},"messages":{"t":{"$ref":"common.json#/$defs/id"}}}`},
		"t.payload", []string{`"a"`}, []string{`"b"`}},
	{"across_files_in_method", map[string]string{
		"common.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}}}`,
		"ns.json": nsFile(entry(meta,
			`{"type":"object","properties":{"x":{"$ref":"common.json#/$defs/id"}},"required":["x"],"additionalProperties":false}`,
			`{"type":"object","properties":{"y":{"$ref":"common.json#/$defs/id"}},"additionalProperties":false}`))},
		"ns.echo.params", []string{`{"x":"a"}`}, []string{`{"x":"b"}`, `{}`}},
	{"across_files_in_method_result", map[string]string{
		"common.json": `{"$defs":{"id":{"type":"string","pattern":"^a$"}}}`,
		"ns.json": nsFile(entry(meta, objA,
			`{"type":"object","properties":{"y":{"$ref":"common.json#/$defs/id"}},"additionalProperties":false}`))},
		"ns.echo.result", []string{`{"y":"a"}`, `{}`}, []string{`{"y":"b"}`}},
}

func TestF02_M0_ref(t *testing.T) {
	for _, c := range refCases {
		t.Run(c.name, func(t *testing.T) {
			set := mustLoad(t, c.files)
			for _, d := range c.valid {
				okDoc(t, set, c.target, d)
			}
			for _, d := range c.invalid {
				badDoc(t, set, c.target, d)
			}
		})
	}
}

// $defs are file-scoped: two files may define the same name.
func TestF02_M0_defs_are_file_scoped(t *testing.T) {
	set := mustLoad(t, map[string]string{
		"a.json": `{"$defs":{"x":{"type":"string","pattern":"^a$"}},"messages":{"ta":{"$ref":"#/$defs/x"}}}`,
		"b.json": `{"$defs":{"x":{"type":"string","pattern":"^b$"}},"messages":{"tb":{"$ref":"#/$defs/x"}}}`,
	})
	okDoc(t, set, "ta.payload", `"a"`)
	badDoc(t, set, "ta.payload", `"b"`)
	okDoc(t, set, "tb.payload", `"b"`)
	badDoc(t, set, "tb.payload", `"a"`)
}

// ---- 2. load errors ----

func TestF02_M0_load_unknown_keyword(t *testing.T) {
	for kw, val := range map[string]string{
		"format": `"date"`, "allOf": `[{}]`, "anyOf": `[{}]`, "title": `"t"`,
		"$schema": `"https://json-schema.org/draft/2020-12/schema"`, "$id": `"x"`, "$comment": `"c"`,
		"default": `"x"`, "examples": `["x"]`, "patternProperties": `{}`, "uniqueItems": `true`,
		"exclusiveMinimum": `0`, "minProperties": `1`, "contains": `{}`, "propertyNames": `{}`,
		"dependentRequired": `{}`, "readOnly": `true`, "multipleOf": `2`, "$anchor": `"a"`,
		"unevaluatedProperties": `false`, "prefixItems": `[]`,
	} {
		t.Run(kw, func(t *testing.T) {
			bad := `{"type":"string","` + kw + `":` + val + `}`
			loadFails(t, positions[0].files(bad), kw)
		})
	}
}

func TestF02_M0_load_unknown_keyword_in_every_position(t *testing.T) {
	eachPosition(t, `{"type":"object","additionalProperties":false,"format":"date"}`, "format")
}

func TestF02_M0_load_x_key_outside_method_entry(t *testing.T) {
	for k, v := range map[string]string{"x-min-role": "member", "x-proof": "never", "x-scope": "server"} {
		t.Run(k, func(t *testing.T) {
			eachPosition(t, `{"type":"object","additionalProperties":false,"`+k+`":"`+v+`"}`, k)
		})
	}
}

func TestF02_M0_load_x_key_unknown_in_method_entry(t *testing.T) {
	loadFails(t, map[string]string{"ns.json": nsFile(entry(meta+`"x-foo":"bar",`, objA, objB))}, "x-foo")
	loadFails(t, map[string]string{"ns.json": nsFile(entry(meta+`"x-owner":true,`, objA, objB))}, "x-owner")
}

func TestF02_M0_load_x_key_bad_value(t *testing.T) {
	for _, c := range []struct{ name, role, proof, scope, want string }{
		{"role_unknown", `"root"`, `"never"`, `"server"`, "x-min-role"},
		{"role_empty", `""`, `"never"`, `"server"`, "x-min-role"},
		{"role_number", `1`, `"never"`, `"server"`, "x-min-role"},
		{"role_null", `null`, `"never"`, `"server"`, "x-min-role"},
		{"role_array", `["admin"]`, `"never"`, `"server"`, "x-min-role"},
		{"proof_unknown", `"member"`, `"sometimes"`, `"server"`, "x-proof"},
		{"proof_bool", `"member"`, `true`, `"server"`, "x-proof"},
		{"scope_unknown", `"member"`, `"never"`, `"global"`, "x-scope"},
		{"scope_array", `"member"`, `"never"`, `["server"]`, "x-scope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := `"x-min-role":` + c.role + `,"x-proof":` + c.proof + `,"x-scope":` + c.scope + `,`
			loadFails(t, map[string]string{"ns.json": nsFile(entry(m, objA, objB))}, c.want)
		})
	}
}

func TestF02_M0_load_x_key_every_valid_value(t *testing.T) {
	var ms []string
	i := 0
	for _, role := range []string{"pairing", "viewer", "member", "admin", "owner"} {
		for _, proof := range []string{"always", "never", "when_protected"} {
			for _, scope := range []string{"server", "project", "session"} {
				ms = append(ms, fmt.Sprintf(`"ns.m%d":%s`, i, entry(
					`"x-min-role":"`+role+`","x-proof":"`+proof+`","x-scope":"`+scope+`",`, objA, objB)))
				i++
			}
		}
	}
	mustLoad(t, map[string]string{"ns.json": `{"methods":{` + strings.Join(ms, ",") + `}}`})
}

func TestF02_M0_load_method_missing_metadata(t *testing.T) {
	for _, c := range []struct{ name, meta, want string }{
		{"min_role", `"x-proof":"never","x-scope":"server",`, "x-min-role"},
		{"proof", `"x-min-role":"member","x-scope":"server",`, "x-proof"},
		{"scope", `"x-min-role":"member","x-proof":"never",`, "x-scope"},
		{"all", ``, "x-min-role"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, map[string]string{"ns.json": nsFile(entry(c.meta, objA, objB))}, c.want)
		})
	}
}

func TestF02_M0_load_unknown_top_level_member(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"definitions", `{"definitions":{}}`, "definitions"},
		{"schema_member", `{"$schema":"x"}`, "$schema"},
		{"foo", `{"foo":1}`, "foo"},
		{"singular_method", `{"method":{}}`, "method"},
		{"beside_known_member", `{"messages":{"extra1":` + objA + `},"extras":{}}`, "extras"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, map[string]string{"extra.json": c.body}, c.want)
		})
	}
}

func TestF02_M0_load_ref_with_sibling(t *testing.T) {
	for i, sib := range []string{`"type":"string"`, `"minLength":1`, `"enum":["a"]`, `"properties":{}`, `"additionalProperties":false`} {
		t.Run(fmt.Sprintf("sibling%d", i), func(t *testing.T) {
			eachPosition(t, `{"$ref":"common.json#/$defs/id",`+sib+`}`, "$ref")
		})
	}
}

func TestF02_M0_load_ref_description_sibling_allowed(t *testing.T) {
	mustLoad(t, merge(baseSchema, map[string]string{"ok.json": `{"messages":{"ok":{"$ref":"common.json#/$defs/id","description":"words"}}}`}))
}

func TestF02_M0_load_ref_unresolvable(t *testing.T) {
	for i, ref := range []string{
		"#/$defs/nope", "common.json#/$defs/nope", "nofile.json#/$defs/id", "nope",
		"#/messages/nope/properties/x", "common.json#/messages/envelope/properties/zzz",
		"http://example.invalid/s.json#/a",
	} {
		t.Run(fmt.Sprintf("ref%d", i), func(t *testing.T) {
			loadFails(t, positions[0].files(`{"$ref":"`+ref+`"}`), ref)
		})
	}
}

func TestF02_M0_load_ref_unresolvable_in_every_position(t *testing.T) {
	eachPosition(t, `{"$ref":"#/$defs/nope"}`, "#/$defs/nope")
}

func TestF02_M0_load_object_needs_additional_properties(t *testing.T) {
	eachPosition(t, `{"type":"object"}`, "additionalProperties")
}

func TestF02_M0_load_object_variants_need_additional_properties(t *testing.T) {
	for name, bad := range map[string]string{
		"type_list":       `{"type":["object","null"]}`,
		"with_properties": `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`,
		"inner_object":    `{"type":"object","properties":{"a":{"type":"object"}},"additionalProperties":false}`,
		"items_object":    `{"type":"array","items":{"type":"object"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			loadFails(t, positions[0].files(bad), "additionalProperties")
		})
	}
}

func TestF02_M0_load_additional_properties_forms_and_non_objects_ok(t *testing.T) {
	mustLoad(t, map[string]string{"ok.json": `{"messages":{
"f":{"type":"object","additionalProperties":false},
"t":{"type":"object","additionalProperties":true},
"e":{"type":"object","additionalProperties":{}},
"s":{"type":"object","additionalProperties":{"type":"boolean"}},
"l":{"type":["object","null"],"additionalProperties":false},
"str":{"type":"string"},
"arr":{"type":"array"},
"nul":{"type":["string","null"]},
"any":{},
"one":{"oneOf":[{"type":"string"},{"type":"integer"}]}}}`})
}

func TestF02_M0_load_bad_type(t *testing.T) {
	for _, c := range []struct{ name, typ, want string }{
		{"misspelt", `"str"`, "str"},
		{"capitalised", `"Object"`, "Object"},
		{"plural", `"integers"`, "integers"},
		{"in_list", `["string","bogus"]`, "bogus"},
		{"number_value", `1`, "type"},
		{"number_in_list", `["string",1]`, "type"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, positions[0].files(`{"type":`+c.typ+`}`), c.want)
		})
	}
}

func TestF02_M0_load_bad_pattern(t *testing.T) {
	for _, c := range []struct{ name, pat string }{
		{"unclosed_group", `"("`},
		{"reversed_range", `"[z-a]"`},
		{"leading_star", `"*a"`},
		{"reversed_repeat", `"a{2,1}"`},
		{"not_a_string", `1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, positions[0].files(`{"type":"string","pattern":`+c.pat+`}`), "pattern")
		})
	}
}

func TestF02_M0_load_duplicate_name_across_files(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"method", `{"methods":{"ns.echo":` + entry(meta, objA, objB) + `}}`, "ns.echo"},
		{"event", `{"events":{"ns.changed":` + objA + `}}`, "ns.changed"},
		{"kind", `{"kinds":{"note":` + objA + `}}`, "note"},
		{"message", `{"messages":{"envelope":` + objA + `}}`, "envelope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, map[string]string{"dup.json": c.body}, c.want)
		})
	}
}

func TestF02_M0_load_bad_files(t *testing.T) {
	loadFails(t, map[string]string{"broken.json": `{"messages":`}, "broken.json")
	loadFails(t, map[string]string{"list.json": `[]`}, "list.json")
	if _, err := loadSchemas(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("loadSchemas of a missing directory should fail")
	}
}

func TestF02_M0_load_reads_only_json_files(t *testing.T) {
	mustLoad(t, merge(baseSchema, map[string]string{"notes.txt": "not json at all", "backup.json.bak": "{"}))
}

func TestF02_M0_load_malformed_keyword_values(t *testing.T) {
	const obj = `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false,`
	for _, c := range []struct{ name, schema, want string }{
		{"description_number", `{"type":"string","description":1}`, "description"},
		{"description_null", `{"type":"string","description":null}`, "description"},
		{"description_object", `{"type":"string","description":{}}`, "description"},
		{"description_array", `{"type":"string","description":["x"]}`, "description"},
		{"minLength_negative", `{"type":"string","minLength":-1}`, "minLength"},
		{"minLength_fraction", `{"type":"string","minLength":1.5}`, "minLength"},
		{"minLength_string", `{"type":"string","minLength":"1"}`, "minLength"},
		{"minLength_null", `{"type":"string","minLength":null}`, "minLength"},
		{"maxLength_negative", `{"type":"string","maxLength":-1}`, "maxLength"},
		{"maxLength_fraction", `{"type":"string","maxLength":2.5}`, "maxLength"},
		{"maxLength_string", `{"type":"string","maxLength":"2"}`, "maxLength"},
		{"minItems_negative", `{"type":"array","minItems":-1}`, "minItems"},
		{"minItems_fraction", `{"type":"array","minItems":0.5}`, "minItems"},
		{"maxItems_negative", `{"type":"array","maxItems":-1}`, "maxItems"},
		{"maxItems_fraction", `{"type":"array","maxItems":1.5}`, "maxItems"},
		{"maxItems_string", `{"type":"array","maxItems":"1"}`, "maxItems"},
		{"minimum_string", `{"type":"integer","minimum":"0"}`, "minimum"},
		{"minimum_bool", `{"type":"integer","minimum":true}`, "minimum"},
		{"minimum_null", `{"type":"integer","minimum":null}`, "minimum"},
		{"minimum_array", `{"type":"integer","minimum":[0]}`, "minimum"},
		{"maximum_string", `{"type":"integer","maximum":"1"}`, "maximum"},
		{"maximum_null", `{"type":"integer","maximum":null}`, "maximum"},
		{"enum_empty", `{"enum":[]}`, "enum"},
		{"enum_string", `{"enum":"a"}`, "enum"},
		{"enum_object", `{"enum":{}}`, "enum"},
		{"enum_null", `{"enum":null}`, "enum"},
		{"required_empty", obj + `"required":[]}`, "required"},
		{"required_string", obj + `"required":"a"}`, "required"},
		{"required_number_element", obj + `"required":[1]}`, "required"},
		{"required_mixed_elements", obj + `"required":["a",2]}`, "required"},
		{"required_object", obj + `"required":{}}`, "required"},
		{"required_null", obj + `"required":null}`, "required"},
		{"properties_array", `{"type":"object","properties":[],"additionalProperties":false}`, "properties"},
		{"properties_string", `{"type":"object","properties":"a","additionalProperties":false}`, "properties"},
		{"properties_null", `{"type":"object","properties":null,"additionalProperties":false}`, "properties"},
		{"items_array", `{"type":"array","items":[{"type":"string"}]}`, "items"},
		{"items_string", `{"type":"array","items":"x"}`, "items"},
		{"items_number", `{"type":"array","items":1}`, "items"},
		{"oneOf_empty", `{"oneOf":[]}`, "oneOf"},
		{"oneOf_object", `{"oneOf":{}}`, "oneOf"},
		{"oneOf_string", `{"oneOf":"x"}`, "oneOf"},
		{"oneOf_number_branch", `{"oneOf":[1]}`, "oneOf"},
		{"additionalProperties_string", `{"type":"object","additionalProperties":"no"}`, "additionalProperties"},
		{"additionalProperties_number", `{"type":"object","additionalProperties":1}`, "additionalProperties"},
		{"additionalProperties_null", `{"type":"object","additionalProperties":null}`, "additionalProperties"},
		{"additionalProperties_array", `{"type":"object","additionalProperties":[]}`, "additionalProperties"},
		{"ref_number", `{"$ref":1}`, "$ref"},
		{"ref_null", `{"$ref":null}`, "$ref"},
		{"ref_object", `{"$ref":{}}`, "$ref"},
		{"defs_array", `{"type":"string","$defs":[]}`, "$defs"},
		{"defs_string", `{"type":"string","$defs":"x"}`, "$defs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, positions[0].files(c.schema), c.want)
		})
	}
}

// params and result are object schemas, also through $ref (section 7).
func TestF02_M0_load_method_params_and_result_must_be_objects(t *testing.T) {
	str := `{"type":"string"}`
	for _, c := range []struct{ name, params, result string }{
		{"params_string", str, objB},
		{"params_array", `{"type":"array"}`, objB},
		{"params_integer", `{"type":"integer"}`, objB},
		{"result_string", objA, str},
		{"result_null", objA, `{"type":"null"}`},
		{"result_array", objA, `{"type":"array","items":{}}`},
		{"params_ref_to_string", `{"$ref":"common.json#/$defs/id"}`, objB},
		{"result_ref_to_string", objA, `{"$ref":"common.json#/$defs/id"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			loadFails(t, map[string]string{"ns.json": nsFile(entry(meta, c.params, c.result))}, "ns.echo")
		})
	}
}

func TestF02_M0_load_method_params_and_result_ref_to_object_ok(t *testing.T) {
	set := mustLoad(t, merge(baseSchema, map[string]string{
		"common.json": `{"$defs":{"id":{"type":"string"},"obj":` + objA + `},"messages":{"envelope":` + objA + `}}`,
		"ns.json":     nsFile(entry(meta, `{"$ref":"common.json#/$defs/obj"}`, `{"$ref":"common.json#/$defs/obj","description":"d"}`)),
	}))
	okDoc(t, set, "ns.echo.params", `{"a":"x"}`)
	okDoc(t, set, "ns.echo.result", `{"a":"x"}`)
	badDoc(t, set, "ns.echo.params", `{}`)
	badDoc(t, set, "ns.echo.result", `{"a":1}`)
}

// ---- 3. checkFixtures ----

var baseFixtures = map[string]string{
	"ns.echo.params.json":                    `{"a":"x"}`,
	"ns.echo.result.json":                    `{"b":1}`,
	"ns.changed.params.json":                 `{"a":"x"}`,
	"note.payload.json":                      `{"a":"x"}`,
	"envelope.payload.json":                  `{"a":"x"}`,
	"envelope.payload.second-case.json":      `{"a":"y"}`,
	"invalid/ns.echo.params.missing-a.json":  `{}`,
	"invalid/ns.echo.result.wrong-type.json": `{"b":"1"}`,
}

func runCheck(t *testing.T, schema, fixtures map[string]string) error {
	t.Helper()
	return CheckFixtures(dirOf(t, schema), dirOf(t, fixtures))
}

// checkFails checks that the base fixtures pass, then that base+over fails
// with an error that names every string in want.
func checkFails(t *testing.T, over map[string]string, want ...string) {
	t.Helper()
	if err := runCheck(t, baseSchema, baseFixtures); err != nil {
		t.Fatalf("the unmodified set must pass: %v", err)
	}
	err := runCheck(t, baseSchema, merge(baseFixtures, over))
	if err == nil {
		t.Fatalf("checkFixtures succeeded, want an error naming %v", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error does not name %q: %v", w, err)
		}
	}
}

func TestF02_M0_check_clean_set_passes(t *testing.T) {
	if err := runCheck(t, baseSchema, baseFixtures); err != nil {
		t.Fatal(err)
	}
}

func TestF02_M0_check_case_fixture_covers(t *testing.T) {
	over := map[string]string{"ns.echo.params.json": "", "ns.echo.params.only-case.json": `{"a":"z"}`}
	if err := runCheck(t, baseSchema, merge(baseFixtures, over)); err != nil {
		t.Fatal(err)
	}
}

// An invalid fixture never counts as coverage: each case keeps its invalid
// fixtures and removes only the valid ones.
func TestF02_M0_check_missing_coverage(t *testing.T) {
	for _, c := range []struct {
		name string
		over map[string]string
		want []string
	}{
		{"method_params", map[string]string{"ns.echo.params.json": ""}, []string{"ns.echo", "params"}},
		{"method_result", map[string]string{"ns.echo.result.json": ""}, []string{"ns.echo", "result"}},
		{"event_params", map[string]string{"ns.changed.params.json": ""}, []string{"ns.changed"}},
		{"kind_payload", map[string]string{"note.payload.json": ""}, []string{"note"}},
		{"message_payload", map[string]string{"envelope.payload.json": "", "envelope.payload.second-case.json": ""}, []string{"envelope"}},
	} {
		t.Run(c.name, func(t *testing.T) { checkFails(t, c.over, c.want...) })
	}
}

func TestF02_M0_check_invalid_fixture_that_passes(t *testing.T) {
	for _, name := range []string{
		"invalid/ns.echo.params.actually-valid.json",
		"invalid/envelope.payload.actually-valid.json",
		"invalid/note.payload.actually-valid.json",
		"invalid/ns.changed.params.actually-valid.json",
	} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			checkFails(t, map[string]string{name: `{"a":"x"}`}, filepath.Base(name))
		})
	}
	checkFails(t, map[string]string{"invalid/ns.echo.result.actually-valid.json": `{"b":2}`}, "ns.echo.result.actually-valid.json")
}

func TestF02_M0_check_valid_fixture_that_fails(t *testing.T) {
	for name, content := range map[string]string{
		"ns.echo.params.bad-type.json":         `{"a":1}`,
		"ns.echo.result.wrong-part.json":       `{"a":"x"}`,
		"envelope.payload.extra-member.json":   `{"a":"x","z":1}`,
		"note.payload.missing-required.json":   `{}`,
		"ns.changed.params.not-an-object.json": `[]`,
		"ns.echo.result.integer-fraction.json": `{"b":1.0}`,
		"ns.echo.result.integer-exponent.json": `{"b":1e0}`,
	} {
		t.Run(name, func(t *testing.T) {
			checkFails(t, map[string]string{name: content}, name)
		})
	}
}

func TestF02_M0_check_fixture_not_json(t *testing.T) {
	checkFails(t, map[string]string{"invalid/ns.echo.params.garbage.json": `{not json`}, "ns.echo.params.garbage.json")
	checkFails(t, map[string]string{"ns.echo.params.broken.json": `{"a":`}, "ns.echo.params.broken.json")
	checkFails(t, map[string]string{"invalid/ns.echo.params.empty-file.json": ` `}, "ns.echo.params.empty-file.json")
}

func TestF02_M0_check_bad_file_names(t *testing.T) {
	for name, content := range map[string]string{
		"ns.echo.json":                          `{"a":"x"}`,
		"echo.json":                             `{"a":"x"}`,
		"ns.echo.params.UPPER.json":             `{"a":"x"}`,
		"ns.echo.params.a.b.json":               `{"a":"x"}`,
		"ns.echo.params..json":                  `{"a":"x"}`,
		"ns.echo.params.with space.json":        `{"a":"x"}`,
		"ns.echo.params.under_score!.json":      `{"a":"x"}`,
		"invalid/ns.echo.params.json":           `{}`,
		"invalid/ns.echo.params.UPPER-inv.json": `{}`,
		"invalid/ns.echo.json":                  `{}`,
		"invalid/ns.echo.params.a.b-inv.json":   `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			checkFails(t, map[string]string{name: content}, filepath.Base(name))
		})
	}
}

// Good case names: letters, digits, underscore and hyphen; a case that merely
// contains a part word is not a part word.
func TestF02_M0_check_good_case_names(t *testing.T) {
	over := map[string]string{
		"ns.echo.params.with-hyphen_and_9.json":       `{"a":"x"}`,
		"ns.echo.params.empty-params.json":            `{"a":"x"}`,
		"ns.echo.result.params-like.json":             `{"b":2}`,
		"invalid/ns.echo.params.payload-missing.json": `{}`,
	}
	if err := runCheck(t, baseSchema, merge(baseFixtures, over)); err != nil {
		t.Fatal(err)
	}
}

func TestF02_M0_check_ellipsis(t *testing.T) {
	// the document is valid for its schema; only the U+2026 is wrong
	checkFails(t, map[string]string{"ns.echo.params.ellipsis.json": `{"a":"x…"}`}, "ns.echo.params.ellipsis.json")
	// an invalid fixture that already fails validation is still rejected for it
	checkFails(t, map[string]string{"invalid/ns.echo.params.ellipsis-inv.json": `{"a":1,"note":"…"}`}, "ns.echo.params.ellipsis-inv.json")
}

func TestF02_M0_check_unknown_target(t *testing.T) {
	for name, content := range map[string]string{
		"nope.params.json":               `{"a":"x"}`,
		"ns.echo.payload.json":           `{"a":"x"}`,
		"ns.changed.result.json":         `{"a":"x"}`,
		"note.params.json":               `{"a":"x"}`,
		"envelope.result.json":           `{"a":"x"}`,
		"invalid/nope.payload.x.json":    `{}`,
		"invalid/ns.echo.payload.x.json": `{}`,
		"invalid/note.result.x.json":     `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			checkFails(t, map[string]string{name: content}, filepath.Base(name))
		})
	}
}

func TestF02_M0_check_reports_every_problem(t *testing.T) {
	checkFails(t, map[string]string{
		"note.payload.json":                   "",
		"ns.changed.params.json":              "",
		"ns.echo.params.bad-type.json":        `{"a":1}`,
		"ns.echo.params.UPPER.json":           `{"a":"x"}`,
		"invalid/ns.echo.params.passes.json":  `{"a":"x"}`,
		"invalid/ns.echo.params.garbage.json": `{`,
		"nope.params.json":                    `{}`,
		"ns.echo.params.ellipsis.json":        `{"a":"…"}`,
	}, "note", "ns.changed", "ns.echo.params.bad-type.json", "ns.echo.params.UPPER.json",
		"ns.echo.params.passes.json", "ns.echo.params.garbage.json", "nope.params.json", "ns.echo.params.ellipsis.json")
}

func TestF02_M0_check_schema_errors_fail_the_check(t *testing.T) {
	if err := runCheck(t, baseSchema, baseFixtures); err != nil {
		t.Fatalf("the unmodified set must pass: %v", err)
	}
	bad := merge(baseSchema, map[string]string{"bad.json": `{"messages":{"bad":{"type":"string","format":"date"}}}`})
	err := runCheck(t, bad, baseFixtures)
	if err == nil || !strings.Contains(err.Error(), "format") {
		t.Fatalf("a schema error must fail the check and name the keyword, got %v", err)
	}
}

func TestF02_M0_check_missing_directories(t *testing.T) {
	sd := dirOf(t, baseSchema)
	fd := dirOf(t, baseFixtures)
	if err := CheckFixtures(sd, fd); err != nil {
		t.Fatalf("the unmodified set must pass: %v", err)
	}
	if err := CheckFixtures(sd, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing fixtures directory should fail")
	}
	if err := CheckFixtures(filepath.Join(t.TempDir(), "missing"), fd); err == nil {
		t.Error("a missing schema directory should fail")
	}
}

// ---- 4. the real tree ----

func TestF02_M0_real_fixtures_pass_check(t *testing.T) {
	if err := CheckFixtures("../../protocol/schema", "../../protocol/fixtures"); err != nil {
		t.Fatal(err)
	}
}

// The seven C3a messages exist, each in the file PROTOCOL.md section 7 assigns it.
// Other messages, methods, events and kinds may exist (C3b adds them).
func TestF02_M0_real_schema_defines_c3a_messages_in_their_files(t *testing.T) {
	if _, err := loadSchemas("../../protocol/schema"); err != nil {
		t.Fatalf("loadSchemas: %v", err)
	}
	for file, names := range map[string][]string{
		"common.json":    {"rpc.notification", "rpc.request", "rpc.response"},
		"handshake.json": {"handshake.accept", "handshake.init", "handshake.reject"},
		"channels.json":  {"open"},
	} {
		raw, err := os.ReadFile(filepath.Join("../../protocol/schema", file))
		if err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		have := jsonKeys(t, top["messages"])
		for _, n := range names {
			if !slices.Contains(have, n) {
				t.Errorf("%s does not define message %s (has %v)", file, n, have)
			}
		}
	}
}
