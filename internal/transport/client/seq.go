package client

// Seq dedupes one seq stream that starts at 1: Add is true the first time a seq is
// seen; Last is the highest seq with no gap below it, the resume point. The zero value
// is ready to use; it is not safe for concurrent use.
type Seq struct {
	last  int64
	ahead map[int64]bool // seen above last+1, waiting for the gap to fill
}

// Add records seq and reports whether it is new. Seqs below 1 are never new.
func (s *Seq) Add(seq int64) bool {
	if seq <= s.last || s.ahead[seq] {
		return false
	}
	if seq != s.last+1 {
		if s.ahead == nil {
			s.ahead = map[int64]bool{}
		}
		s.ahead[seq] = true
		return true
	}
	s.last = seq
	for s.ahead[s.last+1] {
		delete(s.ahead, s.last+1)
		s.last++
	}
	return true
}

// Last returns the highest seq with every seq from 1 to it seen.
func (s *Seq) Last() int64 { return s.last }
