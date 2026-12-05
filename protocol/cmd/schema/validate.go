package main

// A stdlib-only validator for the JSON Schema keyword subset of PROTOCOL.md
// section 7, and the fixture check built on it.
//
// ponytail: duplicate member names in a document are not detected (the last
// one wins), and patterns are only checked to be valid RE2, not to read the
// same in ECMA-262. Add both checks if a fixture or schema ever needs them.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// node is one compiled schema.
type node struct {
	file, loc string // where it is defined, for messages
	ref       string // the $ref text, if any
	target    *node  // the resolved $ref

	types    []string
	props    map[string]*node
	required []string
	addl     *node // additionalProperties as a schema
	noExtra  bool  // additionalProperties: false
	items    *node
	enum     []any
	hasEnum  bool
	cnst     any
	hasConst bool
	pattern  *regexp.Regexp
	oneOf    []*node

	minLen, maxLen, minItems, maxItems *int
	min, max                           *big.Rat
}

// schemaSet is every schema file of a directory, by validation target:
// "<method>.params", "<method>.result", "<event>.params", "<kind>.payload"
// and "<message>.payload".
type schemaSet struct {
	targets map[string]*node
}

var (
	typeNames = map[string]bool{"object": true, "array": true, "string": true, "integer": true, "number": true, "boolean": true, "null": true}
	intRe     = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	esc       = strings.NewReplacer("~", "~0", "/", "~1").Replace

	// maxSafeInt is the largest integer JSON may carry (PROTOCOL.md section 1).
	maxSafeInt = big.NewInt(9007199254740991)

	methodMeta = map[string][]string{
		"x-min-role": {"pairing", "viewer", "member", "admin", "owner"},
		"x-proof":    {"always", "never", "when_protected"},
		"x-scope":    {"server", "project", "session"},
	}
)

// parse decodes exactly one JSON value, keeping numbers as their text.
func parse(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON value")
	}
	return v, nil
}

func ratOf(v any) *big.Rat {
	s, ok := v.(json.Number)
	if !ok {
		return nil
	}
	r, _ := new(big.Rat).SetString(string(s))
	return r
}

// ---- loading ----

type loader struct {
	reg     map[string]*node  // "file#/pointer" -> schema
	refs    []*node           // every node with a $ref
	names   map[string]string // method, event, kind and message names -> where defined
	targets map[string]*node
	objects map[string]*node // method params and result schemas, which must be objects
	errs    []error
}

func (l *loader) errf(file, loc, format string, a ...any) {
	l.errs = append(l.errs, fmt.Errorf("%s#%s: %s", file, loc, fmt.Sprintf(format, a...)))
}

// loadSchemas reads and checks every *.json file of dir, reporting every problem.
func loadSchemas(dir string) (*schemaSet, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	l := &loader{reg: map[string]*node{}, names: map[string]string{}, targets: map[string]*node{}, objects: map[string]*node{}}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		v, err := parse(b)
		if err != nil {
			l.errs = append(l.errs, fmt.Errorf("%s: %w", e.Name(), err))
			continue
		}
		top, ok := v.(map[string]any)
		if !ok {
			l.errs = append(l.errs, fmt.Errorf("%s: the file must be a JSON object", e.Name()))
			continue
		}
		l.file(e.Name(), top)
	}
	l.resolve()
	l.checkObjects()
	if len(l.errs) > 0 {
		return nil, errors.Join(l.errs...)
	}
	return &schemaSet{targets: l.targets}, nil
}

func (l *loader) file(file string, top map[string]any) {
	for _, sec := range slices.Sorted(maps.Keys(top)) {
		switch sec {
		case "$defs", "methods", "events", "kinds", "messages":
		default:
			l.errf(file, "", "unknown member %q", sec)
			continue
		}
		body, ok := top[sec].(map[string]any)
		if !ok {
			l.errf(file, "/"+sec, "must be an object")
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(body)) {
			loc := "/" + sec + "/" + esc(name)
			if sec != "$defs" {
				l.define(file, loc, name)
			}
			switch sec {
			case "$defs":
				l.schema(file, loc, body[name])
			case "methods":
				l.method(file, name, body[name])
			case "events":
				l.targets[name+".params"] = l.schema(file, loc, body[name])
			default:
				l.targets[name+".payload"] = l.schema(file, loc, body[name])
			}
		}
	}
}

