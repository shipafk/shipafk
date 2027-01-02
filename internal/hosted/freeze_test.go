package hosted

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestF32_aFreezeIsSeenInTheTwoClocks(t *testing.T) {
	for name, tc := range map[string]struct {
		wall, ran time.Duration // how far each clock moves between two looks
		thawed    bool
	}{
		"nothing happened":             {wall: time.Second, ran: time.Second},
		"the machine was busy":         {wall: 9 * time.Second, ran: 9 * time.Second},
		"the clock was corrected":      {wall: 3 * time.Second, ran: time.Second},
		"the clock was set back":       {wall: -time.Hour, ran: time.Second},
		"frozen for a short time":      {wall: 5 * time.Second, ran: time.Second, thawed: true},
		"frozen for a day and a night": {wall: 24 * time.Hour, ran: time.Second, thawed: true},
	} {
		t.Run(name, func(t *testing.T) {
			wall, ran := time.Unix(1765000000, 0), time.Duration(0)
			moves := [][2]time.Duration{{}, {time.Second, time.Second}, {tc.wall, tc.ran}, {time.Second, time.Second}}
			tick, seen := make(chan time.Time, len(moves)), 0
			for range moves[1:] {
				tick <- time.Time{}
			}
			ctx, cancel := context.WithCancel(t.Context())
			watchThaw(ctx, tick, func() (time.Time, time.Duration) {
				wall, ran = wall.Add(moves[0][0]), ran+moves[0][1]
				if moves = moves[1:]; len(moves) == 0 {
					cancel() // every tick is used up, so nothing but the end is left to wait for
				}
				return wall, ran
			}, func() { seen++ })
			if want := map[bool]int{true: 1}[tc.thawed]; seen != want {
				t.Errorf("seen %d times, want %d", seen, want)
			}
		})
	}
}

func TestF32_theAwakeFileGetsTheTimeOfNow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "awake")
	if err := TouchAwake(path); err == nil {
		t.Error("a file that the image did not make was touched")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := TouchAwake(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(info.ModTime()); age > time.Minute || age < -time.Minute {
		t.Errorf("the file is %v old", age)
	}
}
