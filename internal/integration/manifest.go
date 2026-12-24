// Package integration reads, validates and loads integration manifests (SPEC 6.7).
// A manifest is data: this package never names a tool or an agent.
package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// FileName is the manifest file inside the folder <id>/ (SPEC 6.7).
const FileName = "integration.json"

const (
	maxManifestBytes = 1 << 20 // larger files are refused before they are decoded
	maxFindings      = 20      // findings kept per manifest; the rest are counted
	maxKeyRunes      = 64      // longest key shown in a field path
)

var (
	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

	errNotRegular = errors.New("not a regular file")
	utf8BOM       = []byte("\xef\xbb\xbf")
)

// Manifest is one decoded and validated integration manifest.
type Manifest struct {
	Schema   int
	ID       string
	Name     string
	Category string
	Adapter  string // adapter id of an agent manifest, kept as data; the registry checks it from M4
	Requires []string
	Detect   Detect
	Install  map[string][]string // OS (linux, darwin, windows) to install command
	Auth     Auth
	Env      map[string]string
	Actions  []Action
	// Alternatives are other tools that can stand in for the one of Detect, in order.
	Alternatives []Alternative
}

// Alternative is another tool for the same integration: how to find it and its status command.
type Alternative struct {
	Detect Detect
	Status Status
}

// Detect says how to find the tool; an empty Command means the manifest has no detect step.
type Detect struct {
	Command      []string
	VersionRegex string
	MinVersion   string
}

// Auth holds the sign-in description; every part is optional.
type Auth struct {
	Scope   []string // member, server
	Methods []Method
	Status  Status
	Logout  []string
}

// Method is one way to sign in: type pty has Command, type secret has Fields.
type Method struct {
	ID      string
	Type    string
	Command []string
	Fields  []Field
}

// Field is one value a secret method asks for; Secret defaults to true when omitted.
type Field struct {
	Key    string
	Label  string
	Secret bool
}

// Status is the command that tells whether the tool is signed in; an empty Command means none.
type Status struct {
	Command       []string
	OKExit        int
	IdentityRegex string
}

// Action is a command the apps offer for the integration.
type Action struct {
	ID      string
	Label   string
	Command string
	Params  []Param
}

// Param is one input of an action. Prefix is optional text put directly before the value, in
// the same argument.
type Param struct{ Key, Flag, Label, Prefix string }

// Error lists every finding of one manifest as "field: message". It never holds a field
// value, only the field path.
type Error struct {
	File     string // empty when the manifest did not come from a file
	Findings []string
}

func (e *Error) Error() string {
	s := strings.Join(e.Findings, "; ")
	if e.File != "" {
		return e.File + ": " + s
	}
	return s
}

// Parse strictly decodes one manifest: an unknown field, a wrong type, a bad enum value or
// a bound broken is an error that names the field path (auth.methods[1].type).
func Parse(data []byte) (*Manifest, error) {
	m, e := parse(data)
	if e != nil {
		return nil, e
	}
	return m, nil
}

// Validate reads the manifest file, parses it and checks that its id equals the name of
// the directory that holds it. Its errors name the file and the field.
func Validate(file string) error {
	if e := validate(file); e != nil {
		return e
	}
	return nil
}

func validate(file string) *Error {
	data, err := readFile(file)
	if err != nil {
		return &Error{File: file, Findings: []string{readReason(err)}}
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		abs = file
	}
	if _, e := parseNamed(data, filepath.Base(filepath.Dir(abs))); e != nil {
		e.File = file
		return e
	}
	return nil
}

// parseNamed parses data and checks that the manifest id equals dirName.
func parseNamed(data []byte, dirName string) (*Manifest, *Error) {
	m, e := parse(data)
	if e != nil {
		return nil, e
	}
	if m.ID != dirName {
		return nil, &Error{Findings: []string{"id: must equal the name of its directory, " + clean(dirName)}}
	}
	return m, nil
}

