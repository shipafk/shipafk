package status_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/status"
)

type relayUpAt time.Time

func (r relayUpAt) RelayUp() (time.Time, bool) { return time.Time(r), !time.Time(r).IsZero() }

func TestF05_linkWordsSayWhetherTheRelayReachesTheServer(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		up   time.Time
		want string
	}{
		{time.Time{}, status.NotConnected},
		{now.Add(-20 * time.Second), "connected"},
		{now.Add(-31*time.Minute - 5*time.Second), "connected 31m"},
		{now.Add(-10 * time.Minute), "connected 10m"},
		{now.Add(-26 * time.Hour), "connected 26h0m"},
	} {
		if got := status.LinkWords(relayUpAt(c.up), now); got != c.want {
			t.Errorf("up since %v: %q, want %q", c.up, got, c.want)
		}
	}
}

func TestF05_sessionWordsCountOnlyWhatRuns(t *testing.T) {
	if got := status.SessionWords(map[string]int{"ended": 4, "failed": 1}); got != "" {
		t.Errorf("ended sessions only: %q, want nothing", got)
	}
	got := status.SessionWords(map[string]int{"awaiting_approval": 1, "working": 2, "ended": 3})
	if want := "2 working, 1 awaiting approval"; got != want {
		t.Errorf("sessions: %q, want %q", got, want)
	}
}

func TestF05_renderShowsTheLinkBesideTheRelay(t *testing.T) {
	var with, without bytes.Buffer
	status.Render(&with, status.Report{Relay: "wss://relay.example.invalid", Link: status.NotConnected})
	if want := "link     relay wss://relay.example.invalid  not connected\n"; !strings.Contains(with.String(), want) {
		t.Errorf("no line %q in:\n%s", want, with.String())
	}
	status.Render(&without, status.Report{Link: status.NotConnected})
	if want := "link     none\n"; !strings.Contains(without.String(), want) {
		t.Errorf("no line %q in:\n%s", want, without.String())
	}
}
