package env

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// samples are files that must come back byte for byte.
var samples = []string{
	"",
	"\n",
	"A=1",
	"A=1\n",
	"A=1\r\n",
	"A=1\r\nB=2\r\n",
	"A=1\rB=2\r",
	"A=1\r\nB=2\nC=3",
	"\ufeffA=1\n",
	"\ufeff",
	"\ufeff# head\r\nA=1\r\n",
	"# only a comment",
	"# one\n# two\n\nA=1\n",
	"\n\n   \n\t\nA=1\n\n\n",
	"export A=1\n",
	"  export\tA = 1  \n",
	"export=1\n",
	"A='single'\n",
	"A=\"double\" # why\n",
	"A=`tick`#why\n",
	"A=\"first\nsecond\nthird\"\nB=2\n",
	"A='first\r\n# not a comment\r\nB=not a key'\r\n",
	"A=value # comment\n",
	"A=value#comment\n",
	"A =  spaced out  \n",
	"A=\nB=\n",
	"A= # nothing\n",
	"A=\"never closed\nB=2\n",
	"A=\"a \\\"b\\\" c\"\n",
	"this line is nothing\nA=1\n: neither\n",
	"A=1\nA=2\nA=3\n",
	"URL=postgres://u:p@host/db?x=1&y=$HOME\n",
	"EMOJI=\"héllo 🎉\"\n",
	"A=\n\"on the next line\"\n",
}

func m23s2Parse(t *testing.T, data string) *Document {
	t.Helper()
	d, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return d
}

// m23s2Value returns the value that counts for key.
func m23s2Value(d *Document, key string) (string, bool) {
	value, found := "", false
	for _, e := range d.Entries() {
		if e.Key == key {
			value, found = e.Value, true
		}
	}
	return value, found
}

func TestParseEncodeKeepsEveryByte(t *testing.T) {
	if len(samples) < 30 {
		t.Fatalf("%d samples, want at least 30", len(samples))
	}
	for i, sample := range samples {
		if got := string(m23s2Parse(t, sample).Encode()); got != sample {
			t.Errorf("sample %d changed: %q, want %q", i, got, sample)
		}
	}
}

func TestParseValues(t *testing.T) {
	cases := []struct{ file, key, value string }{
		{"A=1", "A", "1"},
		{"export A=1", "A", "1"},
		{"export=1", "export", "1"},
		{"  A  =  b c  ", "A", "b c"},
		{"a.b-c_1=x", "a.b-c_1", "x"},
		{"A=", "A", ""},
		{"A= # c", "A", ""},
		{"A=b # c", "A", "b"},
		{"A=b#c", "A", "b"},
		{"A='b # c'", "A", "b # c"},
		{"A=\"b # c\" # d", "A", "b # c"},
		{"A=`b \"c\" 'd'`", "A", "b \"c\" 'd'"},
		{`A="x\ny\rz\t"`, "A", "x\ny\rz\\t"},
		{`A='x\ny'`, "A", `x\ny`},
		{`A=x\ny`, "A", `x\ny`},
		{`A="a \"b\""`, "A", `a \"b\"`},
		{`A="a" b`, "A", `"a" b`},
		{`A='a'b'`, "A", `a'b`},
		{`A="open`, "A", `"open`},
		{"A=\"x\ny\"", "A", "x\ny"},
		{"A='x\r\ny'\r\n", "A", "x\ny"},
		{"A=\n'next'", "A", "next"},
		{"A=\nB=2", "A", ""},
		{"A=$HOME", "A", "$HOME"},
		{"\ufeffA=1", "A", "1"},
		{"A=1\nA=2", "A", "2"},
	}
	for _, c := range cases {
		got, found := m23s2Value(m23s2Parse(t, c.file), c.key)
		if !found || got != c.value {
			t.Errorf("%q: got %q (found %t), want %q", c.file, got, found, c.value)
		}
	}
}

func TestParseCommentsFlagsAndDuplicates(t *testing.T) {
	d := m23s2Parse(t, "# far\n\n# first\n#  second\nA=1\nnot a line\nB=2\nA=3\n")
	want := []Entry{
		{Key: "A", Value: "1", Comment: "first\n second", Flagged: true},
		{Flagged: true},
		{Key: "B", Value: "2"},
		{Key: "A", Value: "3"},
	}
	if got := d.Entries(); !slices.Equal(got, want) {
		t.Fatalf("entries: %+v, want %+v", got, want)
	}
}

