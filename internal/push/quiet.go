package push

import (
	"time"
	_ "time/tzdata" // Windows has no zoneinfo database: IANA zone names must resolve without one.
)

// Categories are the eight per-device notification toggles (notify_settings.categories).
type Categories struct {
	Approval   bool `json:"approval"`
	NeedsInput bool `json:"needs_input"`
	Finished   bool `json:"finished"`
	Failed     bool `json:"failed"`
	Landing    bool `json:"landing"`
	Action     bool `json:"action"`
	AgentAuth  bool `json:"agent_auth"`
	Member     bool `json:"member"`
}

// on reports whether the toggle of category is on; an unknown category is off.
func (c Categories) on(category string) bool {
	switch category {
	case "approval":
		return c.Approval
	case "needs_input":
		return c.NeedsInput
	case "finished":
		return c.Finished
	case "failed":
		return c.Failed
	case "landing":
		return c.Landing
	case "action":
		return c.Action
	case "agent_auth":
		return c.AgentAuth
	case "member":
		return c.Member
	}
	return false
}

// Quiet is a quiet-hours window in local HH:MM times of the settings' tz.
type Quiet struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// minutes is the window as minutes after local midnight; ok is false for a malformed time.
func (q Quiet) minutes() (from, to int, ok bool) {
	from, ok1 := hhmm(q.From)
	to, ok2 := hhmm(q.To)
	return from, to, ok1 && ok2
}

// hhmm reads "HH:MM" (24-hour, two digits each) as minutes after midnight.
func hhmm(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	d := func(i int) int { return int(s[i] - '0') }
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	h, m := d(0)*10+d(1), d(3)*10+d(4)
	return h*60 + m, h < 24 && m < 60
}

// Suppressed reports whether a push of category must not reach a device with these
// settings at now: the category toggle is off, or now is inside the quiet window and the
// category is not approval. The window is [from, to) on the wall clock of the settings' tz
// (so a DST day follows the zone), crosses midnight when from is after to, and does not
// exist when from equals to or quiet is null. An unset tz is the server default, the zone
// of now. An unknown category is suppressed.
func Suppressed(s Settings, category string, now time.Time) bool {
	if !s.Categories.on(category) {
		return true
	}
	if category == "approval" || s.Quiet == nil {
		return false
	}
	from, to, ok := s.Quiet.minutes()
	if !ok || from == to {
		return false
	}
	loc := now.Location()
	if s.TZ != "" {
		if l, err := time.LoadLocation(s.TZ); err == nil {
			loc = l
		}
	}
	t := now.In(loc)
	m := t.Hour()*60 + t.Minute()
	if from < to {
		return from <= m && m < to
	}
	return m >= from || m < to
}
