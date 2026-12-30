package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

// changesRig compares the first commit with the last one.
func changesRig(t *testing.T) statusRig {
	t.Helper()
	r := newStatusRig(t)
	r.svc.cfg.Changes = func(_ context.Context, _, root string, since *int64) (string, string, string, error) {
		if since != nil {
			return "", "", "", &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: root}
		}
		return r.dir, "first", "HEAD", nil
	}
	return r
}

func (r statusRig) changed() changesReport {
	r.t.Helper()
	res, err := r.svc.changes(context.Background(), statusRequest(r.t, map[string]any{"since_seq": nil}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.(changesReport)
}

func (r statusRig) changedDiff(path string) (all changesDiff, pages int) {
	r.t.Helper()
	for skip := 0; ; pages++ {
		res, err := r.svc.changesDiff(context.Background(), statusRequest(r.t, map[string]any{"since_seq": nil, "path": path, "skip": skip}))
		if err != nil {
			r.t.Fatal(err)
		}
		d := res.(changesDiff)
		if n := jsonSize(d); n > maxGitResult {
			r.t.Fatalf("a page has %d bytes", n)
		}
		all.Binary, all.Truncated = d.Binary, d.Truncated
		for i, h := range d.Hunks {
			if i == 0 && h.Header == "" {
				last := &all.Hunks[len(all.Hunks)-1]
				last.Lines = append(last.Lines, h.Lines...)
				continue
			}
			all.Hunks = append(all.Hunks, h)
		}
		if skip = d.NextSkip; skip == 0 {
			return all, pages + 1
		}
	}
}

func TestF40_1_changesListEveryKind(t *testing.T) {
	r := changesRig(t)
	r.write("keep.txt", "same\n")
	r.write("edit me.txt", "one\ntwo\n")
	r.write("gone.txt", "bye\n")
	r.write("old/name.txt", strings.Repeat("a line that stays\n", 20))
	r.commit()
	r.git("tag", "first")
	r.write("edit me.txt", "one\n2\nthree\n")
	r.write("tab\tand \"quote\".txt", "new\n")
	r.write("pic.bin", "\x00\x01\x02")
	r.git("rm", "-q", "gone.txt")
	r.git("mv", "old/name.txt", "new-name.txt")
	r.commit()
	got := r.changed()
	var list []string
	for _, f := range got.Files {
		old := ""
		if f.OldPath != nil {
			old = " from " + *f.OldPath
		}
		list = append(list, fmt.Sprintf("%s %s%s +%d -%d %v", f.Status, f.Path, old, f.Added, f.Removed, f.Binary))
	}
	slices.Sort(list)
	want := []string{
		"A pic.bin +0 -0 true", "A tab\tand \"quote\".txt +1 -0 false", "D gone.txt +0 -1 false",
		"M edit me.txt +2 -1 false", "R new-name.txt from old/name.txt +0 -0 false",
	}
	if !slices.Equal(list, want) || got.Added != 3 || got.Removed != 2 || got.Truncated || len(got.Base) != 40 {
		t.Errorf("changes = %q, %+v\nwant %q", list, got, want)
	}
	d, _ := r.changedDiff("edit me.txt")
	b, _ := json.Marshal(d.Hunks)
	if string(b) != `[{"header":"@@ -1,2 +1,3 @@","lines":[{"t":" ","s":"one"},{"t":"-","s":"two"},{"t":"+","s":"2"},{"t":"+","s":"three"}]}]` {
		t.Errorf("diff = %s", b)
	}
	if d, _ := r.changedDiff("pic.bin"); !d.Binary || len(d.Hunks) != 0 {
		t.Errorf("a picture: %+v", d)
	}
	if d, _ := r.changedDiff("keep.txt"); len(d.Hunks) != 0 {
		t.Errorf("an unchanged file: %+v", d)
	}
}

func TestF40_aLongDiffComesInPages(t *testing.T) {
	r := changesRig(t)
	r.write("big.txt", "start\n")
	r.commit()
	r.git("tag", "first")
	var b strings.Builder
	for i := range 6000 {
		fmt.Fprintf(&b, "line %d with some text in it\n", i)
	}
	r.write("big.txt", b.String())
	r.commit()
	d, pages := r.changedDiff("big.txt")
	if pages < 3 || len(d.Hunks) != 1 || len(d.Hunks[0].Lines) != 6001 || d.Truncated {
		t.Fatalf("%d pages, %d hunks, truncated %v", pages, len(d.Hunks), d.Truncated)
	}
	for i := range 6000 {
		if want := fmt.Sprintf("line %d with some text in it", i); d.Hunks[0].Lines[i+1].S != want {
			t.Fatalf("line %d is %q", i, d.Hunks[0].Lines[i+1].S)
		}
	}
	r.write("wide.txt", strings.Repeat("x", 100000)+"\n")
	r.commit()
	if d, _ := r.changedDiff("wide.txt"); !d.Truncated || len(d.Hunks) != 1 {
		t.Errorf("a very wide line: %d hunks, truncated %v", len(d.Hunks), d.Truncated)
	}
}

func TestF40_changesRefuseBadPathsAndPassRefusals(t *testing.T) {
	r := changesRig(t)
	r.write("a.txt", "a\n")
	r.commit()
	r.git("tag", "first")
	for _, p := range []string{"../x", "/etc/passwd", "-x"} {
		if _, err := r.svc.changesDiff(context.Background(), statusRequest(t, map[string]any{"path": p})); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
	if d, _ := r.changedDiff(".git/config"); len(d.Hunks) != 0 {
		t.Error("the configuration of the repository was shown")
	}
	if _, err := r.svc.changes(context.Background(), statusRequest(t, map[string]any{"since_seq": 3})); err == nil {
		t.Error("a refusal of the session service was lost")
	}
}