func TestF22_1_ChangingAValueChangesThatLineOnly(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		lines := []string{
			"# Database", "DATABASE_URL=postgres://old # primary", "",
			"# Keys", "export API_KEY='old-key'", `NAME="old name"   # shown`, "TICK = `old`",
			"junk line", "LAST=1",
		}
		changes := []struct {
			line       int
			key, value string
			want       string
		}{
			{1, "DATABASE_URL", "postgres://new", "DATABASE_URL=postgres://new # primary"},
			{4, "API_KEY", "new-key", "export API_KEY='new-key'"},
			{5, "NAME", "new name", `NAME="new name"   # shown`},
			{6, "TICK", "new", "TICK = `new`"},
			{8, "LAST", "2", "LAST=2"},
		}
		for _, c := range changes {
			d := m23s2Parse(t, strings.Join(lines, eol))
			if err := d.Set(c.key, c.value); err != nil {
				t.Fatalf("set %s: %v", c.key, err)
			}
			want := slices.Clone(lines)
			want[c.line] = c.want
			if got := string(d.Encode()); got != strings.Join(want, eol) {
				t.Errorf("set %s: %q, want %q", c.key, got, strings.Join(want, eol))
			}
		}
	}
}

func TestSetKeepsOrChangesQuotes(t *testing.T) {
	cases := []struct{ file, value, want string }{
		{"A='x'\n", "it's", "A=\"it's\"\n"},
		{"A=\"x\"\n", `say "y"`, "A='say \"y\"'\n"},
		{"A=x\n", "a#b", "A=\"a#b\"\n"},
		{"A=x # c\n", "two words", "A=two words # c\n"},
		{"A=x\n", "one\ntwo", "A=\"one\\ntwo\"\n"},
		{"A=\"one\ntwo\"\n", "three\nfour", "A=\"three\nfour\"\n"},
		{"A=\n", "x", "A=x\n"},
		{"A= # c\n", "x", "A=x # c\n"},
		{"A=#c\n", "x", "A=x #c\n"},
		{"A=1\nA=2\n", "3", "A=1\nA=3\n"},
		{"\ufeffA=1", "2", "\ufeffA=2"},
		{"A=\"a\\nb\" # c\n", "a\nb", "A=\"a\\nb\" # c\n"},
	}
	for _, c := range cases {
		d := m23s2Parse(t, c.file)
		if err := d.Set("A", c.value); err != nil {
			t.Fatalf("%q: %v", c.file, err)
		}
		if got := string(d.Encode()); got != c.want {
			t.Errorf("%q: got %q, want %q", c.file, got, c.want)
		}
	}
}

func TestSetNewKeyGoesToTheEnd(t *testing.T) {
	cases := []struct{ file, value, want string }{
		{"", "1", "N=1\n"},
		{"A=1\n", "2", "A=1\nN=2\n"},
		{"A=1", "2", "A=1\nN=2"},
		{"A=1\r\n", "two words", "A=1\r\nN=\"two words\"\r\n"},
		{"A=1\r\nB=2", "3", "A=1\r\nB=2\r\nN=3"},
		{"# end", "", "# end\nN="},
		{"A=1\n", "$x", "A=1\nN=\"$x\"\n"},
	}
	for _, c := range cases {
		d := m23s2Parse(t, c.file)
		if err := d.Set("N", c.value); err != nil {
			t.Fatalf("%q: %v", c.file, err)
		}
		if got := string(d.Encode()); got != c.want {
			t.Errorf("%q: got %q, want %q", c.file, got, c.want)
		}
	}
}

func TestSetThenParseGivesTheValueBack(t *testing.T) {
	values := []string{
		"", "plain", "a#b", "a # b", "#", `say "hi"`, "it's", "`tick`", `"`, "'", `"quoted"`, "'quoted'",
		`"open`, `"'`, "\"'`", "both \"d\" and 's' # x", "$HOME", "${X:-y}", "pa$$word", "line1\nline2",
		"a\r\nb", "trailing\n", "\n", " lead and trail ", "\ttab\t", "two  words", "emoji 🎉 ü",
		"\u00a0edges\u00a0", `C:\temp`, `C:\new\r`, `back\`, `\"`, "=", "a=b", "say \"x\"\nand 'y'", "\"a\"\r\nb",
	}
	files := []string{
		"", "K=old\n", "K=\"old\"\nZ=\"z\"\n", "K='old' # c\nZ='z'\n", "K=`old`\r\nZ=`z`\r\n", "export K=\nZ=1",
	}
	for _, file := range files {
		for i, value := range values {
			d := m23s2Parse(t, file)
			if err := d.Set("K", value); err != nil {
				t.Errorf("value %d into %q: %v", i, file, err)
				continue
			}
			again := m23s2Parse(t, string(d.Encode()))
			if got, found := m23s2Value(again, "K"); !found || got != value {
				t.Errorf("value %d into %q: read back %q", i, file, got)
			}
			before := m23s2Parse(t, file)
			want, wantFound := m23s2Value(before, "Z")
			if got, found := m23s2Value(again, "Z"); got != want || found != wantFound {
				t.Errorf("value %d into %q: the other entry is %q", i, file, got)
			}
		}
	}
}

