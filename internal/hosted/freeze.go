package hosted

import (
	"context"
	"os"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
)

// EnvAwakeFile is the variable of a machine that freezes an idle server instead of stopping
// it. It names the file whose time the server renews while it is needed. The image looks at
// that time and keeps the machine awake.
const EnvAwakeFile = brand.EnvPrefix + "AWAKE_FILE"

// AwakeFile is the path in EnvAwakeFile; "" on every other machine.
func AwakeFile() string { return os.Getenv(EnvAwakeFile) }

// TouchAwake renews the time of the file at path, which the image has made.
func TouchAwake(path string) error {
	now := time.Now()
	return os.Chtimes(path, now, now)
}

const (
	thawLook = time.Second
	// thawJump is more than a correction of the clock moves it.
	thawJump = 3 * time.Second
)

// WatchThaw calls thawed each time the machine went on after it was frozen, until ctx ends.
// While a machine is frozen its monotonic clock stands still and the wall clock does not, so
// the connections of the server are dead without any of its timers having seen it.
func WatchThaw(ctx context.Context, thawed func()) {
	tick := time.NewTicker(thawLook)
	defer tick.Stop()
	start := time.Now()
	watchThaw(ctx, tick.C, func() (time.Time, time.Duration) {
		now := time.Now()
		return now.Round(0), now.Sub(start) // Round strips the monotonic reading, Sub uses it
	}, thawed)
}

// watchThaw compares at each tick how far the two clocks of now have moved: the wall clock
// and the time that the machine has run.
func watchThaw(ctx context.Context, tick <-chan time.Time, now func() (wall time.Time, ran time.Duration), thawed func()) {
	wall, ran := now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
		nextWall, nextRan := now()
		if nextWall.Sub(wall)-(nextRan-ran) > thawJump {
			thawed()
		}
		wall, ran = nextWall, nextRan
	}
}
