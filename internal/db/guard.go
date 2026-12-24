// The check of a statement's text before it is sent over a locked connection.
//
// It is the second of two locks, beside the read-only session, and it is not a parser. It
// reads past comments, strings, dollar quotes and quoted names, and it refuses whatever it
// cannot be sure of.

package db

import (
	"strings"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errNotARead = &rpc.Error{Code: -32000, DataCode: "failed_precondition",
	Message: "This connection is read-only, and this statement is not clearly a single read."}

type tokenKind int

const (
	tokenWord   tokenKind = iota // a bare word, in lower case
	tokenQuoted                  // the content of "..." or `...`, in lower case
	tokenString                  // the content of '...' or a dollar quote, in lower case
	tokenNumber
	tokenPunct
)

type token struct {
	kind    tokenKind
	text    string
	escaped bool // a PostgreSQL E'...' string
}

// The words a read may start with.
var readStarts = map[string]bool{
	"select": true, "with": true, "show": true, "explain": true,
	"describe": true, "table": true, "values": true,
}

// The words that make a statement other than SHOW more than a read, wherever they stand.
var writeWords = map[string]bool{
	"insert": true, "update": true, "delete": true, "merge": true, "into": true,
	"create": true, "drop": true, "alter": true, "truncate": true, "grant": true,
	"revoke": true, "call": true, "copy": true, "execute": true, "declare": true,
}

// Functions that reach files or other servers, act on the server or on other sessions, or
// run a statement given to them as text.
var deniedFunctions = map[string]bool{
	// PostgreSQL
	"pg_stat_file": true, "pg_terminate_backend": true, "pg_cancel_backend": true,
	"pg_reload_conf": true, "pg_rotate_logfile": true, "pg_switch_wal": true,
	"pg_promote": true, "pg_notify": true, "pg_start_backup": true, "pg_stop_backup": true,
	"pg_log_backend_memory_contexts": true, "pg_export_snapshot": true,
	"lo_import": true, "lo_export": true, "lo_create": true, "lo_creat": true,
	"lo_unlink": true, "lo_put": true, "lo_get": true, "lo_open": true, "lo_from_bytea": true,
	"lo_truncate": true, "lo_truncate64": true, "lowrite": true, "lo_write": true,
	"set_config": true, "setval": true, "nextval": true,
	"ts_stat": true, "ts_rewrite": true, "crosstab": true, "connectby": true, "xpath_table": true,
	// MySQL
	"load_file": true, "get_lock": true, "release_lock": true, "release_all_locks": true,
	"master_pos_wait": true, "source_pos_wait": true, "wait_for_executed_gtid_set": true,
	"wait_until_sql_thread_after_gtids": true, "sys_exec": true, "sys_eval": true,
}

var deniedPrefixes = []string{
	"dblink", "pg_read_", "pg_ls_", "pg_file_", "pg_create_", "pg_drop_", "pg_replication_",
	"pg_logical_", "pg_wal_replay_", "pg_backup_", "pg_advisory_", "pg_try_advisory_",
	"pg_stat_reset", "query_to_xml", "cursor_to_xml", "table_to_xml", "schema_to_xml",
	"database_to_xml", "keyring_", "group_replication_", "asynchronous_connection_failover_",
	"service_get_", "service_release_", "audit_",
}

// checkRead returns nil only when statement is clearly one statement that reads.
func checkRead(engine, statement string) error {
	if !utf8.ValidString(statement) || strings.IndexByte(statement, 0) >= 0 {
		return errNotARead
	}
	// Whether a backslash escapes in a MySQL string depends on the server's sql_mode, so
	// the text must pass when read either way. The PostgreSQL session sets its own.
	var readings []bool
	switch engine {
	case enginePostgres:
		readings = []bool{false}
	case engineMySQL:
		readings = []bool{false, true}
	default:
		return errNotARead
	}
	for _, backslash := range readings {
		tokens, ok := lex(statement, engine == engineMySQL, backslash)
		if !ok || !isRead(tokens) {
			return errNotARead
		}
	}
	return nil
}

func isRead(tokens []token) bool {
	if n := len(tokens); n > 0 && tokens[n-1].is(";") {
		tokens = tokens[:n-1]
	}
	first := 0
	for first < len(tokens) && tokens[first].is("(") {
		first++
	}
	if first == len(tokens) || tokens[first].kind != tokenWord || !readStarts[tokens[first].text] {
		return false
	}
	show := tokens[first].text == "show"
	for i, t := range tokens {
		if t.is(";") {
			return false // a second statement
		}
		// A continued E'...' string keeps its escapes, which this check does not follow.
		if t.escaped && i+1 < len(tokens) && tokens[i+1].kind == tokenString {
			return false
		}
		called := i+1 < len(tokens) && tokens[i+1].is("(")
		if called && (t.kind == tokenWord || t.kind == tokenQuoted || t.kind == tokenString) && denied(t.text) {
			return false
		}
		if t.kind != tokenWord {
			continue
		}
		switch {
		case t.text == "into":
			return false
		case show: // SHOW CREATE TABLE and SHOW GRANTS only read
		case writeWords[t.text], t.text == "replace" && !called:
			return false
		case t.text == "share" && i > 0: // FOR SHARE, FOR KEY SHARE, LOCK IN SHARE MODE
			if p := tokens[i-1]; p.kind == tokenWord && (p.text == "for" || p.text == "key" || p.text == "in") {
				return false
			}
		}
	}
	return true
}

func (t token) is(punct string) bool { return t.kind == tokenPunct && t.text == punct }

func denied(name string) bool {
	if deniedFunctions[name] {
		return true
	}
	for _, p := range deniedPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// lex splits statement into tokens, without its comments. It reports false for a text it
// cannot be sure to read the way the server does.
func lex(statement string, mysql, backslash bool) ([]token, bool) {
	var tokens []token
	s := statement
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case isSpace(c):
			i++
		case c < 0x20 || c == 0x7f || c == '\\':
			return nil, false
		case strings.HasPrefix(s[i:], "--") && (!mysql || i+2 == len(s) || s[i+2] <= ' '):
			i = lineEnd(s, i, mysql)
		case c == '#' && mysql:
			i = lineEnd(s, i, mysql)
		case strings.HasPrefix(s[i:], "/*"):
			// MySQL runs what is in /*! */ and /*M! */, and reads hints in /*+ */.
			if rest := s[i+2:]; mysql && (strings.HasPrefix(rest, "!") || strings.HasPrefix(rest, "+") || strings.HasPrefix(rest, "M!")) {
				return nil, false
			}
			end, ok := commentEnd(s, i, !mysql)
			if !ok {
				return nil, false
			}
			i = end
		case c == '\'' || c == '"' || (c == '`' && mysql):
			kind, escapes := tokenString, mysql && backslash
			if c != '\'' {
				kind = tokenQuoted
				escapes = escapes && c == '"'
			}
			content, end, ok := quoted(s, i, escapes)
			if !ok {
				return nil, false
			}
			tokens = append(tokens, token{kind: kind, text: lower(content)})
			i = end
		case c == '`':
			return nil, false
		case c == '$' && mysql:
			return nil, false // newer servers read $$...$$ as a string
		case c == '$':
			tag := dollarTag(s[i:])
			if tag == "" {
				tokens = append(tokens, token{kind: tokenPunct, text: "$"})
				i++
				continue
			}
			body := s[i+len(tag):]
			n := strings.Index(body, tag)
			if n < 0 {
				return nil, false
			}
			tokens = append(tokens, token{kind: tokenString, text: lower(body[:n])})
			i += 2*len(tag) + n
		case isDigit(c):
			end := numberEnd(s, i)
			// Older servers read "1into" as two words.
			if end < len(s) && (isIdentStart(s[end]) || s[end] == '$') {
				return nil, false
			}
			tokens = append(tokens, token{kind: tokenNumber, text: s[i:end]})
			i = end
		case isIdentStart(c):
			end := i + 1
			for end < len(s) && (isIdentStart(s[end]) || isDigit(s[end]) || s[end] == '$') {
				end++
			}
			word := lower(s[i:end])
			switch {
			case !mysql && word == "e" && end < len(s) && s[end] == '\'':
				content, after, ok := quoted(s, end, true)
				if !ok {
					return nil, false
				}
				tokens = append(tokens, token{kind: tokenString, text: lower(content), escaped: true})
				end = after
			case !mysql && word == "u" && (strings.HasPrefix(s[end:], "&'") || strings.HasPrefix(s[end:], `&"`)):
				return nil, false // Unicode escapes can spell any name
			default:
				tokens = append(tokens, token{kind: tokenWord, text: word})
			}
			i = end
		default:
			tokens = append(tokens, token{kind: tokenPunct, text: s[i : i+1]})
			i++
		}
	}
	return tokens, true
}

