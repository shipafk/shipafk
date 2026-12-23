package feature_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

func logTo(b *bytes.Buffer) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

func TestF05_B_featureNewKnownUnknownDuplicates(t *testing.T) {
	var buf bytes.Buffer
	s := feature.New([]string{"sessions", " git ", "git", "no-such-switch", "no-such-switch", "sessions", ""}, logTo(&buf))

	if !s.On(feature.Git) || !s.On(feature.Sessions) {
		t.Errorf("git on = %v, sessions on = %v; want both on", s.On(feature.Git), s.On(feature.Sessions))
	}
	if s.On(feature.Landing) {
		t.Error("landing is on although it was not named")
	}
	if s.On(feature.Key("no-such-switch")) {
		t.Error("an unknown name turned a switch on")
	}
	if got, want := s.Names(), []string{"git", "sessions"}; !slices.Equal(got, want) {
		t.Errorf("Names = %v, want %v (sorted, no duplicates)", got, want)
	}
	logs := buf.String()
	if n := strings.Count(logs, "\n"); n != 1 {
		t.Fatalf("%d log lines, want exactly 1 for the unknown name: %q", n, logs)
	}
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "no-such-switch") {
		t.Errorf("log line = %q, want a warning that names the unknown switch", logs)
	}
}

func TestF05_B_featureNothingOnByDefault(t *testing.T) {
	s := feature.New(nil, nil)
	for _, k := range feature.Known() {
		if s.On(k) {
			t.Errorf("%s is on in an empty set", k)
		}
	}
	if got := s.Names(); got == nil || len(got) != 0 {
		t.Errorf("Names = %#v, want an empty, non-nil list", got)
	}
}

func TestF05_B_featureEveryKnownNameTurnsOn(t *testing.T) {
	var names []string
	for _, k := range feature.Known() {
		names = append(names, string(k))
	}
	var buf bytes.Buffer
	s := feature.New(names, logTo(&buf))
	for _, k := range feature.Known() {
		if !s.On(k) {
			t.Errorf("%s is off although it was named", k)
		}
	}
	if buf.Len() != 0 {
		t.Errorf("known names were logged: %q", buf.String())
	}
}

func TestF05_B_featureWrapOffAnswersUnavailable(t *testing.T) {
	calls := 0
	h := feature.New(nil, nil).Wrap(feature.Git, func(context.Context, *rpc.Request) (any, error) {
		calls++
		return "ran", nil
	})
	got, err := h(context.Background(), &rpc.Request{})
	var re *rpc.Error
	if !errors.As(err, &re) {
		t.Fatalf("error = %v, want an *rpc.Error", err)
	}
	if re.Code != -32000 || re.DataCode != "unavailable" || re.Message != "This feature is turned off on this server." {
		t.Errorf("error = %+v, want -32000 unavailable with the switched-off message", re)
	}
	if got != nil {
		t.Errorf("result = %v, want none", got)
	}
	if calls != 0 {
		t.Errorf("the handler ran %d times with its switch off", calls)
	}
}

func TestF05_B_featureWrapOnReturnsHandlerResult(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	h := feature.New([]string{"git"}, nil).Wrap(feature.Git, func(context.Context, *rpc.Request) (any, error) {
		calls++
		return "ran", boom
	})
	got, err := h(context.Background(), &rpc.Request{})
	if got != "ran" || !errors.Is(err, boom) || calls != 1 {
		t.Errorf("handler answered (%v, %v) after %d calls, want its own result and error once", got, err, calls)
	}
}