func parse(data []byte) (*Manifest, *Error) {
	fail := func(msg string) (*Manifest, *Error) { return nil, &Error{Findings: []string{msg}} }
	if len(data) > maxManifestBytes {
		return fail("manifest is larger than " + strconv.Itoa(maxManifestBytes>>20) + " MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, utf8BOM)))
	dec.UseNumber() // numbers stay text, so a huge one is a finding on its field, not a decode error
	var root, extra any
	if err := dec.Decode(&root); err != nil {
		// The decoder's own text can quote input, so only a position is reported.
		var se *json.SyntaxError
		switch {
		case errors.Is(err, io.EOF):
			return fail("manifest is empty")
		case errors.As(err, &se):
			return fail("invalid JSON at byte " + strconv.FormatInt(se.Offset, 10))
		}
		return fail("invalid JSON")
	}
	if err := dec.Decode(&extra); err != io.EOF {
		return fail("invalid JSON: data after the manifest")
	}
	var c checker
	m := c.manifest(root)
	if c.total > 0 {
		if c.total > maxFindings {
			c.findings = append(c.findings, fmt.Sprintf("and %d more", c.total-maxFindings))
		}
		return nil, &Error{Findings: c.findings}
	}
	return &m, nil
}

// readFile reads a manifest file without following a symlink and without reading more
// than the size limit plus one byte.
func readFile(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi2, err := f.Stat(); err != nil || !os.SameFile(fi, fi2) {
		return nil, errNotRegular
	}
	return io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
}

// readReason words a read failure without repeating the path.
func readReason(err error) string {
	var pe *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "file not found"
	case errors.Is(err, errNotRegular):
		return "not a regular file (links are not followed)"
	case errors.As(err, &pe):
		err = pe.Err
	}
	return "cannot read: " + err.Error()
}

// ---- the walker: a decoded generic value checked against the allowed fields ----

type checker struct {
	findings []string
	total    int
}

func (c *checker) fail(path, msg string) {
	c.total++
	if c.total > maxFindings {
		return
	}
	if path == "" {
		path = "manifest"
	}
	c.findings = append(c.findings, path+": "+msg)
}

// clean makes a key or name safe and short enough to show in a finding.
func clean(s string) string {
	r := []rune(s)
	long := len(r) > maxKeyRunes
	if long {
		r = r[:maxKeyRunes]
	}
	for i, ch := range r {
		if !unicode.IsPrint(ch) {
			r[i] = '?'
		}
	}
	if long {
		return string(r) + "..."
	}
	return string(r)
}

func join(path, key string) string {
	if path == "" {
		return clean(key)
	}
	return path + "." + clean(key)
}

func idx(path string, i int) string { return path + "[" + strconv.Itoa(i) + "]" }

// obj requires v to be an object holding only the allowed keys (exact, case-sensitive).
func (c *checker) obj(v any, path string, keys ...string) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		c.fail(path, "must be an object")
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(keys, k) {
			c.fail(join(path, k), "unknown field")
		}
	}
	return m
}

// str reads an optional or required string; it returns "" when the field is not valid.
func (c *checker) str(m map[string]any, path, k string, req bool) string {
	v, found := m[k]
	p := join(path, k)
	if !found {
		if req {
			c.fail(p, "required")
		}
		return ""
	}
	s, ok := v.(string)
	switch {
	case !ok:
		c.fail(p, "must be a string")
	case s == "" && req:
		c.fail(p, "must not be empty")
	case strings.IndexByte(s, 0) >= 0:
		c.fail(p, "must not contain a NUL character")
	default:
		return s
	}
	return ""
}

// list reads an optional or required list; ok is false when it is absent or not a list.
func (c *checker) list(m map[string]any, path, k string, req bool) (l []any, p string, ok bool) {
	p = join(path, k)
	v, found := m[k]
	if !found {
		if req {
			c.fail(p, "required")
		}
		return nil, p, false
	}
	if l, ok = v.([]any); !ok {
		c.fail(p, "must be a list")
	}
	return l, p, ok
}

// strs reads a list of strings; it returns nil when the field is not valid.
func (c *checker) strs(m map[string]any, path, k string, req bool) []string {
	l, p, ok := c.list(m, path, k, req)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(l))
	bad := false
	for i, e := range l {
		s, isStr := e.(string)
		if !isStr || strings.IndexByte(s, 0) >= 0 {
			c.fail(idx(p, i), "must be a string without a NUL character")
			bad = true
			continue
		}
		out = append(out, s)
	}
	if bad {
		return nil
	}
	return out
}

