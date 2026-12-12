package terminal

import "bytes"

// Scrollback limits (F-09): 10,000 lines or 4 MiB of raw output, whichever is smaller.
const (
	ringMaxLines = 10000
	ringMaxBytes = 4 << 20

	// ringCutSlack is how far past the byte limit a trim looks for a newline to start at;
	// output with no newline in that window is cut at the limit itself.
	ringCutSlack = 64 << 10
)

// ring is the raw scrollback of one terminal. It is not safe for concurrent use; the
// terminal's mutex guards it. The buffer is allocated by the first write, grows only as
// far as the output needs, and is trimmed from the front at a line start.
type ring struct {
	data     []byte // live bytes are data[start:]
	start    int
	newlines int // '\n' bytes in data[start:]
	maxLines int
	maxBytes int
}

func newRing() *ring { return &ring{maxLines: ringMaxLines, maxBytes: ringMaxBytes} }

// lines counts the lines held, a last line without a newline included.
func (r *ring) lines() int {
	n := r.newlines
	if len(r.data) > r.start && r.data[len(r.data)-1] != '\n' {
		n++
	}
	return n
}

// write appends p and trims the front to the limits.
func (r *ring) write(p []byte) {
	if len(p) == 0 {
		return
	}
	if r.start > 0 && len(r.data)+len(p) > cap(r.data) {
		r.compact() // reuse the dead prefix before the buffer grows
	}
	r.data = append(r.data, p...)
	r.newlines += bytes.Count(p, []byte{'\n'})
	for r.lines() > r.maxLines {
		r.dropLine()
	}
	if over := len(r.data) - r.start - r.maxBytes; over > 0 {
		r.cut(r.start + over)
	}
	if r.start > len(r.data)/2 {
		r.compact()
	}
}

// dropLine removes the first line.
func (r *ring) dropLine() {
	i := bytes.IndexByte(r.data[r.start:], '\n')
	if i < 0 {
		r.start = len(r.data)
		return
	}
	r.start += i + 1
	r.newlines--
}

// cut moves the start to the first line start at or after from, looking at most
// ringCutSlack bytes ahead; with no newline in reach it cuts at from, never inside a
// UTF-8 sequence.
func (r *ring) cut(from int) {
	end := min(len(r.data), from+ringCutSlack)
	to := from
	if i := bytes.IndexByte(r.data[from-1:end], '\n'); i >= 0 {
		to = from + i
	} else {
		for to < len(r.data) && r.data[to]&0xC0 == 0x80 {
			to++
		}
	}
	r.newlines -= bytes.Count(r.data[r.start:to], []byte{'\n'})
	r.start = to
}

func (r *ring) compact() {
	n := copy(r.data, r.data[r.start:])
	r.data = r.data[:n]
	r.start = 0
}

// bytes returns a copy of the scrollback.
func (r *ring) bytes() []byte { return bytes.Clone(r.data[r.start:]) }

// release frees the buffer.
func (r *ring) release() { *r = ring{maxLines: r.maxLines, maxBytes: r.maxBytes} }
