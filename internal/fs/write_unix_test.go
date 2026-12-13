//go:build !windows

package fs_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	ofs "github.com/shipafk/shipafk/internal/fs"
)

func chmod(t *testing.T, p string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func modeIs(t *testing.T, p string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", filepath.Base(p), err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != want {
		t.Errorf("%s: mode %v, want a regular file with %v", filepath.Base(p), fi.Mode(), want)
	}
}

// stage begins an upload of content at path and hands it its bytes; "" when begin fails.
func (x *wenv) stage(path, content string, ifMatch any) (string, answer) {
	x.t.Helper()
	a := x.call("alice", "fs.write.begin", bp(path, len(content), ifMatch))
	if a.Error != nil {
		return "", a
	}
	var br struct {
		Upload string `json:"upload"`
	}
	decode(x.t, a.Result, &br)
	if err := x.wr.ReceiveUpload(context.Background(), br.Upload, strings.NewReader(content)); err != nil {
		x.t.Fatalf("ReceiveUpload: %v", err)
	}
	return br.Upload, a
}

func (x *wenv) commit(path, upload string, ifMatch any) answer {
	x.t.Helper()
	return x.call("alice", "fs.write", map[string]any{"project_id": projA, "root": "main", "path": path, "upload": upload, "if_match": ifMatch})
}

// commitUpload saves content at path through fs.write.begin, ReceiveUpload and fs.write.
func (x *wenv) commitUpload(path, content string, ifMatch any) answer {
	x.t.Helper()
	up, a := x.stage(path, content, ifMatch)
	if up == "" {
		return a
	}
	return x.commit(path, up, ifMatch)
}

// rootSnapshot is snapshot of the fixture without the data directory, where upload
// staging may live.
func rootSnapshot(t *testing.T, x *wenv) map[string]string {
	t.Helper()
	s := snapshot(t, x.base)
	for k := range s {
		if k == "data" || strings.HasPrefix(k, "data"+string(filepath.Separator)) {
			delete(s, k)
		}
	}
	return s
}

// The saved bytes match and the mode bits are unchanged, inline and through an upload,
// whatever the umask (0666 and 0751 survive a 022 umask only if the mode is set, not
// requested at create).
func TestF11_A1_saveKeepsBytesAndMode(t *testing.T) {
	for _, mode := range []fs.FileMode{0o600, 0o640, 0o666, 0o700, 0o751, 0o755} {
		for _, via := range []string{"inline", "upload"} {
			t.Run(fmt.Sprintf("%o-%s", mode, via), func(t *testing.T) {
				x := newWenv(t)
				doc := filepath.Join(x.main, "doc.sh")
				write(t, doc, "#!/bin/sh\necho old\n")
				chmod(t, doc, mode)
				content := "#!/bin/sh\r\necho éè new\n\x00tail"
				if via == "inline" {
					content = "#!/bin/sh\r\necho éè new\ntail"
				}
				var a answer
				if via == "inline" {
					a = x.call("alice", "fs.write", wp("doc.sh", content, diskEtag(t, doc)))
				} else {
					a = x.commitUpload("doc.sh", content, diskEtag(t, doc))
				}
				if a.Error != nil {
					t.Fatalf("save: %q", a.Error.Data.Code)
				}
				fileIs(t, doc, content)
				modeIs(t, doc, mode)
				// A second save keeps the mode as well.
				x.ok("alice", "fs.write", wp("doc.sh", "again", diskEtag(t, doc)))
				fileIs(t, doc, "again")
				modeIs(t, doc, mode)
			})
		}
	}
}

