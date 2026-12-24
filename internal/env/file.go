package env

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/rpc"
)

// The dialect is the one of the Node package dotenv, where readers of env files differ:
// a "#" ends an unquoted value with or without a space before it, only \n and \r are
// expanded and only between double quotes, and a quote with a backslash before it does not
// end a value when a later one can.

const (
	maxFileBytes = 1 << 20
	maxEntries   = 2000
	byteOrder    = "\ufeff"
	quotes       = "\"'`"
)

var (
	errTooLarge    = fileError("invalid_argument", "The env file is larger than 1 MiB.")
	errTooMany     = fileError("invalid_argument", "The env file has more than 2,000 entries.")
	errNotText     = fileError("invalid_argument", "The env file is not UTF-8 text.")
	errBadKey      = fileError("invalid_argument", "This is not a valid key name.")
	errBadValue    = fileError("invalid_argument", "The value is not UTF-8 text.")
	errCannotWrite = fileError("invalid_argument", "This value cannot be written to the env file so that it reads back the same.")
	errNoKey       = fileError("not_found", "The env file has no such key.")
	errCannotUnset = fileError("failed_precondition", "This key cannot be removed without changing how other lines are read.")
)

func fileError(code, message string) error {
	return &rpc.Error{Code: -32000, DataCode: code, Message: message}
}

type segmentKind int

const (
	blankSegment segmentKind = iota
	commentSegment
	entrySegment
	unknownSegment
)

// segment is one part of a file: a line, or the lines of an entry with a long value.
type segment struct {
	kind segmentKind
	raw  string // with its line end

	// Only of an entry.
	key, value           string
	valueStart, valueEnd int  // the part of raw that holds the value, quotes included
	quote                byte // the quote around the value, 0 for none
}

// Document is one env file as it is on disk: its parts in order, so that a change of one
// value leaves every other byte as it was.
type Document struct {
	bom      bool
	eol      string // the first line end of the file
	segments []segment
}

// Entry is one key of an env file.
type Entry struct {
	Key, Value, Comment string
	// Flagged marks a line that needs a look: one that cannot be read, or an earlier one of
	// a key that is set twice. A line that cannot be read has no key and no value.
	Flagged bool
}

// Parse reads the content of an env file. Its error never quotes the content.
func Parse(data []byte) (*Document, error) {
	if len(data) > maxFileBytes {
		return nil, errTooLarge
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errNotText
	}
	text, bom := strings.CutPrefix(string(data), byteOrder)
	d := &Document{bom: bom, eol: "\n"}
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		d.eol = text[i:nextLine(text, i)]
	}
	count := 0
	for text != "" {
		n := nextLine(text, 0)
		var seg segment
		switch rest := text[skipSpace(text, 0):n]; {
		case strings.TrimRight(rest, "\r\n") == "":
			seg = segment{kind: blankSegment}
		case rest[0] == '#':
			seg = segment{kind: commentSegment}
		default:
			entry, length, ok := parseEntry(text)
			if ok {
				seg, n = entry, length
			} else {
				seg = segment{kind: unknownSegment}
			}
			if count++; count > maxEntries {
				return nil, errTooMany
			}
		}
		seg.raw, text = text[:n], text[n:]
		d.segments = append(d.segments, seg)
	}
	return d, nil
}

// parseEntry reads the entry at the start of s and says how long it is, line end included.
func parseEntry(s string) (segment, int, bool) {
	i := skipSpace(s, 0)
	if rest, found := strings.CutPrefix(s[i:], "export"); found {
		// "export=1" sets the key "export".
		after := len(s) - len(rest)
		if j := skipSpace(s, after); j > after && j < len(s) && isKeyByte(s[j]) {
			i = j
		}
	}
	start := i
	for i < len(s) && isKeyByte(s[i]) {
		i++
	}
	key := s[start:i]
	i = skipSpace(s, i)
	if key == "" || i >= len(s) || s[i] != '=' {
		return segment{}, 0, false
	}
	after := i + 1
	seg := segment{kind: entrySegment, key: key}

	// A quoted value may start on a later line.
	open := len(s) - len(strings.TrimLeftFunc(s[after:], isSpace))
	if open < len(s) && strings.IndexByte(quotes, s[open]) >= 0 {
		if end := closingQuote(s, open); end >= 0 {
			seg.quote = s[open]
			seg.valueStart, seg.valueEnd = open, end+1
			seg.value = unquote(newlines(s[open:end+1]), seg.quote)
			return seg, nextLine(s, end), true
		}
	}

	from := skipSpace(s, after)
	to := len(s)
	if n := strings.IndexAny(s[from:], "#\r\n"); n >= 0 {
		to = from + n
	}
	text := strings.TrimRightFunc(s[from:to], isSpace)
	seg.valueStart, seg.valueEnd = from, from+len(text)
	if text == "" {
		if from < len(s) && s[from] == '#' {
			seg.valueStart, seg.valueEnd = after, after
		}
		return seg, nextLine(s, after), true
	}
	seg.value = unquote(text, text[0])
	if len(text) > 1 && text[0] == text[len(text)-1] && strings.IndexByte(quotes, text[0]) >= 0 {
		seg.quote = text[0]
	}
	return seg, nextLine(s, from), true
}

