package agentconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Findings is what Validate noticed in a file it accepts.
type Findings struct {
	Changed  []string // the names of changed keys that an audit entry records
	Warnings []string
}

const (
	byteOrderMark  = "\uFEFF"
	maxJSONDepth   = 512
	maxDescription = 1024
)

// Validate refuses a file that would break the agent. previous is the content the new one
// replaces, empty for a new file. It never changes the content. A refusal says where the
// mistake is and never quotes a value of the file.
func Validate(file ID, scope agent.Scope, previous, content string) (Findings, error) {
	if err := checkText(content); err != nil {
		return Findings{}, err
	}
	// A byte order mark, which some editors write, is not counted as a character.
	body := strings.TrimPrefix(content, byteOrderMark)
	switch file.Kind {
	case KindInstructions, KindRule:
		return Findings{}, nil
	case KindSkill, KindCommand, KindAgent:
		return Findings{}, checkFrontMatter(file.Name, body)
	case KindSettings, KindManaged:
		return checkSettings(strings.TrimPrefix(previous, byteOrderMark), body)
	case KindMCP:
		return Findings{}, checkMCP(scope, body)
	}
	return Findings{}, errInvalidID
}

func refusal(format string, args ...any) error {
	return &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: fmt.Sprintf(format, args...)}
}

// refusalAt refuses with the line and column of the byte at pos, both counted from 1, the
// column in characters.
func refusalAt(s string, pos int, what string) error {
	before := s[:pos]
	line := 1 + strings.Count(before, "\n")
	column := 1 + utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])
	return refusal("Line %d, column %d: %s", line, column, what)
}

// checkText refuses content that is not UTF-8 text without NUL.
func checkText(s string) error {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return refusalAt(s, i, "The file is not UTF-8 text.")
		}
		if r == 0 {
			return refusalAt(s, i, "The file must not contain a NUL character.")
		}
		i += size
	}
	return nil
}

// jsonScanner finds the first mistake of a JSON text. encoding/json reads the values; this
// only says where a text stops being strict JSON.
type jsonScanner struct {
	s     string
	pos   int
	depth int
}

// decodeObject reads s as exactly one JSON object.
func decodeObject(s string) (map[string]any, error) {
	sc := &jsonScanner{s: s}
	sc.space()
	start := sc.pos
	if err := sc.value(); err != nil {
		return nil, err
	}
	sc.space()
	if sc.pos < len(s) {
		return nil, sc.fail("Nothing may follow the end of the object.")
	}
	if s[start] != '{' {
		return nil, refusalAt(s, start, "The file must be one JSON object.")
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return nil, refusal("The file is not valid JSON.")
	}
	return m, nil
}

func (sc *jsonScanner) peek() byte {
	if sc.pos < len(sc.s) {
		return sc.s[sc.pos]
	}
	return 0
}

func (sc *jsonScanner) fail(what string) error {
	rest := sc.s[sc.pos:]
	switch {
	case rest == "":
		what = "The file ends too early."
	case strings.HasPrefix(rest, "//"), strings.HasPrefix(rest, "/*"):
		what = "Comments are not allowed."
	}
	return refusalAt(sc.s, sc.pos, what)
}

func (sc *jsonScanner) space() {
	for strings.IndexByte(" \t\r\n", sc.peek()) >= 0 && sc.pos < len(sc.s) {
		sc.pos++
	}
}

func (sc *jsonScanner) value() error {
	switch c := sc.peek(); {
	case c == '{':
		return sc.sequence('}', true)
	case c == '[':
		return sc.sequence(']', false)
	case c == '"':
		return sc.text()
	case c == 't':
		return sc.word("true")
	case c == 'f':
		return sc.word("false")
	case c == 'n':
		return sc.word("null")
	case c == '-' || isDigit(c):
		return sc.number()
	}
	return sc.fail("A value is expected here.")
}

