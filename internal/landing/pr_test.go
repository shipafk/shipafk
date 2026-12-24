package landing

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

func prCode(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

func TestF20_PullEntriesAreTheOpenOnesByProject(t *testing.T) {
	h := newWorkerRig(t)
	h.project("p2")
	h.put("l3", "p2", StatePROpen)
	h.put("l2", "p1", StatePROpen)
	h.put("l1", "p1", StatePROpen)
	h.put("l4", "p1", StateLanded)
	h.put("l5", "p1", StateNeedsAttention)
	h.put("l6", "p2", StateQueued)

	list, err := h.s.PullEntries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range list {
		ids = append(ids, l.ID)
	}
	if want := []string{"l1", "l2", "l3"}; !slices.Equal(ids, want) {
		t.Errorf("got %v, want %v", ids, want)
	}
}

func TestF20_SetPRNumber(t *testing.T) {
	h := newWorkerRig(t)
	h.put("l1", "p1", StateRebasing)
	ctx := context.Background()

	if err := h.s.SetPRNumber(ctx, "l1", 7); err != nil {
		t.Fatal(err)
	}
	if got := h.get("l1").PRNumber; got != 7 {
		t.Errorf("the number is %d", got)
	}
	if err := h.s.SetPRNumber(ctx, "other", 7); prCode(err) != "not_found" {
		t.Errorf("unknown entry: %v", err)
	}
	for _, number := range []int{0, -1} {
		if err := h.s.SetPRNumber(ctx, "l1", number); err == nil {
			t.Errorf("number %d was stored", number)
		}
	}
	if got := h.get("l1").PRNumber; got != 7 {
		t.Errorf("the number is now %d", got)
	}
}

func TestF20_FinishPullLandedIsAnnouncedAndRecorded(t *testing.T) {
	h := newWorkerRig(t)
	h.put("l1", "p1", StatePROpen)
	var landed []string
	h.s.OnLanded(func(_ context.Context, l Landing) { landed = append(landed, l.ID) })
	ctx := context.Background()

	if err := h.s.FinishPull(ctx, "l1", StateLanded, Detail{}); err != nil {
		t.Fatal(err)
	}
	if err := h.s.FinishPull(ctx, "l1", StateLanded, Detail{}); prCode(err) != "conflict" {
		t.Errorf("a second finish: %v", err)
	}
	if got := h.get("l1").State; got != StateLanded {
		t.Errorf("the state is %q", got)
	}
	if got := h.notes.of("l1"); !slices.Equal(got, []string{StateLanded}) {
		t.Errorf("announced %v", got)
	}
	if entries := h.audit.all(); len(entries) != 1 || entries[0].Action != "landing.landed" || entries[0].Target != "l1" {
		t.Errorf("audit entries are %+v", entries)
	}
	if !slices.Equal(landed, []string{"l1"}) {
		t.Errorf("OnLanded was called for %v", landed)
	}
}

func TestF20_FinishPullCancelledIsNotRecordedAsLanded(t *testing.T) {
	h := newWorkerRig(t)
	h.put("l1", "p1", StatePROpen)
	calls := 0
	h.s.OnLanded(func(context.Context, Landing) { calls++ })

	if err := h.s.FinishPull(context.Background(), "l1", StateCancelled, Detail{Reason: "closed"}); err != nil {
		t.Fatal(err)
	}
	if l := h.get("l1"); l.State != StateCancelled || l.Detail.Reason != "closed" {
		t.Errorf("the entry is %+v", l)
	}
	if got := h.notes.of("l1"); !slices.Equal(got, []string{StateCancelled}) {
		t.Errorf("announced %v", got)
	}
	if len(h.audit.all()) != 0 || calls != 0 {
		t.Error("a cancelled entry was treated as landed")
	}
}

func TestF20_FinishPullRefusals(t *testing.T) {
	h := newWorkerRig(t)
	h.put("l1", "p1", StatePROpen)
	ctx := context.Background()
	for _, to := range []string{StateQueued, StateRebasing, StateChecking, StatePushing, StatePROpen, StateNeedsAttention} {
		if err := h.s.FinishPull(ctx, "l1", to, Detail{}); err == nil {
			t.Errorf("%s was accepted", to)
		}
	}
	if got := h.get("l1").State; got != StatePROpen {
		t.Errorf("the state is %q", got)
	}

	h.put("l2", "p1", StateRebasing)
	if err := h.s.FinishPull(ctx, "l2", StateCancelled, Detail{}); prCode(err) != "conflict" {
		t.Errorf("an entry that is not open: %v", err)
	}
	if got := h.get("l2").State; got != StateRebasing {
		t.Errorf("the state is %q", got)
	}
}
