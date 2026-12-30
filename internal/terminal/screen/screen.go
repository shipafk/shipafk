// Package screen draws the output of a terminal program into rows of text, so that the
// server can see the menu it is steering (D-71). It knows the moves and erasures that a
// full-screen program uses. Colours, titles and answers to queries are ignored.
package screen

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// tail is the second cell of a wide character.
const tail = rune(-1)

// maxPending bounds an escape sequence or character that has not ended yet.
const maxPending = 1 << 16

// Screen is a grid of characters. It is not safe for concurrent use.
type Screen struct {
	cols, rows  int
	cells       [][]rune
	x, y        int
	top, bottom int // the rows that scroll
	savedX      int
	savedY      int
	pending     []byte // the start of a sequence whose end has not come
}

// New returns an empty screen.
func New(cols, rows int) *Screen {
	s := &Screen{cols: max(cols, 1), rows: max(rows, 1)}
	s.reset()
	return s
}

func (s *Screen) reset() {
	s.cells = make([][]rune, s.rows)
	for i := range s.cells {
		s.cells[i] = make([]rune, s.cols)
	}
	s.x, s.y, s.top, s.bottom, s.savedX, s.savedY = 0, 0, 0, s.rows-1, 0, 0
}

// Rows is the text of every row, without spaces at the end.
func (s *Screen) Rows() []string {
	out := make([]string, s.rows)
	var b strings.Builder
	for i, row := range s.cells {
		b.Reset()
		for _, r := range row {
			switch r {
			case tail:
			case 0:
				b.WriteByte(' ')
			default:
				b.WriteRune(r)
			}
		}
		out[i] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// Write draws p. A sequence that p cuts off is finished by the next call.
func (s *Screen) Write(p []byte) (int, error) {
	n := len(p)
	if len(s.pending) > 0 {
		p = append(s.pending, p...)
		s.pending = nil
	}
	for len(p) > 0 {
		used := s.step(p)
		if used == 0 {
			if len(p) <= maxPending {
				s.pending = append([]byte(nil), p...)
			}
			break
		}
		p = p[used:]
	}
	return n, nil
}

// step draws what p starts with and returns its length, or 0 when its end is missing.
func (s *Screen) step(p []byte) int {
	switch c := p[0]; {
	case c == 0x1b:
		return s.escape(p)
	case c == '\r':
		s.x = 0
	case c == '\n', c == 0x0b, c == 0x0c:
		s.feed()
	case c == '\b':
		s.x = max(s.x-1, 0)
	case c == '\t':
		s.x = min((s.x/8+1)*8, s.cols-1)
	case c < 0x20, c == 0x7f:
	default:
		if !utf8.FullRune(p) {
			return 0
		}
		r, size := utf8.DecodeRune(p)
		s.put(r)
		return size
	}
	return 1
}

func (s *Screen) put(r rune) {
	w := width(r)
	if w == 0 {
		return
	}
	if s.x+w > s.cols { // the line is full, or the character does not fit any more
		s.x = 0
		s.feed()
	}
	row := s.cells[s.y]
	if row[s.x] == tail && s.x > 0 {
		row[s.x-1] = 0
	}
	row[s.x] = r
	if w == 2 && s.x+1 < s.cols {
		row[s.x+1] = tail
	}
	if next := s.x + w; next < s.cols && row[next] == tail {
		row[next] = 0
	}
	s.x += w // may be cols: the next character wraps
}

func (s *Screen) feed() {
	switch {
	case s.y == s.bottom:
		s.scroll(s.top, 1)
	case s.y < s.rows-1:
		s.y++
	}
}

// scroll moves the rows from top to the bottom of the region up by n, or down when n is
// negative.
func (s *Screen) scroll(top, n int) {
	region := s.cells[top : s.bottom+1]
	up := n > 0
	if !up {
		n = -n
	}
	for range min(n, len(region)) {
		empty := make([]rune, s.cols)
		if up {
			copy(region, region[1:])
			region[len(region)-1] = empty
		} else {
			copy(region[1:], region)
			region[0] = empty
		}
	}
}

func (s *Screen) escape(p []byte) int {
	if len(p) < 2 {
		return 0
	}
	switch p[1] {
	case '[':
		for i := 2; i < len(p); i++ {
			if p[i] >= 0x40 && p[i] <= 0x7e {
				s.control(string(p[2:i]), p[i])
				return i + 1
			}
		}
		return 0
	case ']', 'P', '_', '^', 'X': // a string, ended by ST or, for ], by BEL
		for i := 2; i < len(p); i++ {
			if p[i] == 0x07 && p[1] == ']' {
				return i + 1
			}
			if p[i] == 0x1b {
				if i+1 == len(p) {
					return 0
				}
				if p[i+1] == '\\' {
					return i + 2
				}
				return i // the string was given up
			}
		}
		return 0
	case '(', ')', '*', '+', '#', ' ', '%':
		if len(p) < 3 {
			return 0
		}
		return 3
	case '7':
		s.savedX, s.savedY = s.x, s.y
	case '8':
		s.x, s.y = s.savedX, s.savedY
	case 'c':
		s.reset()
	case 'D':
		s.feed()
	case 'E':
		s.x = 0
		s.feed()
	case 'M':
		if s.y == s.top {
			s.scroll(s.top, -1)
		} else {
			s.y = max(s.y-1, 0)
		}
	}
	return 2
}

func (s *Screen) control(params string, final byte) {
	private := strings.HasPrefix(params, "?")
	args := strings.Split(strings.TrimLeft(params, "?>=<"), ";")
	arg := func(i, missing int) int {
		if i >= len(args) {
			return missing
		}
		n, err := strconv.Atoi(args[i])
		if err != nil || n == 0 {
			return missing
		}
		return min(n, 1<<15)
	}
	col := min(s.x, s.cols-1)
	switch final {
	case 'A':
		s.y = max(s.y-arg(0, 1), 0)
	case 'B', 'e':
		s.y = min(s.y+arg(0, 1), s.rows-1)
	case 'C', 'a':
		s.x = min(s.x+arg(0, 1), s.cols-1)
	case 'D':
		s.x = max(col-arg(0, 1), 0)
	case 'E':
		s.x, s.y = 0, min(s.y+arg(0, 1), s.rows-1)
	case 'F':
		s.x, s.y = 0, max(s.y-arg(0, 1), 0)
	case 'G', '`':
		s.x = min(arg(0, 1), s.cols) - 1
	case 'd':
		s.y = min(arg(0, 1), s.rows) - 1
	case 'H', 'f':
		s.y, s.x = min(arg(0, 1), s.rows)-1, min(arg(1, 1), s.cols)-1
	case 'J':
		switch arg(0, 0) {
		case 0:
			clear(s.cells[s.y][col:])
			s.wipe(s.y+1, s.rows)
		case 1:
			s.wipe(0, s.y)
			clear(s.cells[s.y][:col+1])
		default:
			s.wipe(0, s.rows)
		}
	case 'K':
		switch arg(0, 0) {
		case 0:
			clear(s.cells[s.y][col:])
		case 1:
			clear(s.cells[s.y][:col+1])
		default:
			clear(s.cells[s.y])
		}
	case 'L', 'M':
		if s.y >= s.top && s.y <= s.bottom {
			n := arg(0, 1)
			if final == 'L' {
				n = -n
			}
			s.scroll(s.y, n)
		}
	case 'P', '@', 'X':
		row, n := s.cells[s.y], min(arg(0, 1), s.cols-col)
		switch final {
		case 'P':
			copy(row[col:], row[col+n:])
			clear(row[s.cols-n:])
		case '@':
			copy(row[col+n:], row[col:])
			clear(row[col : col+n])
		default:
			clear(row[col : col+n])
		}
	case 'S':
		s.scroll(s.top, arg(0, 1))
	case 'T':
		s.scroll(s.top, -arg(0, 1))
	case 'r':
		if private {
			return
		}
		top, bottom := arg(0, 1)-1, min(arg(1, s.rows), s.rows)-1
		if top < bottom {
			s.top, s.bottom, s.x, s.y = top, bottom, 0, 0
		}
	case 's':
		s.savedX, s.savedY = s.x, s.y
	case 'u':
		if params == "" {
			s.x, s.y = s.savedX, s.savedY
		}
	case 'h', 'l':
		// The other screen of a full-screen program starts empty.
		if private && (args[0] == "1049" || args[0] == "47" || args[0] == "1047") {
			s.wipe(0, s.rows)
		}
	}
}

func (s *Screen) wipe(from, to int) {
	for i := from; i < to; i++ {
		clear(s.cells[i])
	}
}

// width is how many cells a character takes.
func width(r rune) int {
	switch {
	case r == 0x200b || r == 0x200d || r == 0xfeff || r >= 0xfe00 && r <= 0xfe0f || unicode.In(r, unicode.Mn, unicode.Me):
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0x303e, r >= 0x3041 && r <= 0x33ff, r >= 0x3400 && r <= 0x4dbf,
		r >= 0x4e00 && r <= 0x9fff, r >= 0xa000 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1f64f, r >= 0x1f680 && r <= 0x1f6ff, r >= 0x1f900 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}