// sequence reads an object or an array, from its opening bracket.
func (sc *jsonScanner) sequence(end byte, object bool) error {
	if sc.depth++; sc.depth > maxJSONDepth {
		return sc.fail("The file is nested too deeply.")
	}
	defer func() { sc.depth-- }()
	sc.pos++
	sc.space()
	if sc.peek() == end {
		sc.pos++
		return nil
	}
	for {
		if object {
			if sc.peek() != '"' {
				return sc.fail("A key in double quotes is expected here.")
			}
			if err := sc.text(); err != nil {
				return err
			}
			sc.space()
			if sc.peek() != ':' {
				return sc.fail("A colon is expected here.")
			}
			sc.pos++
			sc.space()
		}
		if err := sc.value(); err != nil {
			return err
		}
		sc.space()
		switch sc.peek() {
		case end:
			sc.pos++
			return nil
		case ',':
			sc.pos++
			sc.space()
			if sc.peek() == end {
				return sc.fail("A comma must not come before a closing bracket.")
			}
		default:
			return sc.fail(fmt.Sprintf("A comma or %q is expected here.", end))
		}
	}
}

// text reads a string, from its opening quote.
func (sc *jsonScanner) text() error {
	sc.pos++
	for sc.pos < len(sc.s) {
		switch c := sc.s[sc.pos]; {
		case c == '"':
			sc.pos++
			return nil
		case c < 0x20:
			return refusalAt(sc.s, sc.pos, "A string must not contain a line break, a tab or another control character.")
		case c == '\\':
			sc.pos++
			e := sc.peek()
			if e == 'u' {
				for range 4 {
					sc.pos++
					if !strings.ContainsRune("0123456789abcdefABCDEF", rune(sc.peek())) {
						return sc.fail("Four hexadecimal digits are expected after \\u.")
					}
				}
			} else if sc.pos >= len(sc.s) || !strings.ContainsRune(`"\/bfnrt`, rune(e)) {
				return sc.fail("This is not a valid escape in a string.")
			}
			sc.pos++
		default:
			sc.pos++
		}
	}
	return sc.fail("")
}