// cmd reads a command: a list of strings whose first element is the program.
func (c *checker) cmd(m map[string]any, path string, req bool) []string {
	out := c.strs(m, path, "command", req)
	p := join(path, "command")
	if _, found := m["command"]; found && out != nil {
		switch {
		case len(out) == 0:
			c.fail(p, "must not be empty")
		case out[0] == "":
			c.fail(idx(p, 0), "must not be empty")
		}
	}
	return out
}

func (c *checker) boolean(m map[string]any, path, k string, def bool) bool {
	v, found := m[k]
	if !found {
		return def
	}
	b, ok := v.(bool)
	if !ok {
		c.fail(join(path, k), "must be true or false")
	}
	return b
}

// regex checks that an optional string compiles. The compiler's own text quotes the
// pattern, so it is never reported.
func (c *checker) regex(m map[string]any, path, k string) string {
	s := c.str(m, path, k, false)
	if _, err := regexp.Compile(s); err != nil {
		c.fail(join(path, k), "must be a valid regular expression")
		return ""
	}
	return s
}

func (c *checker) manifest(v any) Manifest {
	var mf Manifest
	m := c.obj(v, "", "schema", "id", "name", "category", "adapter", "requires", "detect", "install", "auth", "env", "actions", "alternatives")
	if m == nil {
		return mf
	}
	if n, ok := m["schema"].(json.Number); ok && n.String() == "1" {
		mf.Schema = 1
	} else {
		c.fail("schema", "must be the number 1")
	}
	mf.ID = c.str(m, "", "id", true)
	if mf.ID != "" && !idRe.MatchString(mf.ID) {
		c.fail("id", "must be 1 to 64 characters of a-z, 0-9, - or _, starting with a letter or digit")
	}
	mf.Name = c.str(m, "", "name", true)
	mf.Category = c.str(m, "", "category", true)
	mf.Adapter = c.str(m, "", "adapter", mf.Category == "agent")
	if mf.Adapter != "" && !idRe.MatchString(mf.Adapter) {
		c.fail("adapter", "must be 1 to 64 characters of a-z, 0-9, - or _, starting with a letter or digit")
	}
	mf.Requires = c.strs(m, "", "requires", false)
	if v, ok := m["detect"]; ok {
		mf.Detect = c.detect(v, "detect")
	}
	if v, ok := m["install"]; ok {
		mf.Install = c.install(v)
	}
	if v, ok := m["auth"]; ok {
		mf.Auth = c.auth(v)
	}
	if v, ok := m["env"]; ok {
		mf.Env = c.env(v)
	}
	if l, p, ok := c.list(m, "", "actions", false); ok {
		for i, e := range l {
			mf.Actions = append(mf.Actions, c.action(e, idx(p, i)))
		}
	}
	if l, p, ok := c.list(m, "", "alternatives", false); ok {
		for i, e := range l {
			mf.Alternatives = append(mf.Alternatives, c.alternative(e, idx(p, i)))
		}
	}
	return mf
}

func (c *checker) alternative(v any, path string) (a Alternative) {
	m := c.obj(v, path, "detect", "status")
	if m == nil {
		return a
	}
	if d, ok := m["detect"]; ok {
		a.Detect = c.detect(d, join(path, "detect"))
	} else {
		c.fail(join(path, "detect"), "required")
	}
	if s, ok := m["status"]; ok {
		a.Status = c.status(s, join(path, "status"))
	} else {
		c.fail(join(path, "status"), "required")
	}
	return a
}

func (c *checker) detect(v any, path string) (d Detect) {
	m := c.obj(v, path, "command", "version_regex", "min_version")
	if m == nil {
		return d
	}
	d.Command = c.cmd(m, path, true)
	d.VersionRegex = c.regex(m, path, "version_regex")
	d.MinVersion = c.str(m, path, "min_version", false)
	return d
}

func (c *checker) status(v any, path string) (st Status) {
	m := c.obj(v, path, "command", "ok_exit", "identity_regex")
	if m == nil {
		return st
	}
	st.Command = c.cmd(m, path, true)
	st.IdentityRegex = c.regex(m, path, "identity_regex")
	st.OKExit = c.okExit(m, path)
	return st
}

func (c *checker) install(v any) map[string][]string {
	m := c.obj(v, "install", "linux", "darwin", "windows")
	out := map[string][]string{}
	for _, osName := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains([]string{"linux", "darwin", "windows"}, osName) {
			continue
		}
		p := "install." + osName
		if e := c.obj(m[osName], p, "command"); e != nil {
			out[osName] = c.cmd(e, p, true)
		}
	}
	return out
}