// No partial file on a failure at any step of a save, over an existing file and for a
// new one, inline and through an upload: the target keeps its bytes and mode (or stays
// absent) and no temporary file is left in the folder or anywhere else.
func TestF11_B_noPartialFileOnInjectedFailureAtEveryStep(t *testing.T) {
	for _, existing := range []bool{true, false} {
		steps := []string{"temp-create", "temp-write", "temp-sync", "rename"}
		if existing {
			steps = []string{"temp-create", "temp-write", "temp-sync", "temp-chmod", "rename"}
		}
		for _, via := range []string{"inline", "upload"} {
			for _, step := range steps {
				t.Run(fmt.Sprintf("existing=%v/%s/%s", existing, via, step), func(t *testing.T) {
					x := newWenv(t)
					doc := filepath.Join(x.main, "sub", "doc.txt")
					mkdir(t, filepath.Dir(doc))
					var ifMatch any
					if existing {
						write(t, doc, "old bytes\n")
						chmod(t, doc, 0o640)
						ifMatch = diskEtag(t, doc)
					}
					content := strings.Repeat("new bytes ", 5000)
					var up string
					if via == "upload" {
						var a answer
						if up, a = x.stage("sub/doc.txt", content, ifMatch); up == "" {
							t.Fatalf("fs.write.begin: %q", a.Error.Data.Code)
						}
					}
					before := rootSnapshot(t, x)
					var mu sync.Mutex
					var seen []string
					ofs.SetFault(x.wr, func(s string) error {
						mu.Lock()
						defer mu.Unlock()
						seen = append(seen, s)
						if s == step {
							return errors.New("injected fault")
						}
						return nil
					})
					var a answer
					if via == "inline" {
						a = x.call("alice", "fs.write", wp("sub/doc.txt", content, ifMatch))
					} else {
						a = x.commit("sub/doc.txt", up, ifMatch)
					}
					if a.Error == nil {
						t.Errorf("the save succeeded despite a failure at %s", step)
					}
					sameTree(t, "after a failed save", before, rootSnapshot(t, x))
					mu.Lock()
					defer mu.Unlock()
					if !slices.Contains(seen, step) {
						t.Errorf("the save never reached step %s (saw %q)", step, seen)
					}
				})
			}
		}
	}
	// A failed folder fsync after the rename: the file is wholly old or wholly new and no
	// temporary file is left.
	t.Run("dir-sync", func(t *testing.T) {
		x := newWenv(t)
		doc := filepath.Join(x.main, "doc.txt")
		write(t, doc, "old bytes\n")
		chmod(t, doc, 0o640)
		var seen bool
		ofs.SetFault(x.wr, func(s string) error {
			if s == "dir-sync" {
				seen = true
				return errors.New("injected fault")
			}
			return nil
		})
		content := strings.Repeat("new bytes ", 5000)
		x.call("alice", "fs.write", wp("doc.txt", content, diskEtag(t, doc)))
		if !seen {
			t.Errorf("the save never fsynced the folder")
		}
		snap := snapshot(t, x.main)
		if len(snap) != 2 {
			t.Errorf("main holds %d entries, want the folder and doc.txt", len(snap))
		}
		if got := snap["doc.txt"]; got != "f640:old bytes\n" && got != "f640:"+content {
			t.Errorf("doc.txt is neither the old nor the new file with mode 0640")
		}
	})
}

// The temporary file of a save never leaves the target's folder: hostile in-root names
// save cleanly (a 255-byte name included), escaping names are refused, and nothing else
// appears anywhere under the fixture.
func TestF11_B_tempFileNeverEscapesRootHostileNames(t *testing.T) {
	x := newWenv(t)
	mkdir(t, filepath.Join(x.main, "sub"))
	for _, name := range []string{
		strings.Repeat("n", 255), "-rf", "line\nbreak.txt", " spaced name .txt", "..dots", ".hidden",
		"ünï©ødé.txt", "x.tmp", "%s%n", "*?[", "~",
	} {
		before := snapshot(t, x.base)
		p := "sub/" + name
		x.ok("alice", "fs.write", wp(p, "hostile "+name, nil))
		after := snapshot(t, x.base)
		rel := filepath.Join("main", "sub", name)
		if got := after[rel]; !strings.HasPrefix(got, "f") || !strings.HasSuffix(got, ":hostile "+name) {
			t.Errorf("the save of a hostile name did not land at its target")
		}
		delete(after, rel)
		sameTree(t, "beside a hostile-name save", before, after)
	}
	// The same with a failure at the rename: nothing is left behind.
	ofs.SetFault(x.wr, func(s string) error {
		if s == "rename" {
			return errors.New("injected fault")
		}
		return nil
	})
	before := snapshot(t, x.base)
	for _, name := range []string{strings.Repeat("m", 255), "line\nbreak2.txt"} {
		if a := x.call("alice", "fs.write", wp("sub/"+name, "x", nil)); a.Error == nil {
			t.Errorf("a save succeeded despite a failure at the rename")
		}
	}
	sameTree(t, "failed hostile-name saves", before, snapshot(t, x.base))
	ofs.SetFault(x.wr, nil)

	for _, p := range []string{"../escape.txt", "sub/../../escape.txt", "../outside/escape.txt", filepath.Join(x.outside, "escape.txt"), "sub\\..\\..\\escape.txt", "sub/\x00.txt"} {
		x.fail("alice", "fs.write", wp(p, "x", nil), "permission_denied")
	}
	sameTree(t, "escaping saves", before, snapshot(t, x.base))
}

