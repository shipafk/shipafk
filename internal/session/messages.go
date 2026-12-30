// The agent's messages. It reports each one in pieces while it writes (assistant_delta),
// which are sent on and not stored, and the last one of a turn once more at its end. Here
// the pieces are put together, so that every message of a turn is stored, each once.
package session

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
)

const (
	kindMessage = "assistant_message"

	// maxMessagePart is how much of a message one event holds. A longer message becomes
	// several events, so that none is ever over one frame.
	maxMessagePart = 24 << 10
	maxOpenPieces  = 1 << 20 // bytes of unfinished messages kept for one session
)

// turnMessages is what the messages of the present turn have said so far. It belongs to one
// run and is guarded by the session's turn of hook calls.
type turnMessages struct {
	open   map[string]*openMessage // by message id
	size   int
	stored []string // the whole texts that were stored in this turn
	before string   // the last one of the turn before
}

type openMessage struct {
	pieces map[int]string // by index: they can arrive out of order
	last   int            // the index of the final piece, or -1
}

type messagePayload struct {
	Text      string `json:"text"`
	MessageID string `json:"message_id,omitempty"`
}

// messagesOf turns the events of one hook call into what is stored and sent: the pieces as
// they are, followed by the whole message when its last piece has come, and the message at
// the end of a turn only when it is not stored yet.
func (t *turnMessages) messagesOf(events []agent.Event) []agent.Event {
	var out []agent.Event
	for _, ev := range events {
		switch ev.Kind {
		case kindDelta:
			out = append(out, ev)
			if text, id, whole := t.piece(ev.Payload); whole && t.isNew(text, false) {
				out = append(out, messageEvents(ev, text, id)...)
			}
		case kindMessage:
			var p messagePayload
			if json.Unmarshal(ev.Payload, &p) != nil {
				out = append(out, ev)
			} else if t.isNew(p.Text, true) {
				out = append(out, messageEvents(ev, p.Text, p.MessageID)...)
			}
		case "user_prompt":
			t.begin()
			out = append(out, ev)
		default:
			out = append(out, ev)
		}
	}
	return out
}

// begin starts a turn. The pieces stay: a queued prompt comes in the middle of a message.
func (t *turnMessages) begin() {
	if n := len(t.stored); n > 0 {
		t.before = t.stored[n-1]
	}
	t.stored = nil
}

// piece keeps one piece and returns the whole message with its last missing piece.
func (t *turnMessages) piece(payload json.RawMessage) (text, id string, whole bool) {
	var p struct {
		MessageID string `json:"message_id"`
		Index     int    `json:"index"`
		Final     bool   `json:"final"`
		Text      string `json:"text"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Index < 0 {
		return "", "", false
	}
	if t.open == nil {
		t.open = map[string]*openMessage{}
	}
	m := t.open[p.MessageID]
	if m == nil {
		m = &openMessage{pieces: map[int]string{}, last: -1}
		t.open[p.MessageID] = m
	}
	if _, again := m.pieces[p.Index]; !again {
		m.pieces[p.Index] = p.Text
		t.size += len(p.Text)
	}
	if p.Final {
		m.last = p.Index
	}
	if t.size > maxOpenPieces {
		t.open, t.size = nil, 0 // the end of the turn still brings the last message
		return "", "", false
	}
	if m.last < 0 || len(m.pieces) <= m.last {
		return "", "", false
	}
	var b strings.Builder
	for i := range m.last + 1 {
		part, ok := m.pieces[i]
		if !ok {
			return "", "", false
		}
		b.WriteString(part)
	}
	for _, part := range m.pieces {
		t.size -= len(part)
	}
	delete(t.open, p.MessageID)
	return b.String(), p.MessageID, true
}

// isNew says whether a message is not stored yet, and remembers it. The last pieces of a
// message can come after the end of its turn, even after the next prompt. An equal answer in
// the next turn is still stored: the end of that turn brings it.
func (t *turnMessages) isNew(text string, atEnd bool) bool {
	text = strings.TrimSpace(text)
	if text == "" || slices.Contains(t.stored, text) || !atEnd && text == t.before {
		return false
	}
	t.stored = append(t.stored, text)
	return true
}

func messageEvents(from agent.Event, text, id string) []agent.Event {
	var out []agent.Event
	for _, part := range splitMessage(text, maxMessagePart) {
		payload, err := json.Marshal(messagePayload{Text: part, MessageID: id})
		if err != nil {
			continue
		}
		ev := from
		ev.Kind, ev.Payload = kindMessage, payload
		out = append(out, ev)
	}
	return out
}

// splitMessage cuts a long text into parts of at most limit bytes, at a blank line when
// there is one, else at a line, else anywhere. A code block that is cut is closed and opened
// again, so that each part is formatted text of its own.
func splitMessage(text string, limit int) []string {
	var parts []string
	fence := "" // the line that opened the code block the text is in
	for len(fence)+len(text) > limit {
		room := limit - len(fence) - 8 // for the closing fence
		head := text[:room]
		at := strings.LastIndex(head, "\n\n")
		if at < limit/2 {
			at = strings.LastIndexByte(head, '\n')
		}
		if at <= 0 {
			at = room
			for at > 0 && !utf8.RuneStart(text[at]) {
				at--
			}
		}
		part := fence + text[:at]
		fence = openFence(part)
		if fence != "" {
			part += "\n" + fenceMark(fence)
			fence += "\n"
		}
		parts = append(parts, part)
		text = strings.TrimPrefix(text[at:], "\n")
	}
	if strings.TrimSpace(text) != "" {
		parts = append(parts, fence+text)
	}
	return parts
}

// openFence is the line that opened the code block that text ends in, or "".
func openFence(text string) string {
	open := ""
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) > 3 {
			continue
		}
		mark := fenceMark(trimmed)
		switch {
		case mark == "":
		case open == "":
			open = trimmed
		case strings.HasPrefix(mark, fenceMark(open)) && strings.TrimSpace(trimmed) == mark:
			open = ""
		}
	}
	if len(open) > 200 {
		return fenceMark(open)
	}
	return open
}

// fenceMark is the run of three or more backticks or tildes a line starts with, or "".
func fenceMark(line string) string {
	for _, c := range "`~" {
		n := len(line) - len(strings.TrimLeft(line, string(c)))
		if n >= 3 {
			return line[:n]
		}
	}
	return ""
}