// closingQuote returns where the value that opens at open ends, or -1. Only spaces and a
// comment may follow it on its line.
func closingQuote(s string, open int) int {
	found := -1
	for i := open + 1; ; i++ {
		n := strings.IndexByte(s[i:], s[open])
		if n < 0 {
			return found
		}
		i += n
		if j := skipSpace(s, i+1); j == len(s) || s[j] == '#' || s[j] == '\r' || s[j] == '\n' {
			found = i
		}
		if s[i-1] != '\\' {
			return found
		}
	}
}

// unquote removes the quotes around text, if it has a pair, and expands the line breaks of a
// value that starts with a double quote.
func unquote(text string, first byte) string {
	if len(text) > 1 && text[0] == text[len(text)-1] && strings.IndexByte(quotes, text[0]) >= 0 {
		text = text[1 : len(text)-1]
	}
	if first == '"' {
		text = strings.ReplaceAll(text, `\n`, "\n")
		text = strings.ReplaceAll(text, `\r`, "\r")
	}
	return text
}

// Entries returns the entries in the order of the file.
func (d *Document) Entries() []Entry {
	last := map[string]int{}
	for i, seg := range d.segments {
		if seg.kind == entrySegment {
			last[seg.key] = i
		}
	}
	var out []Entry
	var comment []string
	for i, seg := range d.segments {
		switch seg.kind {
		case commentSegment:
			comment = append(comment, commentText(seg.raw))
			continue
		case entrySegment:
			out = append(out, Entry{Key: seg.key, Value: seg.value, Comment: strings.Join(comment, "\n"), Flagged: last[seg.key] != i})
		case unknownSegment:
			out = append(out, Entry{Comment: strings.Join(comment, "\n"), Flagged: true})
		}
		comment = nil
	}
	return out
}

// Set gives key the value value; a new key goes to the end.
func (d *Document) Set(key, value string) error {
	if !validKey(key) {
		return errBadKey
	}
	if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
		return errBadValue
	}
	at := -1
	for i, seg := range d.segments {
		if seg.kind == entrySegment && seg.key == key {
			at = i
		}
	}
	if at < 0 {
		return d.add(key, value)
	}
	old := d.segments[at]
	if old.value == value {
		return nil
	}
	long := strings.ContainsAny(old.raw[old.valueStart:old.valueEnd], "\r\n")
	bare := old.quote == 0 && (value == "" || strings.IndexByte(quotes, value[0]) < 0)
	for _, text := range writings(value, old.quote, bare, long, d.eol) {
		// A value written into an empty place keeps apart from the comment after it.
		if old.valueStart == old.valueEnd && text != "" && strings.HasPrefix(old.raw[old.valueEnd:], "#") {
			text += " "
		}
		raws := d.raws()
		raws[at] = old.raw[:old.valueStart] + text + old.raw[old.valueEnd:]
		if err := d.rewrite(raws, at, value); !errors.Is(err, errCannotWrite) {
			return err
		}
	}
	return errCannotWrite
}

// add puts a new entry at the end. A file without a last line end stays without one.
func (d *Document) add(key, value string) error {
	raws := d.raws()
	end := d.eol
	if n := len(raws); n > 0 && !strings.HasSuffix(raws[n-1], "\n") && !strings.HasSuffix(raws[n-1], "\r") {
		raws[n-1] += d.eol
		end = ""
	}
	plain := !strings.ContainsAny(value, quotes+"#$\\") && strings.IndexFunc(value, isSpace) < 0
	for _, text := range writings(value, 0, plain, false, d.eol) {
		err := d.rewrite(append(slices.Clip(raws), key+"="+text+end), len(raws), value)
		if !errors.Is(err, errCannotWrite) {
			return err
		}
	}
	return errCannotWrite
}

