package session

import (
	"encoding/json"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

const (
	maxDiffLine = 2000 // bytes of one line of a diff in a row

	// maxAnyPayload is above every payload that cutting a field leaves, and far enough under
	// one frame for the envelope and for text that is escaped once more.
	maxAnyPayload = 56 << 10
)

type cutLine struct {
	T string `json:"t"`
	S string `json:"s"`
}

type cutHunk struct {
	Header string    `json:"header"`
	Lines  []cutLine `json:"lines"`
}

type cutDiff struct {
	Path  string    `json:"path"`
	Hunks []cutHunk `json:"hunks"`
}

// cutDiffOf shortens the diff of a finished tool at a line, so that the payload fits a row,
// and writes the whole diff to a blob first. Everything else is returned as it is.
func (s *Service) cutDiffOf(id string, seq int64, ev agent.Event) (json.RawMessage, error) {
	if ev.Kind != "tool_finished" || len(ev.Payload) <= maxEventPayload {
		return ev.Payload, nil
	}
	var raw map[string]json.RawMessage
	var diff *cutDiff
	if json.Unmarshal(ev.Payload, &raw) != nil || json.Unmarshal(raw["diff"], &diff) != nil || diff == nil {
		return ev.Payload, nil
	}
	room := max(maxEventPayload-(len(ev.Payload)-len(raw["diff"]))-256-len(diff.Path), 1<<10)
	short := cutDiff{Path: diff.Path, Hunks: []cutHunk{}}
	cut := false
	size := func(v any) int {
		b, _ := json.Marshal(v)
		return len(b) + 1
	}
scan:
	for _, h := range diff.Hunks {
		next := cutHunk{Header: h.Header, Lines: []cutLine{}}
		if room -= size(next); room < 0 {
			cut = true
			break
		}
		short.Hunks = append(short.Hunks, next)
		for _, l := range h.Lines {
			if len(l.S) > maxDiffLine {
				l.S, cut = shortenStrings(l.S, maxDiffLine).(string), true
			}
			if room -= size(l); room < 0 {
				cut = true
				break scan
			}
			last := &short.Hunks[len(short.Hunks)-1]
			last.Lines = append(last.Lines, l)
		}
	}
	if !cut {
		return ev.Payload, nil
	}
	if err := s.writeBlob(id, seq, "diff", raw["diff"]); err != nil {
		return nil, err
	}
	b, err := json.Marshal(short)
	if err != nil {
		return nil, errEventPayload
	}
	raw["diff"], raw["diff_truncated"] = b, json.RawMessage("true")
	out, err := json.Marshal(raw)
	if err != nil {
		return nil, errEventPayload
	}
	return out, nil
}

// fitFrame shortens the longest texts of a payload that is still too large to be sent, so
// that no event is ever dropped for its size.
func fitFrame(payload json.RawMessage) json.RawMessage {
	if len(payload) <= maxAnyPayload {
		return payload
	}
	d := json.NewDecoder(strings.NewReader(string(payload)))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return payload
	}
	best := payload
	for low, high := 0, longestString(v); low <= high; {
		mid := low + (high-low)/2
		b, err := json.Marshal(shortenStrings(v, mid))
		if err != nil {
			return payload
		}
		if len(b) <= maxAnyPayload {
			best, low = b, mid+1
		} else {
			high = mid - 1
		}
	}
	return best
}
