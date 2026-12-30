package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// stageGit runs git in dir and returns what it says. It may fail when mayFail is set.
func stageGit(t *testing.T, dir string, env []string, mayFail bool, args ...string) string {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.file.allow=always"}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil && !mayFail {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// A snapshot must hold what git itself would record for the same files.
func TestF39_aSnapshotIsWhatGitWouldRecord(t *testing.T) {
	unix := runtime.GOOS != "windows"
	for name, change := range map[string]func(t *testing.T, dir string){
		"nothing": func(*testing.T, string) {},
		"changed, removed and new files": func(t *testing.T, dir string) {
			treeWrite(t, filepath.Join(dir, "src", "a.txt"), "changed")
			treeWrite(t, filepath.Join(dir, "new", "deep", "b.txt"), "new")
			_ = os.Remove(filepath.Join(dir, "README.txt"))
		},
		"a file that may be run": func(t *testing.T, dir string) {
			treeWrite(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\n")
			if os.Chmod(filepath.Join(dir, "run.sh"), 0o755) != nil || os.Chmod(filepath.Join(dir, "src", "a.txt"), 0o755) != nil {
				t.Fatal("chmod")
			}
		},
		"line endings by a rule that is new itself": func(t *testing.T, dir string) {
			treeWrite(t, filepath.Join(dir, ".gitattributes"), "*.win text eol=crlf\n")
			treeWrite(t, filepath.Join(dir, "x.win"), "one\r\ntwo\r\n")
		},
		"line endings by a rule that is committed": func(t *testing.T, dir string) {
			treeWrite(t, filepath.Join(dir, ".gitattributes"), "*.win text eol=crlf\n")
			stageGit(t, dir, nil, false, "add", ".gitattributes")
			stageGit(t, dir, nil, false, "commit", "-qm", "rule")
			treeWrite(t, filepath.Join(dir, "x.win"), "one\r\ntwo\r\n")
		},
		"a file becomes a folder": func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, "README.txt"))
			treeWrite(t, filepath.Join(dir, "README.txt", "inside.txt"), "x")
		},
		"a folder becomes a file": func(t *testing.T, dir string) {
			_ = os.RemoveAll(filepath.Join(dir, "src"))
			treeWrite(t, filepath.Join(dir, "src"), "x")
		},
		"a folder becomes a link": func(t *testing.T, dir string) {
			if !unix {
				return
			}
			outside := t.TempDir()
			treeWrite(t, filepath.Join(outside, "a.txt"), "outside")
			_ = os.RemoveAll(filepath.Join(dir, "src"))
			if err := os.Symlink(outside, filepath.Join(dir, "src")); err != nil {
				t.Fatal(err)
			}
		},
		"names with odd characters": func(t *testing.T, dir string) {
			for _, n := range []string{"two words.txt", "ünï.txt", "-dash", "[a]*.txt", ":(top)x"} {
				if unix || !strings.ContainsAny(n, ":*") {
					treeWrite(t, filepath.Join(dir, n), n)
				}
			}
			if unix {
				treeWrite(t, filepath.Join(dir, `back\slash`), "x")
				treeWrite(t, filepath.Join(dir, "two\nlines"), "x")
			}
		},
		"a conflict": func(t *testing.T, dir string) {
			stageGit(t, dir, nil, false, "checkout", "-qb", "other")
			treeWrite(t, filepath.Join(dir, "src", "a.txt"), "theirs\n")
			stageGit(t, dir, nil, false, "commit", "-qam", "theirs")
			stageGit(t, dir, nil, false, "checkout", "-q", "-")
			treeWrite(t, filepath.Join(dir, "src", "a.txt"), "ours\n")
			stageGit(t, dir, nil, false, "commit", "-qam", "ours")
			stageGit(t, dir, nil, true, "merge", "other")
			if stageGit(t, dir, nil, false, "ls-files", "-u") == "" {
				t.Fatal("there is no conflict")
			}
		},
		"something staged and changed again": func(t *testing.T, dir string) {
			treeWrite(t, filepath.Join(dir, "src", "a.txt"), "staged")
			treeWrite(t, filepath.Join(dir, "n.txt"), "staged")
			stageGit(t, dir, nil, false, "add", "-A")
			treeWrite(t, filepath.Join(dir, "src", "a.txt"), "later")
			_ = os.Remove(filepath.Join(dir, "n.txt"))
		},
		"a submodule at another commit": func(t *testing.T, dir string) {
			lib := t.TempDir()
			stageGit(t, lib, nil, false, "init", "-q")
			stageGit(t, lib, nil, false, "commit", "-q", "--allow-empty", "-m", "one")
			stageGit(t, dir, nil, false, "submodule", "add", "-q", lib, "lib")
			stageGit(t, dir, nil, false, "commit", "-qm", "lib")
			stageGit(t, filepath.Join(dir, "lib"), nil, false, "commit", "-q", "--allow-empty", "-m", "two")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, tree := snapTree(t)
			change(t, tree.Dir)
			before := stageGit(t, tree.Dir, nil, false, "status", "--porcelain")
			got := stageGit(t, tree.Dir, nil, false, "ls-tree", "-r", snapTake(t, s, tree.Dir))
			if after := stageGit(t, tree.Dir, nil, false, "status", "--porcelain"); after != before {
				t.Errorf("the snapshot changed what is staged:\n%s\nwas:\n%s", after, before)
			}
			own := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
			stageGit(t, tree.Dir, own, false, "read-tree", "HEAD")
			stageGit(t, tree.Dir, own, false, "add", "-A")
			want := stageGit(t, tree.Dir, own, false, "ls-tree", "-r", stageGit(t, tree.Dir, own, false, "write-tree"))
			if got != want {
				t.Errorf("the snapshot holds:\n%s\nand git records:\n%s", got, want)
			}
		})
	}
}