func (l *loader) define(file, loc, name string) {
	if prev, dup := l.names[name]; dup {
		l.errf(file, loc, "name %q is already defined at %s", name, prev)
		return
	}
	l.names[name] = file + "#" + loc
}

func (l *loader) method(file, name string, raw any) {
	loc := "/methods/" + esc(name)
	m, ok := raw.(map[string]any)
	if !ok {
		l.errf(file, loc, "a method entry must be an object")
		return
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if allowed, isMeta := methodMeta[k]; isMeta {
			if s, ok := m[k].(string); !ok || !slices.Contains(allowed, s) {
				l.errf(file, loc, "%q must be one of %s", k, strings.Join(allowed, ", "))
			}
			continue
		}
		switch k {
		case "description":
			if _, ok := m[k].(string); !ok {
				l.errf(file, loc, "%q must be a string", k)
			}
		case "params", "result":
			n := l.schema(file, loc+"/"+k, m[k])
			l.targets[name+"."+k] = n
			l.objects[name+"."+k] = n
		default:
			l.errf(file, loc, "unknown member %q in a method entry", k)
		}
	}
	for _, k := range []string{"x-min-role", "x-proof", "x-scope", "params", "result"} {
		if _, has := m[k]; !has {
			l.errf(file, loc, "missing %q", k)
		}
	}
}

// schema compiles one schema and registers it under its pointer.
func (l *loader) schema(file, loc string, raw any) *node {
	n := &node{file: file, loc: loc}
	l.reg[file+"#"+loc] = n
	m, ok := raw.(map[string]any)
	if !ok {
		l.errf(file, loc, "a schema must be an object")
		return n
	}
	bad := func(k, want string) { l.errf(file, loc, "%q must be %s", k, want) }
	list := func(k string, v any) []any {
		a, ok := v.([]any)
		if !ok || len(a) == 0 {
			bad(k, "a non-empty array")
		}
		return a
	}
	count := func(k string, v any) *int {
		if s, ok := v.(json.Number); ok {
			if c, err := strconv.Atoi(string(s)); err == nil && c >= 0 {
				return &c
			}
		}
		bad(k, "a non-negative integer")
		return nil
	}
	keys := slices.Sorted(maps.Keys(m))
	for _, k := range keys {
		v := m[k]
		switch k {
		case "description":
			if _, ok := v.(string); !ok {
				bad(k, "a string")
			}
		case "$ref":
			if s, ok := v.(string); ok {
				n.ref = s
				l.refs = append(l.refs, n)
			} else {
				bad(k, "a string")
			}
		case "type":
			a, isList := v.([]any)
			if !isList {
				a = []any{v}
			}
			if len(a) == 0 {
				bad(k, "a type name or a non-empty array of type names")
			}
			for _, e := range a {
				s, ok := e.(string)
				switch {
				case !ok:
					bad(k, "a type name or an array of type names")
				case !typeNames[s]:
					l.errf(file, loc, "unknown type %q", s)
				default:
					n.types = append(n.types, s)
				}
			}
		case "$defs":
			dm, ok := v.(map[string]any)
			if !ok {
				bad(k, "an object")
				break
			}
			for _, d := range slices.Sorted(maps.Keys(dm)) {
				l.schema(file, loc+"/$defs/"+esc(d), dm[d])
			}
		case "properties":
			pm, ok := v.(map[string]any)
			if !ok {
				bad(k, "an object")
				break
			}
			n.props = map[string]*node{}
			for _, p := range slices.Sorted(maps.Keys(pm)) {
				n.props[p] = l.schema(file, loc+"/properties/"+esc(p), pm[p])
			}
		case "required":
			for _, e := range list(k, v) {
				if s, ok := e.(string); ok {
					n.required = append(n.required, s)
				} else {
					bad(k, "an array of strings")
				}
			}
		case "additionalProperties":
			if b, ok := v.(bool); ok {
				n.noExtra = !b
			} else {
				n.addl = l.schema(file, loc+"/additionalProperties", v)
			}
		case "items":
			n.items = l.schema(file, loc+"/items", v)
		case "enum":
			n.enum, n.hasEnum = list(k, v), true
		case "const":
			n.cnst, n.hasConst = v, true
		case "pattern":
			s, ok := v.(string)
			if !ok {
				bad(k, "a string")
				break
			}
			re, err := regexp.Compile(s)
			if err != nil {
				l.errf(file, loc, "pattern %q: %v", s, err)
			}
			n.pattern = re
		case "minLength":
			n.minLen = count(k, v)
		case "maxLength":
			n.maxLen = count(k, v)
		case "minItems":
			n.minItems = count(k, v)
		case "maxItems":
			n.maxItems = count(k, v)
		case "minimum":
			if n.min = ratOf(v); n.min == nil {
				bad(k, "a number")
			}
		case "maximum":
			if n.max = ratOf(v); n.max == nil {
				bad(k, "a number")
			}
		case "oneOf":
			for i, e := range list(k, v) {
				n.oneOf = append(n.oneOf, l.schema(file, loc+"/oneOf/"+strconv.Itoa(i), e))
			}
		default:
			l.errf(file, loc, "keyword %q is not allowed here", k)
		}
	}
	if _, has := m["$ref"]; has {
		for _, k := range keys {
			if k != "$ref" && k != "description" {
				l.errf(file, loc, "\"$ref\" cannot be combined with %q", k)
			}
		}
	}
	_, hasAddl := m["additionalProperties"]
	_, hasProps := m["properties"]
	if (slices.Contains(n.types, "object") || hasProps) && !hasAddl {
		l.errf(file, loc, "an object schema must state \"additionalProperties\"")
	}
	return n
}

