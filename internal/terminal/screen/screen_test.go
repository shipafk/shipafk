package screen

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func draw(cols, rows int, parts ...string) []string {
	s := New(cols, rows)
	for _, p := range parts {
		_, _ = s.Write([]byte(p))
	}
	return s.Rows()
}

func TestF39_screenMovesAndErases(t *testing.T) {
	for _, c := range []struct {
		name string
		out  string
		want []string
	}{
		{"lines", "one\r\ntwo", []string{"one", "two", "", ""}},
		{"wrap", "abcdefghij", []string{"abcdefgh", "ij", "", ""}},
		{"a full line wraps only with the next character", "abcdefgh\rX", []string{"Xbcdefgh", "", "", ""}},
		{"scroll", "1\r\n2\r\n3\r\n4\r\n5", []string{"2", "3", "4", "5"}},
		{"up and rewrite", "one\r\ntwo\x1b[1A\r\x1b[2KONE", []string{"ONE", "two", "", ""}},
		{"position", "\x1b[3;4Hx", []string{"", "", "   x", ""}},
		{"column", "abc\x1b[2Gx", []string{"axc", "", "", ""}},
		{"erase to the end", "abcd\x1b[2D\x1b[K", []string{"ab", "", "", ""}},
		{"erase below", "a\r\nb\r\nc\x1b[2A\x1b[J", []string{"a", "", "", ""}},
		{"erase all", "a\r\nb\x1b[2J\x1b[Hc", []string{"c", "", "", ""}},
		{"insert and delete lines", "a\r\nb\r\nc\x1b[2;1H\x1b[Lx\x1b[1;1H\x1b[M", []string{"x", "b", "c", ""}},
		{"insert and delete characters", "abcd\x1b[1;2H\x1b[P\x1b[2@", []string{"a  cd", "", "", ""}},
		{"region", "1\r\n2\r\n3\r\n4\x1b[2;3r\x1b[3;1H\nx", []string{"1", "3", "x", "4"}},
		{"colours, titles and queries", "\x1b[1;31ma\x1b[0m\x1b]0;title\x07b\x1b[>1u\x1b[?25l\x1bP+q\x1b\\c", []string{"abc", "", "", ""}},
		{"wide", "漢字x\x1b[1;5H|", []string{"漢字|", "", "", ""}},
		{"combining mark", "e\u0301x", []string{"ex", "", "", ""}},
		{"other screen", "a\x1b[?1049h\x1b[Hb", []string{"b", "", "", ""}},
		{"save and restore", "ab\x1b7\r\ncd\x1b8X", []string{"abX", "cd", "", ""}},
	} {
		if got := draw(8, 4, c.out); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		// The same bytes, one at a time.
		if got := draw(8, 4, strings.Split(c.out, "")...); !slices.Equal(got, c.want) {
			t.Errorf("%s in pieces: %q, want %q", c.name, got, c.want)
		}
		s := New(8, 4)
		for i := range len(c.out) {
			_, _ = s.Write([]byte{c.out[i]})
		}
		if got := s.Rows(); !slices.Equal(got, c.want) {
			t.Errorf("%s in bytes: %q, want %q", c.name, got, c.want)
		}
	}
}

// The recording is of the real agent; the expected screens were drawn by another terminal
// program (pyte), which keeps combining marks.
func TestF39_screenOfARecordedSession(t *testing.T) {
	const dir = "testdata/"
	raw, err := os.ReadFile(dir + "menu-110x40.bin")
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Offsets []int
		Screens [][]string
	}
	b, err := os.ReadFile(dir + "menu-110x40.json")
	if err != nil || json.Unmarshal(b, &want) != nil {
		t.Fatal(err)
	}
	s, at := New(110, 40), 0
	for i, end := range want.Offsets {
		_, _ = s.Write(raw[at:end])
		at = end
		var got []string
		for _, r := range s.Rows() {
			if r = strings.TrimRight(r, " \u00a0"); r != "" {
				got = append(got, r)
			}
		}
		ascii := func(rows []string) []string {
			out := make([]string, len(rows))
			for i, r := range rows {
				out[i] = r
				// The two programs differ in the marks of Hindi, and pyte loses what follows.
				if strings.ContainsFunc(r, func(c rune) bool { return c > 0x900 && c < 0x980 }) {
					out[i] = "(a row in Hindi)"
				}
			}
			return out
		}
		if g, w := ascii(got), ascii(want.Screens[i]); !slices.Equal(g, w) {
			t.Errorf("screen %d:\n%s\nwant\n%s", i, strings.Join(g, "\n"), strings.Join(w, "\n"))
		}
	}
}

func FuzzScreen(f *testing.F) {
	f.Add([]byte("\x1b[5;5H\x1b[2Jabc\x1b[L\x1b[99M\x1b[3;2r\x1b[1;99r漢"))
	f.Fuzz(func(t *testing.T, b []byte) {
		s := New(7, 3)
		_, _ = s.Write(b)
		if n := len(s.Rows()); n != 3 {
			t.Fatalf("%d rows", n)
		}
	})
}
