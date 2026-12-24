package pairing_test

import (
	"encoding/json"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/pairing"
	"github.com/shipafk/shipafk/internal/testkit"
)

// FuzzPairing parses any string. A rejected one gives nothing back; an accepted one has
// everything PROTOCOL 2.5 requires, and building it again gives a string that parses to
// the same values.
func FuzzPairing(f *testing.F) {
	var file struct {
		Vectors []pairingVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(f, "pairing.json"), &file); err != nil || len(file.Vectors) == 0 {
		f.Fatalf("pairing.json: %d vectors (%v)", len(file.Vectors), err)
	}
	for _, v := range file.Vectors {
		s := brand.URLScheme + "://" + strings.TrimPrefix(v.URI, v.Scheme+"://")
		f.Add(s)
		f.Add(s[:len(s)-1])
		f.Add(s + "&future=1")
		f.Add(s + "&relay=")
		f.Add(s + "&direct=")
		f.Add(s + "&name=%zz")
		f.Add(s + "#f")
		f.Add(s + "&future=" + strings.Repeat("a", 1024))
		f.Add(strings.Replace(s, "&name=", "&name=%00%FF", 1))
		f.Add(strings.Replace(s, "&noise=", "&noise=%41", 1))
	}
	f.Add("")
	f.Add(brand.URLScheme + "://pair?")
	f.Add(brand.URLScheme + "://pair?" + strings.Repeat("&", 1000))

	token := regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}\.[a-z2-7]{26}$`)
	f.Fuzz(func(t *testing.T, s string) {
		defer time.AfterFunc(30*time.Second, func() { panic("fuzz: Parse did not return") }).Stop()

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		info, err := pairing.Parse(s)
		runtime.ReadMemStats(&after)
		if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(16<<20)+256*uint64(len(s)); got > limit {
			t.Errorf("an input of %d bytes allocated %d bytes, limit %d", len(s), got, limit)
		}

		if err != nil {
			if !reflect.DeepEqual(info, pairing.Info{}) {
				t.Fatal("a rejected string still returned values")
			}
			return
		}
		if len(s) > 1024 || !strings.HasPrefix(s, brand.URLScheme+"://pair?") {
			t.Fatalf("accepted a string of %d bytes that is too long or is not this product's", len(s))
		}
		if len(info.Noise) != 32 || len(info.Sign) != 32 || !token.MatchString(info.Token) {
			t.Fatalf("accepted keys of %d and %d bytes and a token of %d", len(info.Noise), len(info.Sign), len(info.Token))
		}
		if len(info.Relays) == 0 && info.Direct == "" {
			t.Fatal("accepted a string with neither a relay nor a direct endpoint")
		}
		// Building escapes every byte that needs it, so the result may pass the size limit.
		again, err := pairing.URI(info.Token, info.Noise, info.Sign, info.Name, info.Relays, info.Direct)
		if err != nil {
			return
		}
		back, err := pairing.Parse(again)
		if err != nil || !reflect.DeepEqual(back, info) {
			t.Fatalf("the rebuilt string of %d bytes does not parse to the same values (err %v)", len(again), err)
		}
	})
}