// Writes through symlinks are handled as confine decides: an absolute symlink and any link
// leading outside the root are refused and nothing outside changes.
func TestF11_B_writeThroughEscapingSymlinksDenied(t *testing.T) {
	x := newWenv(t)
	o := filepath.Join(x.outside, "o.txt")
	write(t, o, "outside\n")
	symlink(t, o, filepath.Join(x.main, "abs.txt"))
	symlink(t, "../outside/o.txt", filepath.Join(x.main, "rel.txt"))
	symlink(t, "../outside", filepath.Join(x.main, "esc"))
	symlink(t, x.outside, filepath.Join(x.main, "absdir"))
	etag := diskEtag(t, o)
	before := snapshot(t, x.base)
	for _, c := range []struct {
		method string
		params map[string]any
	}{
		{"fs.write", wp("abs.txt", "x", etag)},
		{"fs.write", wp("rel.txt", "x", etag)},
		{"fs.write", wp("esc/o.txt", "x", etag)},
		{"fs.write", wp("esc/new.txt", "x", nil)},
		{"fs.write", wp("absdir/new.txt", "x", nil)},
		{"fs.write.begin", bp("esc/o.txt", 1, etag)},
		{"fs.write.begin", bp("absdir/new.txt", 1, nil)},
		{"fs.mkdir", pp("esc/made")},
		{"fs.mkdir", pp("absdir/made")},
		{"fs.delete", pp("esc/o.txt")},
		{"fs.delete", pp("absdir/o.txt")},
	} {
		x.fail("alice", c.method, c.params, "permission_denied")
	}
	sameTree(t, "writes through escaping links", before, snapshot(t, x.base))
	if g := x.grants.list(); len(g) != 0 {
		t.Errorf("refused calls announced %d channels", len(g))
	}
}

// Both fs.rename arguments are confined against symlinks: a linked folder leading outside
// the root, relative or absolute, in either argument is permission_denied.
func TestF11_A5_renameBothPathsConfinedSymlinks(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	write(t, filepath.Join(x.outside, "o.txt"), "outside\n")
	symlink(t, "../outside", filepath.Join(x.main, "esc"))
	symlink(t, x.outside, filepath.Join(x.main, "absdir"))
	before := snapshot(t, x.base)
	for _, r := range [][2]string{
		{"esc/o.txt", "got.txt"},
		{"in.txt", "esc/x.txt"},
		{"absdir/o.txt", "got.txt"},
		{"in.txt", "absdir/x.txt"},
		{"esc/o.txt", "esc/p.txt"},
	} {
		x.fail("alice", "fs.rename", rp(r[0], r[1]), "permission_denied")
	}
	sameTree(t, "renames through escaping links", before, snapshot(t, x.base))
}

// MINOR: non-regular files are invalid_argument for a save and as a rename source; a
// symlink is not a regular file.
func TestF11_B_nonRegularTargetsRefused(t *testing.T) {
	x := newWenv(t)
	fifo := filepath.Join(x.main, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	symlink(t, "in.txt", filepath.Join(x.main, "lnk"))
	before := snapshot(t, x.base)

	x.fail("alice", "fs.write", wp("pipe", "x", diskEtag(t, fifo)), "invalid_argument")
	x.fail("alice", "fs.write.begin", bp("pipe", 1, diskEtag(t, fifo)), "invalid_argument")
	x.fail("alice", "fs.rename", rp("pipe", "pipe2"), "invalid_argument")
	x.fail("alice", "fs.rename", rp("lnk", "lnk2"), "invalid_argument")
	sameTree(t, "non-regular targets", before, snapshot(t, x.base))
}
