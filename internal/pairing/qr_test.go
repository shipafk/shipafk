package pairing_test

import (
	"strings"
	"testing"

	"rsc.io/qr"

	"github.com/shipafk/shipafk/internal/pairing"
)

// S37: the terminal QR code. The rendered text is decoded back into a module grid and
// compared with the matrix rsc.io/qr produces for the same string at level M. Each line
// holds two module rows in half-block characters (U+2580 upper, U+2584 lower, U+2588
// full, space); either polarity is accepted (dark modules as ink, or light modules as ink
// for dark terminals), with a quiet zone of at least 4 light modules on every side.

// inkGrid decodes the rendered text into rows of ink (true) and no ink.
func inkGrid(t *testing.T, text string) [][]bool {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	width := -1
	var grid [][]bool
	for i, line := range lines {
		runes := []rune(line)
		if width < 0 {
			width = len(runes)
		}
		if len(runes) != width || width == 0 {
			t.Fatalf("QR line %d has %d characters, want every line %d wide", i, len(runes), width)
		}
		top, bottom := make([]bool, width), make([]bool, width)
		for x, r := range runes {
			switch r {
			case ' ':
			case '▀':
				top[x] = true
			case '▄':
				bottom[x] = true
			case '█':
				top[x], bottom[x] = true, true
			default:
				t.Fatalf("QR line %d column %d holds %q, want only half-block characters and spaces", i, x, r)
			}
		}
		grid = append(grid, top, bottom)
	}
	return grid
}

// assertRendersCode checks that text shows exactly code with a quiet zone of at least 4
// light modules on every side.
func assertRendersCode(t *testing.T, text string, code *qr.Code) {
	t.Helper()
	grid := inkGrid(t, text)
	inverted := grid[0][0] // the corner is quiet zone, so light
	dark := func(x, y int) bool { return grid[y][x] != inverted }
	h, w := len(grid), len(grid[0])
	// An odd row count leaves the lower half of the last line as padding: allow it to be
	// uniformly dark when the renderer left it blank under inverted polarity.
	if last := grid[h-1]; inverted && !slicesAny(last) {
		h--
	}
	for oy := 4; oy+code.Size+4 <= h; oy++ {
		for ox := 4; ox+code.Size+4 <= w; ox++ {
			if placed(dark, w, h, ox, oy, code) {
				return
			}
		}
	}
	t.Fatalf("the rendered %dx%d grid does not show the level-M %dx%d matrix of the string with a 4-module quiet zone", w, h, code.Size, code.Size)
}

func slicesAny(row []bool) bool {
	for _, b := range row {
		if b {
			return true
		}
	}
	return false
}

func placed(dark func(x, y int) bool, w, h, ox, oy int, code *qr.Code) bool {
	for y := range h {
		for x := range w {
			if dark(x, y) != code.Black(x-ox, y-oy) {
				return false
			}
		}
	}
	return true
}

func TestF06_A1_qrRendersTheLevelMMatrixWithHalfBlocksAndQuietZone(t *testing.T) {
	for _, v := range loadVectors(t) {
		s := v.branded(t)
		text, err := pairing.QR(s)
		if err != nil {
			t.Fatalf("vector %s: QR: %v", v.Name, err)
		}
		code, err := qr.Encode(s, qr.M)
		if err != nil {
			t.Fatal(err)
		}
		assertRendersCode(t, text, code)
		if strings.Contains(text, s) || strings.Contains(text, v.PairToken) {
			t.Errorf("vector %s: the QR text carries the string itself", v.Name)
		}
	}
}

func TestF06_A1_qrOfALimitSize1024ByteStringFitsASupportedVersion(t *testing.T) {
	s := exactLength(t, 1024)
	code, err := qr.Encode(s, qr.M)
	if err != nil {
		t.Fatalf("rsc.io/qr cannot encode a 1,024-byte pairing string at level M: %v", err)
	}
	if code.Size > 177 {
		t.Fatalf("matrix %d modules wide, above version 40", code.Size)
	}
	text, err := pairing.QR(s)
	if err != nil {
		t.Fatalf("QR of a 1,024-byte pairing string: %v", err)
	}
	assertRendersCode(t, text, code)
}

func TestF06_A1_qrIsDeterministic(t *testing.T) {
	s := loadVectors(t)[0].branded(t)
	a, errA := pairing.QR(s)
	b, errB := pairing.QR(s)
	if errA != nil || errB != nil || a != b {
		t.Fatalf("two renderings of one string differ (errors %v, %v)", errA, errB)
	}
}