// writings returns the ways to write value, the best first. Not every one reads back as
// value, so the caller checks. quote is the quote in use, bare says that the value may stay
// without quotes and long that a double quoted value goes over several lines.
func writings(value string, quote byte, bare, long bool, eol string) []string {
	var out []string
	oneLine := !strings.ContainsAny(value, "\r\n")
	// Between double quotes a written \n or \r would turn into a line break.
	expands := strings.Contains(value, `\n`) || strings.Contains(value, `\r`)
	escaped := strings.ReplaceAll(value, "\r", `\r`)
	if long {
		escaped = strings.ReplaceAll(escaped, "\n", eol)
	} else {
		escaped = strings.ReplaceAll(escaped, "\n", `\n`)
	}
	double := func() {
		if !expands && !strings.Contains(value, `"`) {
			out = append(out, `"`+escaped+`"`)
		}
	}
	literal := func(q string) {
		if !strings.Contains(value, q) && !strings.Contains(value, "\r") {
			out = append(out, q+strings.ReplaceAll(value, "\n", eol)+q)
		}
	}

	switch {
	case quote == '\'' || quote == '`':
		literal(string(quote))
	case quote == 0 && bare && oneLine:
		out = append(out, value)
	}
	double()
	literal("'")
	literal("`")
	// Last resorts for a value that holds every kind of quote.
	if oneLine {
		out = append(out, value)
	}
	if !expands {
		out = append(out, `"`+escaped+`"`)
	}
	return out
}

// Unset removes key.
func (d *Document) Unset(key string) error {
	drop := make([]bool, len(d.segments))
	found := false
	for i, seg := range d.segments {
		if seg.kind != entrySegment || seg.key != key {
			continue
		}
		found, drop[i] = true, true
		first := i
		for first > 0 && d.segments[first-1].kind == commentSegment {
			first--
		}
		if namesOnly(d.segments[first:i], key) {
			for j := first; j < i; j++ {
				drop[j] = true
			}
		}
	}
	if !found {
		return errNoKey
	}
	var raws []string
	for i, seg := range d.segments {
		if !drop[i] {
			raws = append(raws, seg.raw)
		}
	}
	err := d.rewrite(raws, -1, "")
	if errors.Is(err, errCannotWrite) {
		return errCannotUnset
	}
	return err
}

// namesOnly says whether the comment holds nothing but the name of key.
func namesOnly(comment []segment, key string) bool {
	named := false
	for _, seg := range comment {
		text := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(commentText(seg.raw)), "#"))
		switch strings.TrimSuffix(text, ":") {
		case key:
			named = true
		case "":
		default:
			return false
		}
	}
	return named
}

// rewrite makes the document out of raws, if they are read back as the same parts and the
// part at at, unless it is negative, holds value. Otherwise it changes nothing.
func (d *Document) rewrite(raws []string, at int, value string) error {
	text := strings.Join(raws, "")
	if d.bom {
		text = byteOrder + text
	}
	next, err := Parse([]byte(text))
	if err != nil {
		return err
	}
	if !slices.Equal(next.raws(), raws) || at >= 0 && (next.segments[at].kind != entrySegment || next.segments[at].value != value) {
		return errCannotWrite
	}
	*d = *next
	return nil
}

func (d *Document) raws() []string {
	out := make([]string, len(d.segments))
	for i, seg := range d.segments {
		out[i] = seg.raw
	}
	return out
}

// Encode returns the file.
func (d *Document) Encode() []byte {
	text := strings.Join(d.raws(), "")
	if d.bom {
		text = byteOrder + text
	}
	return []byte(text)
}

// commentText is a comment line without its "#", one space after it and the line end.
func commentText(raw string) string {
	text := strings.TrimFunc(raw, isSpace)
	text = strings.TrimPrefix(text, "#")
	return strings.TrimPrefix(text, " ")
}

// nextLine returns where the line after the one that holds s[i] starts.
func nextLine(s string, i int) int {
	n := strings.IndexAny(s[i:], "\r\n")
	if n < 0 {
		return len(s)
	}
	i += n
	if strings.HasPrefix(s[i:], "\r\n") {
		return i + 2
	}
	return i + 1
}

// skipSpace returns the first place from i that is not a space within the line.
func skipSpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\r' || r == '\n' || !isSpace(r) {
			break
		}
		i += size
	}
	return i
}

// isSpace is what JavaScript counts as space, which is what dotenv trims.
func isSpace(r rune) bool {
	return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
}

// newlines turns every kind of line end into "\n".
func newlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func isKeyByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
}

func validKey(key string) bool {
	for i := range len(key) {
		if !isKeyByte(key[i]) {
			return false
		}
	}
	return key != ""
}