// A folder that turns into a link and back while a snapshot is taken lets nothing in from
// outside, neither in a file that git knows nor in a new one.
func TestF39_aFolderSwappedForALinkLetsNothingIn(t *testing.T) {
	s, _, tree := snapTree(t)
	const marker = "from-outside"
	outside, inside, kept := t.TempDir(), filepath.Join(tree.Dir, "src"), filepath.Join(t.TempDir(), "kept")
	if os.Symlink(outside, filepath.Join(tree.Dir, "probe")) != nil {
		return // a link needs a privilege here
	}
	_ = os.Remove(filepath.Join(tree.Dir, "probe"))
	for _, name := range []string{"a.txt", "new.txt"} {
		treeWrite(t, filepath.Join(outside, name), marker)
		treeWrite(t, filepath.Join(inside, name), "changed inside")
	}
	stop, done, flips := make(chan struct{}), make(chan struct{}), 0
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.Rename(inside, kept) != nil {
				continue
			}
			if os.Symlink(outside, inside) == nil {
				flips++
				time.Sleep(300 * time.Microsecond)
				_ = os.Remove(inside)
			}
			_ = os.Rename(kept, inside)
			time.Sleep(300 * time.Microsecond)
		}
	}()
	taken := 0
	for range 60 {
		commit, err := s.Snapshot(t.Context(), tree.Dir)
		if err != nil {
			continue // refused is as good
		}
		taken++
		for _, name := range []string{"src/a.txt", "src/new.txt"} {
			if strings.Contains(stageGit(t, tree.Dir, nil, true, "cat-file", "-p", commit+":"+name), marker) {
				t.Errorf("a snapshot holds the content of a file outside as %s", name)
			}
		}
	}
	close(stop)
	<-done
	if flips == 0 || taken == 0 {
		t.Errorf("%d swaps and %d snapshots: nothing was tested", flips, taken)
	}
}
