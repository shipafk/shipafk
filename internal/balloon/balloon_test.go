package balloon

import (
	"errors"
	"os"
	"testing"
)

func TestF33_onlyAHostedMachineCountsWhatItLent(t *testing.T) {
	page := uint64(os.Getpagesize())
	for _, tt := range []struct {
		name, env, vmstat string
		want              uint64
	}{
		{"lent", "/run/awake", "nr_free_pages 5\nballoon_inflate 1000\nballoon_deflate 400\nballoon_migrate 7\n", 600 * page},
		{"all came back", "/run/awake", "balloon_inflate 1000\nballoon_deflate 1000\n", 0},
		{"no balloon", "/run/awake", "nr_free_pages 5\n", 0},
		{"more came back than was taken", "/run/awake", "balloon_inflate 1\nballoon_deflate 2\n", 0},
		{"not a number", "/run/awake", "balloon_inflate 1000\nballoon_deflate many\n", 0},
		{"a server of one's own", "", "balloon_inflate 1000\nballoon_deflate 400\n", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvAwakeFile, tt.env)
			got := Lent(func(path string) ([]byte, error) {
				if path != "/proc/vmstat" {
					return nil, errors.New("another file")
				}
				return []byte(tt.vmstat), nil
			})
			if got != tt.want {
				t.Errorf("Lent = %d, want %d", got, tt.want)
			}
		})
	}
	t.Setenv(EnvAwakeFile, "/run/awake")
	if got := Lent(func(string) ([]byte, error) { return nil, os.ErrNotExist }); got != 0 {
		t.Errorf("without the file: %d", got)
	}
}