// resolve links every $ref to the schema it points at.
func (l *loader) resolve() {
	for _, n := range l.refs {
		key := n.ref
		if strings.HasPrefix(key, "#") {
			key = n.file + key
		}
		t, ok := l.reg[key]
		if !ok {
			l.errf(n.file, n.loc, "cannot resolve $ref %q", n.ref)
			continue
		}
		n.target = t
	}
	for _, n := range l.refs {
		t := n
		for hops := 0; t.target != nil; hops++ {
			if hops > len(l.refs) {
				l.errf(n.file, n.loc, "$ref %q leads back to itself", n.ref)
				break
			}
			t = t.target
		}
	}
}

// checkObjects reports every method params or result that, after following
// its $refs, is not a schema of type object.
func (l *loader) checkObjects() {
	for _, name := range slices.Sorted(maps.Keys(l.objects)) {
		n := l.objects[name]
		for hops := 0; n.ref != "" && n.target != nil && hops <= len(l.refs); hops++ {
			n = n.target
		}
		if n.ref == "" && !slices.Equal(n.types, []string{"object"}) {
			l.errf(l.objects[name].file, l.objects[name].loc, "%s must be a schema of type object", name)
		}
	}
}

// ---- validating ----

// validate checks one JSON document against the schema named by target.
func (s *schemaSet) validate(target string, doc []byte) error {
	n, ok := s.targets[target]
	if !ok {
		return fmt.Errorf("unknown target %q", target)
	}
	v, err := parse(doc)
	if err != nil {
		return err
	}
	return n.check(v, "")
}

func isType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		s, ok := v.(json.Number)
		if !ok || !intRe.MatchString(string(s)) {
			return false
		}
		i, _ := new(big.Int).SetString(string(s), 10)
		return i.CmpAbs(maxSafeInt) <= 0
	}
	return false
}

