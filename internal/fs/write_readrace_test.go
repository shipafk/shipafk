package fs_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// fs.read of a file that saves keep replacing by atomic rename answers the old or the new
// file, never an error: for a Viewer too, whose read also checks the file the name resolves
// to (FS-SECRETS) and must not take a rename-over for a symlink alias.
func TestF11_B_readDuringSavesSeesOldOrNewNeverError(t *testing.T) {
	const saves, base = 300, 1000
	x := newWenv(t)
	etag := etagOf(t, x.ok("alice", "fs.write", wp("doc.txt", strings.Repeat("a", base), nil)))

	stop := make(chan struct{})
	var bad []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, who := range []string{"vera", "vera", "alice"} {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				a := x.serve(who, "fs.read", pp("doc.txt"))
				var v struct {
					Content string `json:"content"`
				}
				problem := ""
				switch {
				case a.Error != nil:
					problem = who + " got " + a.Error.Data.Code
				case json.Unmarshal(a.Result, &v) != nil:
					problem = who + " got an unreadable result"
				case len(v.Content) < base || len(v.Content) > base+saves || strings.Count(v.Content, v.Content[:1]) != len(v.Content):
					problem = fmt.Sprintf("%s got %d bytes not of one save", who, len(v.Content))
				}
				if problem != "" {
					mu.Lock()
					bad = append(bad, problem)
					mu.Unlock()
				}
			}
		})
	}
	for i := 1; i <= saves; i++ {
		content := strings.Repeat(string(rune('a'+i%26)), base+i)
		etag = etagOf(t, x.ok("alice", "fs.write", wp("doc.txt", content, etag)))
	}
	close(stop)
	wg.Wait()
	if len(bad) > 0 {
		t.Errorf("fs.read failed %d times while saves replaced the file (first: %s)", len(bad), bad[0])
	}
}