func (sc *jsonScanner) word(w string) error {
	for i := range len(w) {
		if sc.peek() != w[i] {
			return sc.fail("A value is expected here.")
		}
		sc.pos++
	}
	return nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func (sc *jsonScanner) digits() error {
	if !isDigit(sc.peek()) {
		return sc.fail("A digit is expected here.")
	}
	for isDigit(sc.peek()) {
		sc.pos++
	}
	return nil
}

func (sc *jsonScanner) number() error {
	if sc.peek() == '-' {
		sc.pos++
	}
	if sc.peek() == '0' {
		sc.pos++
	} else if err := sc.digits(); err != nil {
		return err
	}
	if sc.peek() == '.' {
		sc.pos++
		if err := sc.digits(); err != nil {
			return err
		}
	}
	if c := sc.peek(); c == 'e' || c == 'E' {
		sc.pos++
		if c := sc.peek(); c == '+' || c == '-' {
			sc.pos++
		}
		return sc.digits()
	}
	return nil
}

var permissionModes = []string{"default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions", "manual"}

// checkSettings type-checks only the keys below. Every other key is accepted with any
// value, because several have more than one documented type.
func checkSettings(previous, content string) (Findings, error) {
	var found Findings
	m, err := decodeObject(content)
	if err != nil {
		return Findings{}, err
	}
	if v, ok := m["permissions"]; ok {
		if found.Warnings, err = checkPermissions(v); err != nil {
			return Findings{}, err
		}
	}
	if v, ok := m["model"]; ok {
		if _, ok := v.(string); !ok {
			return Findings{}, refusal("model must be a string.")
		}
	}
	hooks, hasHooks := m["hooks"]
	if hasHooks {
		if _, ok := hooks.(map[string]any); !ok {
			return Findings{}, refusal("hooks must be an object.")
		}
	}
	if v, ok := m["env"]; ok && !isStringObject(v) {
		return Findings{}, refusal("env must be an object whose values are all strings.")
	}
	if hooksChanged(previous, hooks, hasHooks) {
		found.Changed = []string{"hooks"}
	}
	return found, nil
}

func hooksChanged(previous string, hooks any, hasHooks bool) bool {
	if strings.TrimSpace(previous) == "" {
		return hasHooks
	}
	old, err := decodeObject(previous)
	if err != nil {
		// What an unreadable file held is unknown, so record a change if either side
		// may have had hooks.
		return hasHooks || strings.Contains(previous, `"hooks"`)
	}
	was, had := old["hooks"]
	return had != hasHooks || !reflect.DeepEqual(was, hooks)
}

func isStringObject(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for _, e := range m {
		if _, ok := e.(string); !ok {
			return false
		}
	}
	return true
}

func checkPermissions(v any) (warnings []string, err error) {
	p, ok := v.(map[string]any)
	if !ok {
		return nil, refusal("permissions must be an object.")
	}
	for _, key := range []string{"allow", "ask", "deny"} {
		v, ok := p[key]
		if !ok {
			continue
		}
		list, ok := v.([]any)
		if !ok {
			return nil, refusal("permissions.%s must be a list of strings.", key)
		}
		for i, e := range list {
			rule, ok := e.(string)
			if !ok {
				return nil, refusal("permissions.%s must be a list of strings.", key)
			}
			everything, ok := readRule(rule)
			if !ok {
				return nil, refusal("permissions.%s entry %d must look like Tool or Tool(pattern).", key, i+1)
			}
			if everything && key == "allow" {
				warnings = append(warnings, fmt.Sprintf("permissions.allow entry %d allows every use of a tool without asking.", i+1))
			}
		}
	}
	if v, ok := p["defaultMode"]; ok {
		if mode, ok := v.(string); !ok || !slices.Contains(permissionModes, mode) {
			return nil, refusal("permissions.defaultMode must be one of: %s.", strings.Join(permissionModes, ", "))
		}
	}
	return warnings, nil
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_*.-]+$`)

// readRule reports whether rule has the form Tool or Tool(pattern), and whether it covers
// every use of the tool. Parentheses inside a pattern are literal.
func readRule(rule string) (everything, ok bool) {
	tool, rest, scoped := strings.Cut(rule, "(")
	if !toolName.MatchString(tool) {
		return false, false
	}
	if !scoped {
		return true, true
	}
	pattern, closed := strings.CutSuffix(rest, ")")
	if !closed || pattern == "" {
		return false, false
	}
	return pattern == "*" || pattern == ":*", true
}

func checkMCP(scope agent.Scope, content string) error {
	m, err := decodeObject(content)
	if err != nil {
		return err
	}
	if v, ok := m["mcpServers"]; ok {
		servers, ok := v.(map[string]any)
		if !ok {
			return refusal("mcpServers must be an object.")
		}
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			if err := checkServer("mcpServers."+name, servers[name]); err != nil {
				return err
			}
		}
	}
	if scope == agent.ScopeProject {
		if where := findSecret("", "", m); where != "" {
			return refusal("%s looks like a secret, and everyone with the project can read this file. "+
				"Put the value in an environment variable and write ${NAME} here instead.", where)
		}
	}
	return nil
}

func checkServer(at string, v any) error {
	s, ok := v.(map[string]any)
	if !ok {
		return refusal("%s must be an object.", at)
	}
	kind := ""
	if t, ok := s["type"]; ok {
		if kind, ok = t.(string); !ok {
			return refusal("%s.type must be a string.", at)
		}
	}
	switch kind {
	case "", "stdio":
		if command, ok := s["command"].(string); !ok || strings.TrimSpace(command) == "" {
			return refusal(`%s needs a command. A server with an address needs "type": "http".`, at)
		}
	case "http", "streamable-http", "sse", "ws":
		if url, ok := s["url"].(string); !ok || !isHTTPSAddress(url) {
			return refusal("%s.url must be an https address.", at)
		}
	default:
		return refusal("%s.type must be stdio, http, streamable-http, sse or ws.", at)
	}
	if args, ok := s["args"]; ok {
		list, isList := args.([]any)
		if !isList || slices.ContainsFunc(list, func(e any) bool { _, ok := e.(string); return !ok }) {
			return refusal("%s.args must be a list of strings.", at)
		}
	}
	for _, key := range []string{"env", "headers"} {
		if v, ok := s[key]; ok && !isStringObject(v) {
			return refusal("%s.%s must be an object whose values are all strings.", at, key)
		}
	}
	return nil
}

// isHTTPSAddress reports whether u is an https address. An address that starts with a
// variable without a default is only known when the server starts, so it is accepted.
func isHTTPSAddress(u string) bool {
	if strings.HasPrefix(u, "${") {
		ref, rest, closed := strings.Cut(u[2:], "}")
		if !closed {
			return false
		}
		_, fallback, has := strings.Cut(ref, ":-")
		if !has {
			return true
		}
		u = fallback + rest
	}
	const scheme = "https://"
	return len(u) > len(scheme) && strings.EqualFold(u[:len(scheme)], scheme) && u[len(scheme)] != '/'
}

var (
	secretName = regexp.MustCompile(`(?i)(token|secret|password|passwd|pwd|credentials?|authorization|` +
		`api[_-]?key|access[_-]?key|private[_-]?key|secret[_-]?key|cookie|[_-](key|pass|auth))$|^(key|pass|auth)$`)
	secretShape = regexp.MustCompile(`(^|[^A-Za-z0-9])(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|` +
		`glpat-[A-Za-z0-9_-]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[A-Za-z0-9_-]{35}|` +
		`sk-[A-Za-z0-9_-]{20,}|[sr]k_live_[A-Za-z0-9]{16,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|` +
		`(?i:bearer\s+)[A-Za-z0-9._~+/=-]{8,})|-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	variableRef = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*(:-)?\}`)
	authScheme  = regexp.MustCompile(`(?i)^(bearer|basic|token|apikey)(\s+|$)`)
	plainValue  = regexp.MustCompile(`(?i)^(true|false|[0-9]+)$`)
)

// isLiteral reports whether v, the value of a secret field, holds more than references to
// environment variables.
func isLiteral(v string) bool {
	v = authScheme.ReplaceAllString(strings.TrimSpace(v), "")
	v = strings.TrimSpace(variableRef.ReplaceAllString(v, ""))
	return v != "" && !plainValue.MatchString(v)
}

// findSecret returns where the first field that looks like a secret is, or "". name is the
// key that holds v. It returns names of fields, never their values.
func findSecret(at, name string, v any) string {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			inner := k
			if at != "" {
				inner = at + "." + k
			}
			if where := findSecret(inner, k, v[k]); where != "" {
				return where
			}
		}
	case []any:
		previous := ""
		for i, e := range v {
			here := fmt.Sprintf("%s entry %d", at, i+1)
			s, ok := e.(string)
			if !ok {
				if where := findSecret(here, "", e); where != "" {
					return where
				}
			} else if secretArgument(previous, s) {
				return here
			}
			previous = s
		}
	case string:
		if secretShape.MatchString(v) || secretName.MatchString(name) && isLiteral(v) || name == "url" && secretInAddress(v) {
			return at
		}
		if name == "command" {
			previous := ""
			for _, word := range strings.Fields(v) {
				if secretArgument(previous, word) {
					return at
				}
				previous = word
			}
		}
	}
	return ""
}

// secretArgument reports whether the command argument s, which follows previous, carries a
// secret: --token=x, KEY=x, "Authorization: x", --token x or an address with one.
func secretArgument(previous, s string) bool {
	if secretShape.MatchString(s) || secretInAddress(s) {
		return true
	}
	if i := strings.IndexAny(s, "=:"); i > 0 && secretName.MatchString(strings.TrimLeft(s[:i], "-")) {
		return isSecretOperand(s[i+1:])
	}
	return strings.HasPrefix(previous, "-") && !strings.HasPrefix(s, "-") &&
		secretName.MatchString(strings.TrimLeft(previous, "-")) && isSecretOperand(s)
}

// isSecretOperand is isLiteral for a command line, where a path names a file.
func isSecretOperand(v string) bool {
	for _, prefix := range []string{"/", "./", "../", "~"} {
		if strings.HasPrefix(v, prefix) {
			return false
		}
	}
	return isLiteral(v)
}

// secretInAddress looks for a sign-in in front of the host and for secret query values. It
// reads the text itself, because an address with variables does not always parse.
func secretInAddress(s string) bool {
	_, query, _ := strings.Cut(s, "?")
	query, _, _ = strings.Cut(query, "#")
	for _, pair := range strings.Split(query, "&") {
		if k, v, has := strings.Cut(pair, "="); has && secretName.MatchString(k) && isLiteral(v) {
			return true
		}
	}
	_, rest, ok := strings.Cut(s, "://")
	if !ok {
		return false
	}
	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		user := authority[:i]
		// Variables with a default hold a colon, so take them out before splitting.
		user = variableRef.ReplaceAllString(user, "")
		if _, password, has := strings.Cut(user, ":"); has {
			user = password
		}
		return isLiteral(user)
	}
	return false
}

var frontMatterKey = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// checkFrontMatter reads the "key: value" lines between the two "---" lines at the top. A
// value may go on over indented lines, and a list may follow a key that has no value.
func checkFrontMatter(name, content string) error {
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	if lines[0] != "---" {
		return refusal("Line 1: the file must start with a --- line, followed by name and description.")
	}
	type field struct {
		line  int
		first string
		more  []string
	}
	fields := map[string]*field{}
	var last *field
	closed := false
	for i := 1; i < len(lines); i++ {
		line, number := lines[i], i+1
		if line == "---" {
			closed = true
			break
		}
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
		case trimmed != line || strings.HasPrefix(line, "- "):
			if last == nil || trimmed == line && last.first != "" {
				return refusal("Line %d: a \"key: value\" line is expected here.", number)
			}
			last.more = append(last.more, trimmed)
		default:
			key, value, ok := strings.Cut(line, ":")
			if !ok || !frontMatterKey.MatchString(key) || value != "" && value[0] != ' ' && value[0] != '\t' {
				return refusal("Line %d: a \"key: value\" line is expected here.", number)
			}
			if fields[key] != nil {
				return refusal("Line %d: this key is already set above.", number)
			}
			last = &field{line: number, first: strings.TrimSpace(value)}
			fields[key] = last
		}
	}
	if !closed {
		return refusal("Line %d: the closing --- line is missing.", len(lines))
	}

	read := func(key string) (string, int, error) {
		f := fields[key]
		if f == nil {
			return "", 1, nil
		}
		first := f.first
		if strings.HasPrefix(first, "|") || strings.HasPrefix(first, ">") {
			first = ""
		}
		value := strings.TrimSpace(strings.Join(append([]string{first}, f.more...), " "))
		if value == "" || value[0] != '"' && value[0] != '\'' {
			return value, f.line, nil
		}
		quote := value[:1]
		if len(value) < 2 || !strings.HasSuffix(value, quote) {
			return "", f.line, refusal("Line %d: the closing quote is missing.", f.line)
		}
		value = value[1 : len(value)-1]
		if quote == "'" {
			return strings.ReplaceAll(value, "''", "'"), f.line, nil
		}
		return strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(value), f.line, nil
	}

	got, line, err := read("name")
	if err != nil {
		return err
	}
	if got != name {
		return refusal("Line %d: name must be %q, the same as the file is called.", line, name)
	}
	description, line, err := read("description")
	if err != nil {
		return err
	}
	if n := utf8.RuneCountInString(description); n < 1 || n > maxDescription {
		return refusal("Line %d: description must have 1 to 1,024 characters.", line)
	}
	return nil
}