func isSpace(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdentStart(c byte) bool {
	return c >= 0x80 || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// lower folds ASCII letters only: no other letter turns into a keyword.
func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// lineEnd is where the line comment at i ends. PostgreSQL also ends it at a return.
func lineEnd(s string, i int, mysql bool) int {
	ends := "\r\n"
	if mysql {
		ends = "\n"
	}
	if n := strings.IndexAny(s[i:], ends); n >= 0 {
		return i + n
	}
	return len(s)
}

// commentEnd is the position after the block comment at i. PostgreSQL nests them.
func commentEnd(s string, i int, nests bool) (int, bool) {
	depth := 1
	for j := i + 2; j+1 < len(s); j++ {
		switch {
		case s[j] == '*' && s[j+1] == '/':
			depth--
			j++
			if depth == 0 {
				return j + 1, true
			}
		case nests && s[j] == '/' && s[j+1] == '*':
			depth++
			j++
		}
	}
	return 0, false
}

// quoted reads the quoted text at i. A doubled quote stands for one.
func quoted(s string, i int, backslash bool) (content string, end int, ok bool) {
	q := s[i]
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		switch {
		case backslash && s[j] == '\\' && j+1 < len(s):
			j++
		case s[j] == q && j+1 < len(s) && s[j+1] == q:
			j++
		case s[j] == q:
			return b.String(), j + 1, true
		}
		b.WriteByte(s[j])
	}
	return "", 0, false
}

// dollarTag returns the "$tag$" that s starts with, "" when it starts with none.
func dollarTag(s string) string {
	for j := 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == '$':
			return s[:j+1]
		case isIdentStart(c), j > 1 && isDigit(c):
		default:
			return ""
		}
	}
	return ""
}

// numberEnd is the position after the number at i.
func numberEnd(s string, i int) int {
	digits := func(j int, is func(byte) bool) int {
		for j < len(s) && (is(s[j]) || (s[j] == '_' && j+1 < len(s) && is(s[j+1]))) {
			j++
		}
		return j
	}
	if s[i] == '0' && i+2 < len(s) && strings.IndexByte("xXbBoO", s[i+1]) >= 0 {
		hex := func(c byte) bool { return isDigit(c) || (c|0x20 >= 'a' && c|0x20 <= 'f') }
		return digits(i+2, hex)
	}
	j := digits(i, isDigit)
	if j < len(s) && s[j] == '.' {
		j = digits(j+1, isDigit)
	}
	if j+1 < len(s) && (s[j] == 'e' || s[j] == 'E') {
		k := j + 1
		if s[k] == '+' || s[k] == '-' {
			k++
		}
		if k < len(s) && isDigit(s[k]) {
			j = digits(k, isDigit)
		}
	}
	return j
}