func (c *checker) auth(v any) (a Auth) {
	m := c.obj(v, "auth", "scope", "methods", "status", "logout")
	if m == nil {
		return a
	}
	a.Scope = c.strs(m, "auth", "scope", false)
	for i, s := range a.Scope {
		if s != "member" && s != "server" {
			c.fail(idx("auth.scope", i), "must be member or server")
		}
	}
	if l, p, ok := c.list(m, "auth", "methods", false); ok {
		for i, e := range l {
			a.Methods = append(a.Methods, c.method(e, idx(p, i)))
		}
	}
	if v, ok := m["status"]; ok {
		a.Status = c.status(v, "auth.status")
	}
	if v, ok := m["logout"]; ok {
		if s := c.obj(v, "auth.logout", "command"); s != nil {
			a.Logout = c.cmd(s, "auth.logout", true)
		}
	}
	return a
}

// okExit reads the ok_exit of a status at path, an integer 0 to 255 that defaults to 0.
func (c *checker) okExit(m map[string]any, path string) int {
	v, found := m["ok_exit"]
	if !found {
		return 0
	}
	if n, ok := v.(json.Number); ok {
		if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil && i >= 0 && i <= 255 {
			return int(i)
		}
	}
	c.fail(join(path, "ok_exit"), "must be an integer from 0 to 255")
	return 0
}

func (c *checker) method(v any, path string) (mt Method) {
	m := c.obj(v, path, "id", "type", "command", "fields")
	if m == nil {
		return mt
	}
	mt.ID = c.str(m, path, "id", true)
	mt.Type = c.str(m, path, "type", true)
	switch mt.Type {
	case "pty":
		mt.Command = c.cmd(m, path, true)
		if _, found := m["fields"]; found {
			c.fail(join(path, "fields"), "not allowed for a pty method")
		}
	case "secret":
		if _, found := m["command"]; found {
			c.fail(join(path, "command"), "not allowed for a secret method")
		}
		if l, p, ok := c.list(m, path, "fields", true); ok {
			if len(l) == 0 {
				c.fail(p, "must not be empty")
			}
			for i, e := range l {
				mt.Fields = append(mt.Fields, c.field(e, idx(p, i)))
			}
		}
	default:
		if _, found := m["type"]; found && mt.Type != "" {
			c.fail(join(path, "type"), "must be pty or secret")
		}
	}
	return mt
}

func (c *checker) field(v any, path string) (f Field) {
	m := c.obj(v, path, "key", "label", "secret")
	if m == nil {
		return f
	}
	f.Key = c.str(m, path, "key", true)
	if f.Key != "" && !envNameRe.MatchString(f.Key) {
		c.fail(join(path, "key"), "must be an environment variable name")
	}
	f.Label = c.str(m, path, "label", false)
	f.Secret = c.boolean(m, path, "secret", true)
	return f
}

func (c *checker) env(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		c.fail("env", "must be an object")
		return nil
	}
	out := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		p := join("env", k)
		s, isStr := m[k].(string)
		switch {
		case !envNameRe.MatchString(k):
			c.fail(p, "name must be an environment variable name")
		case !isStr:
			c.fail(p, "must be a string")
		case strings.IndexByte(s, 0) >= 0:
			c.fail(p, "must not contain a NUL character")
		default:
			out[k] = s
		}
	}
	return out
}

func (c *checker) action(v any, path string) (a Action) {
	m := c.obj(v, path, "id", "label", "command", "params")
	if m == nil {
		return a
	}
	a.ID = c.str(m, path, "id", true)
	a.Label = c.str(m, path, "label", false)
	a.Command = c.str(m, path, "command", true)
	if l, p, ok := c.list(m, path, "params", false); ok {
		for i, e := range l {
			a.Params = append(a.Params, c.param(e, idx(p, i)))
		}
	}
	return a
}

func (c *checker) param(v any, path string) (p Param) {
	m := c.obj(v, path, "key", "flag", "label", "prefix")
	if m == nil {
		return p
	}
	p.Key = c.str(m, path, "key", true)
	p.Flag = c.str(m, path, "flag", false)
	p.Label = c.str(m, path, "label", false)
	p.Prefix = c.str(m, path, "prefix", false)
	return p
}