func TestSetRefusals(t *testing.T) {
	const file = "A=1\n"
	cases := []struct {
		key, value string
		want       error
	}{
		{"", "x", errBadKey},
		{"A B", "x", errBadKey},
		{"A\nB", "x", errBadKey},
		{"A=", "x", errBadKey},
		{"A", "x\x00", errBadValue},
		{"A", "x\xff", errBadValue},
		{"A", "#\"'`", errCannotWrite},
		{"N", "#\"'`", errCannotWrite},
		{"A", strings.Repeat("x", maxFileBytes), errTooLarge},
	}
	for i, c := range cases {
		d := m23s2Parse(t, file)
		if err := d.Set(c.key, c.value); !errors.Is(err, c.want) {
			t.Errorf("case %d: %v, want %v", i, err, c.want)
		}
		if got := string(d.Encode()); got != file {
			t.Errorf("case %d changed the file", i)
		}
	}
}

func TestUnset(t *testing.T) {
	cases := []struct{ name, file, want string }{
		{"the comment stays", "# the database\nK=1\nB=2\n", "# the database\nB=2\n"},
		{"a comment that names the key goes", "A=0\n# K\nK=1\nB=2\n", "A=0\nB=2\n"},
		{"with a colon", "#\n## K:\nK=1\n", ""},
		{"a comment that names two keys stays", "# K\n# B\nK=1\nB=2\n", "# K\n# B\nB=2\n"},
		{"a comment further up stays", "# K\n\nK=1\n", "# K\n\n"},
		{"all lines of a long value", "K=\"a\nb\"\r\nB=2\r\n", "B=2\r\n"},
		{"every time the key is set", "K=1\nB=2\nexport K=3\n", "B=2\n"},
		{"the byte order mark stays", "\ufeffK=1\nB=2", "\ufeffB=2"},
	}
	for _, c := range cases {
		d := m23s2Parse(t, c.file)
		if err := d.Unset("K"); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := string(d.Encode()); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestUnsetRefusals(t *testing.T) {
	d := m23s2Parse(t, "A=1\n")
	if err := d.Unset("K"); !errors.Is(err, errNoKey) {
		t.Errorf("missing key: %v", err)
	}
	// Without the line of K the quote of A would close on the last line.
	const file = "A='open\nK=x' y\nC=z'\n"
	d = m23s2Parse(t, file)
	if err := d.Unset("K"); !errors.Is(err, errCannotUnset) {
		t.Errorf("a removal that changes another value: %v", err)
	}
	if string(d.Encode()) != file {
		t.Error("a refused removal changed the file")
	}
}

func TestParseLimits(t *testing.T) {
	line := "#" + strings.Repeat("x", maxFileBytes-1)
	if _, err := Parse([]byte(line)); err != nil {
		t.Errorf("1 MiB: %v", err)
	}
	var many strings.Builder
	for i := range maxEntries {
		many.WriteString("K" + strconv.Itoa(i) + "=1\n")
	}
	d := m23s2Parse(t, many.String())
	if err := d.Set("ONE_MORE", "1"); !errors.Is(err, errTooMany) {
		t.Errorf("entry 2,001 by set: %v", err)
	}
	cases := []struct {
		data string
		want error
	}{
		{line + "x", errTooLarge},
		{many.String() + "ONE_MORE=1\n", errTooMany},
		{"A=secretvalue\x00\n", errNotText},
		{"A=secretvalue\xff\n", errNotText},
	}
	for i, c := range cases {
		_, err := Parse([]byte(c.data))
		if !errors.Is(err, c.want) {
			t.Errorf("case %d: %v, want %v", i, err, c.want)
		} else if strings.Contains(err.Error(), "secretvalue") {
			t.Errorf("case %d: the error quotes the content", i)
		}
	}
}

func FuzzParseEncode(f *testing.F) {
	for _, sample := range samples {
		f.Add([]byte(sample))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d, err := Parse(data)
		if err != nil {
			return
		}
		if string(d.Encode()) != string(data) {
			t.Fatal("parse and encode changed the bytes")
		}
		d.Entries()
	})
}

func FuzzSetParse(f *testing.F) {
	for _, sample := range samples {
		f.Add(sample, "a \"b\" # c\n")
	}
	f.Fuzz(func(t *testing.T, file, value string) {
		d, err := Parse([]byte(file))
		if err != nil {
			return
		}
		if err := d.Set("K", value); err != nil {
			if string(d.Encode()) != file {
				t.Fatal("a refused set changed the file")
			}
			return
		}
		again, err := Parse(d.Encode())
		if err != nil {
			t.Fatal("the changed file cannot be read")
		}
		if got, found := m23s2Value(again, "K"); !found || got != value {
			t.Fatal("the value did not come back")
		}
	})
}