// equal is JSON equality: numbers by value, everything else structurally.
func equal(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		rx, ry := ratOf(a), ratOf(b)
		return rx != nil && ry != nil && rx.Cmp(ry) == 0
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			if yv, has := y[k]; !has || !equal(xv, yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equal(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

// check returns the first way v fails the schema; at is the JSON pointer of v.
func (n *node) check(v any, at string) error {
	if n.target != nil {
		return n.target.check(v, at)
	}
	fail := func(format string, a ...any) error {
		return fmt.Errorf("#%s: %s", at, fmt.Sprintf(format, a...))
	}
	if len(n.types) > 0 && !slices.ContainsFunc(n.types, func(t string) bool { return isType(v, t) }) {
		return fail("want type %s", strings.Join(n.types, " or "))
	}
	if n.hasEnum && !slices.ContainsFunc(n.enum, func(e any) bool { return equal(e, v) }) {
		return fail("not one of the enum values")
	}
	if n.hasConst && !equal(n.cnst, v) {
		return fail("not the const value")
	}
	switch x := v.(type) {
	case string:
		if n.pattern != nil && !n.pattern.MatchString(x) {
			return fail("does not match pattern %s", n.pattern)
		}
		c := utf8.RuneCountInString(x)
		if n.minLen != nil && c < *n.minLen {
			return fail("shorter than %d characters", *n.minLen)
		}
		if n.maxLen != nil && c > *n.maxLen {
			return fail("longer than %d characters", *n.maxLen)
		}
	case json.Number:
		if n.min != nil || n.max != nil {
			r := ratOf(x)
			if r == nil {
				return fail("number out of range")
			}
			if n.min != nil && r.Cmp(n.min) < 0 {
				return fail("below the minimum %s", n.min.RatString())
			}
			if n.max != nil && r.Cmp(n.max) > 0 {
				return fail("above the maximum %s", n.max.RatString())
			}
		}
	case []any:
		if n.minItems != nil && len(x) < *n.minItems {
			return fail("fewer than %d items", *n.minItems)
		}
		if n.maxItems != nil && len(x) > *n.maxItems {
			return fail("more than %d items", *n.maxItems)
		}
		if n.items != nil {
			for i, e := range x {
				if err := n.items.check(e, at+"/"+strconv.Itoa(i)); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		for _, r := range n.required {
			if _, has := x[r]; !has {
				return fail("missing member %q", r)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(x)) {
			sub := n.props[k]
			if sub == nil {
				if n.noExtra {
					return fail("unexpected member %q", k)
				}
				sub = n.addl
			}
			if sub != nil {
				if err := sub.check(x[k], at+"/"+esc(k)); err != nil {
					return err
				}
			}
		}
	}
	if len(n.oneOf) > 0 {
		matches := 0
		var why []string
		for _, b := range n.oneOf {
			if err := b.check(v, at); err != nil {
				why = append(why, err.Error())
			} else {
				matches++
			}
		}
		if matches != 1 {
			return fail("matches %d of %d oneOf branches, want exactly 1 (%s)", matches, len(n.oneOf), strings.Join(why, "; "))
		}
	}
	return nil
}

// ---- fixtures ----

var (
	partWords = map[string]bool{"params": true, "result": true, "payload": true}
	caseRe    = regexp.MustCompile(`^[a-z0-9_-]+$`)
)

// fixtureTarget maps a fixture file name to its validation target.
func fixtureTarget(file string, invalid bool) (string, error) {
	segs := strings.Split(strings.TrimSuffix(file, ".json"), ".")
	part := -1
	for i, s := range segs {
		if partWords[s] {
			part = i
		}
	}
	if part < 1 {
		return "", errors.New("name must be <name>.<part>[.<case>].json with part params, result or payload")
	}
	rest := segs[part+1:]
	switch {
	case len(rest) > 1 || (len(rest) == 1 && !caseRe.MatchString(rest[0])):
		return "", errors.New("the case must match ^[a-z0-9_-]+$")
	case invalid && len(rest) == 0:
		return "", errors.New("an invalid fixture needs a case")
	}
	return strings.Join(segs[:part+1], "."), nil
}

// checkFixtures checks every fixture of fixturesDir (and fixturesDir/invalid)
// against the schemas of schemaDir and reports every problem.
func checkFixtures(schemaDir, fixturesDir string) error {
	set, err := loadSchemas(schemaDir)
	if err != nil {
		return err
	}
	var errs []error
	covered := map[string]bool{}
	for _, invalid := range []bool{false, true} {
		dir := fixturesDir
		if invalid {
			dir = filepath.Join(fixturesDir, "invalid")
		}
		ents, err := os.ReadDir(dir)
		if invalid && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			label := e.Name()
			if invalid {
				label = "invalid/" + label
			}
			problem := func(format string, a ...any) {
				errs = append(errs, fmt.Errorf("%s: %s", label, fmt.Sprintf(format, a...)))
			}
			target, err := fixtureTarget(e.Name(), invalid)
			if err != nil {
				problem("%v", err)
				continue
			}
			schema, ok := set.targets[target]
			if !ok {
				problem("no schema for %s", target)
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return err
			}
			if bytes.Contains(b, []byte("…")) {
				problem("contains an ellipsis (U+2026); fixtures are concrete")
				continue
			}
			v, err := parse(b)
			if err != nil {
				problem("not valid JSON: %v", err)
				continue
			}
			verr := schema.check(v, "")
			switch {
			case invalid && verr == nil:
				problem("invalid fixture validates against %s", target)
			case !invalid && verr != nil:
				problem("%v", verr)
			case !invalid:
				covered[target] = true
			}
		}
	}
	for _, t := range slices.Sorted(maps.Keys(set.targets)) {
		if !covered[t] {
			errs = append(errs, fmt.Errorf("no valid fixture for %s", t))
		}
	}
	return errors.Join(errs...)
}
