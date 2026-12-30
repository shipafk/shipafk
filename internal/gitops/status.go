package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxStatusFiles = 2000
	maxDiffLines   = 5000
	// maxGitResult is one control frame (PROTOCOL 5) minus the JSON-RPC envelope around
	// the result.
	maxGitResult = 65514 - 256
	// maxReadOutput bounds what is kept of one status or diff.
	maxReadOutput = 16 << 20
	// cutHeader is the header of the last, empty hunk of a diff that was cut.
	cutHeader = "@@ The rest of this diff is cut. @@"
)

var errPath = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "This path is not allowed."}

// statusFile is one files entry of git.status.
type statusFile struct {
	Path     string `json:"path"`
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
	orig     string // the old path of a rename or copy
}

// statusReport is the result of git.status.
type statusReport struct {
	Branch *string      `json:"branch"`
	Ahead  int          `json:"ahead"`
	Behind int          `json:"behind"`
	Files  []statusFile `json:"files"`
	// Truncated says that files are left out.
	Truncated bool `json:"truncated,omitempty"`
}

type diffLine struct {
	T string `json:"t"`
	S string `json:"s"`
}

// Hunk is one hunk of a diff.
type Hunk = diffHunk

type diffHunk struct {
	Header string     `json:"header"`
	Lines  []diffLine `json:"lines"`
}

// diffReport is the result of git.diff.
type diffReport struct {
	Hunks  []diffHunk `json:"hunks"`
	Binary bool       `json:"binary"`
}

// reader is the runner of status and diff. git diff refreshes a stale index unless told
// not to, and these two never write to the repository.
func (s *Service) reader() (*git.Runner, error) {
	o := s.cfg.Git
	o.MaxStdout = maxReadOutput
	o.Config = append(slices.Clone(o.Config), git.ConfigPair{Key: "diff.autoRefreshIndex", Value: "false"})
	return git.New(o)
}

// readStatus returns every entry of the checkout in dir, sorted by path. cut reports that
// git printed more than was kept.
func readStatus(ctx context.Context, r *git.Runner, dir string) (report statusReport, cut bool, err error) {
	res, err := r.Run(ctx, git.Cmd{Dir: dir, Sub: "status", ReadOnly: true,
		Args: []string{"--porcelain=v2", "--branch", "-z", "--untracked-files=all"}})
	if err != nil {
		return statusReport{}, false, err
	}
	return parseStatus(res.Stdout), res.StdoutTruncated, nil
}

// parseStatus reads the output of git status --porcelain=v2 --branch -z. Every record ends
// in NUL, so what follows the last NUL is a cut record and is dropped.
func parseStatus(out []byte) statusReport {
	report := statusReport{Files: []statusFile{}}
	records := strings.Split(string(out), "\x00")
	records = records[:len(records)-1]
	// add takes the XY field, in which '.' means unchanged.
	add := func(xy, path, orig string) {
		if len(xy) != 2 {
			return
		}
		xy = strings.ReplaceAll(xy, ".", " ")
		report.Files = append(report.Files, statusFile{Path: path, Index: xy[:1], Worktree: xy[1:], orig: orig})
	}
	for i := 0; i < len(records); i++ {
		rec := records[i]
		kind, rest, _ := strings.Cut(rec, " ")
		switch kind {
		case "#":
			key, value, _ := strings.Cut(rest, " ")
			switch key {
			case "branch.head":
				if value != "(detached)" {
					report.Branch = &value
				}
			case "branch.ab": // "+<ahead> -<behind>", present only with an upstream
				a, b, _ := strings.Cut(value, " ")
				report.Ahead, _ = strconv.Atoi(strings.TrimPrefix(a, "+"))
				report.Behind, _ = strconv.Atoi(strings.TrimPrefix(b, "-"))
			}
		case "1": // the path is the last field and may hold spaces
			if f := strings.SplitN(rec, " ", 9); len(f) == 9 {
				add(f[1], f[8], "")
			}
		case "2": // renamed or copied; the old path is the next record
			if f := strings.SplitN(rec, " ", 10); len(f) == 10 && i+1 < len(records) {
				i++
				add(f[1], f[9], records[i])
			}
		case "u":
			if f := strings.SplitN(rec, " ", 11); len(f) == 11 {
				add(f[1], f[10], "")
			}
		case "?":
			add("??", rest, "")
		}
	}
	slices.SortStableFunc(report.Files, func(a, b statusFile) int { return strings.Compare(a.Path, b.Path) })
	return report
}

// jsonSize is the length of v as the router encodes it. v holds only strings, numbers and
// booleans, so encoding cannot fail.
func jsonSize(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}

// limit keeps the first files, at most maxStatusFiles and as many as fit one control frame,
// and sets Truncated when it leaves any out. A Truncated that is already set stays.
func (r *statusReport) limit() {
	cut, total := r.Truncated, len(r.Files)
	all := r.Files[:min(total, maxStatusFiles)]
	r.Files = []statusFile{}
	r.Truncated = true // so that the base size keeps room for the field
	size := jsonSize(r)
	n := 0
	for ; n < len(all); n++ {
		size += jsonSize(all[n]) + 1
		if size > maxGitResult {
			break
		}
	}
	r.Files = all[:n]
	r.Truncated = cut || n < total
}

// Clean reports whether the checkout in dir has no change, untracked files included.
func (s *Service) Clean(ctx context.Context, dir string) (bool, error) {
	r, err := s.reader()
	if err != nil {
		return false, err
	}
	report, cut, err := readStatus(ctx, r, dir)
	if err != nil {
		return false, err
	}
	return !cut && len(report.Files) == 0, nil
}

// status serves git.status.
func (s *Service) status(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Root      string `json:"root"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	root, err := s.Resolve(ctx, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	r, err := s.reader()
	if err != nil {
		return nil, err
	}
	report, cut, err := readStatus(ctx, r, root.Dir)
	if err != nil {
		return nil, err
	}
	report.Truncated = cut
	report.limit()
	return report, nil
}

// checkDiffPath refuses a path that is not a plain relative path inside dir, or that starts
// with a dash. A path that does not exist passes: a deleted file has a diff.
func checkDiffPath(dir, name string) (isDir bool, err error) {
	if strings.HasPrefix(name, "-") {
		return false, errPath
	}
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case errors.Is(err, confine.ErrDenied):
		return false, errPath
	case err != nil:
		return false, err
	}
	return info.IsDir(), nil
}

// diff serves git.diff. A path that git.status does not list has no hunks.
func (s *Service) diff(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Root      string `json:"root"`
		Path      string `json:"path"`
		Staged    bool   `json:"staged"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	root, err := s.Resolve(ctx, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	isDir, err := checkDiffPath(root.Dir, p.Path)
	if err != nil {
		return nil, err
	}
	r, err := s.reader()
	if err != nil {
		return nil, err
	}
	report, _, err := readStatus(ctx, r, root.Dir)
	if err != nil {
		return nil, err
	}

	var listed, untracked bool
	var orig string
	for _, f := range report.Files {
		if f.Path != p.Path {
			continue
		}
		listed = true
		untracked = untracked || f.Index == "?"
		side := f.Worktree
		if p.Staged {
			side = f.Index
		}
		if side == "R" || side == "C" {
			orig = f.orig
		}
	}
	// An untracked folder is a repository inside this one: it has no diff of its own.
	if !listed || (untracked && !p.Staged && isDir) {
		return diffReport{Hunks: []diffHunk{}}, nil
	}

	args := []string{"--no-color", "--no-ext-diff", "--no-textconv", "-U3", "-z"}
	dir, workTree := root.Dir, ""
	// git would open a file of the checkout by its path and follow a folder that has become
	// a link, so it is given a copy that was read inside the root.
	switch {
	case untracked && !p.Staged: // the whole file as added
		copied, remove, err := copyForDiff(root.Dir, p.Path, maxReadOutput)
		if errors.Is(err, fs.ErrNotExist) {
			return diffReport{Hunks: []diffHunk{}}, nil
		}
		if err != nil {
			return nil, err
		}
		defer remove()
		dir = copied
		args = append(args, "--no-index", "--", "/dev/null", p.Path)
	default:
		if p.Staged {
			args = append(args, "--cached")
		} else if !isDir { // a folder that git lists is a submodule: only its commit is read
			copied, remove, err := copyForDiff(root.Dir, p.Path, 0)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if err != nil { // deleted: the same, without the file
				if copied, err = os.MkdirTemp("", "diff-*"); err != nil {
					return nil, errors.New("gitops: no temporary folder for a diff")
				}
				remove = func() { _ = os.RemoveAll(copied) }
			}
			defer remove()
			workTree = copied
		}
		args = append(args, "-M", "--")
		// Both paths of a rename, so that git prints it as one.
		if orig != "" {
			args = append(args, ":(literal)"+orig)
		}
		args = append(args, ":(literal)"+p.Path)
	}
	res, err := r.Run(ctx, git.Cmd{Dir: dir, Sub: "diff", Args: args, ReadOnly: true, WorkTree: workTree})
	// --no-index exits 1 when the two sides differ.
	var failed *git.Error
	if err != nil && !(untracked && !p.Staged && errors.As(err, &failed) && failed.ExitCode == 1) {
		return nil, err
	}
	out := parseDiff(res.Stdout, res.StdoutTruncated)
	if isDir && !p.Staged && !onlyCommits(out) {
		return nil, errPath // it is a submodule no more
	}
	return out, nil
}

// onlyCommits says whether a diff is that of a submodule, which names two commits.
func onlyCommits(d diffReport) bool {
	for _, h := range d.Hunks {
		for _, l := range h.Lines {
			if !strings.HasPrefix(l.S, "Subproject commit ") {
				return false
			}
		}
	}
	return true
}

// copyForDiff copies the file or link name of the checkout in dir to the same name in a new
// temporary folder, which remove deletes, with the .gitattributes that apply to it. Of a long
// file it copies only the first limit bytes; 0 is no limit. Errors name no path.
func copyForDiff(dir, name string, limit int64) (copied string, remove func(), err error) {
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if errors.Is(err, confine.ErrDenied) {
		return "", nil, errPath
	}
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", "diff-*")
	if err != nil {
		return "", nil, errors.New("gitops: no temporary folder for a diff")
	}
	remove = func() { _ = os.RemoveAll(tmp) }
	for up := path.Dir(name); limit == 0; up = path.Dir(up) {
		rules := path.Join(up, ".gitattributes")
		if at, err := root.Lstat(rules); err == nil && at.Mode().IsRegular() && rules != name {
			_ = copyEntry(root, rules, at.Mode(), filepath.Join(tmp, filepath.FromSlash(rules)), maxReadOutput)
		}
		if up == "." {
			break
		}
	}
	if err := copyEntry(root, name, info.Mode(), filepath.Join(tmp, filepath.FromSlash(name)), limit); err != nil {
		remove()
		if errors.Is(err, confine.ErrDenied) {
			return "", nil, errPath
		}
		return "", nil, errors.New("gitops: a file was not copied for its diff")
	}
	return tmp, remove, nil
}

// copyEntry writes the entry name of root, a regular file or a link, to target; of a long file
// only the first limit bytes, or all of it with 0.
func copyEntry(root *confine.Root, name string, mode fs.FileMode, target string, limit int64) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if mode&fs.ModeSymlink != 0 {
		to, err := root.Readlink(name)
		if err != nil {
			return err
		}
		return os.Symlink(to, target)
	}
	in, err := root.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm()|0o600)
	if err != nil {
		return err
	}
	var from io.Reader = in
	if limit > 0 {
		from = io.LimitReader(in, limit)
	}
	_, err = io.Copy(out, from)
	return errors.Join(err, out.Close())
}

// parseDiff reads the patch text of one file. It stops at maxDiffLines lines or at what
// fits one control frame, and then ends with an empty hunk that says so. The lines of a
// combined diff, which git prints for a conflict, have one marker column per parent: a line
// with any '-' is removed, else one with any '+' is added.
func parseDiff(out []byte, cut bool) diffReport {
	report := diffReport{Hunks: []diffHunk{}}
	text := string(out)
	if cut {
		text = text[:strings.LastIndexByte(text, '\n')+1]
	}
	marker := diffHunk{Header: cutHeader, Lines: []diffLine{}}
	// The room for the marker is always kept.
	size := jsonSize(report) + jsonSize(marker) + 1
	columns, count := 0, 0 // columns is 0 outside a hunk
scan:
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			columns = len(l) - len(strings.TrimLeft(l, "@")) - 1
			h := diffHunk{Header: l, Lines: []diffLine{}}
			if size += jsonSize(h) + 1; size > maxGitResult {
				cut = true
				break scan
			}
			report.Hunks = append(report.Hunks, h)
		case columns == 0:
			if strings.HasPrefix(l, "Binary files ") {
				return diffReport{Hunks: []diffHunk{}, Binary: true}
			}
		case strings.HasPrefix(l, "diff "), strings.HasPrefix(l, "* "):
			columns = 0
		case strings.HasPrefix(l, `\`): // "\ No newline at end of file"
		default:
			marks := l[:min(columns, len(l))]
			line := diffLine{T: " ", S: l[len(marks):]}
			if strings.Contains(marks, "-") {
				line.T = "-"
			} else if strings.Contains(marks, "+") {
				line.T = "+"
			}
			size += jsonSize(line) + 1
			if count == maxDiffLines || size > maxGitResult {
				cut = true
				break scan
			}
			count++
			h := &report.Hunks[len(report.Hunks)-1]
			h.Lines = append(h.Lines, line)
		}
	}
	if cut {
		report.Hunks = append(report.Hunks, marker)
	}
	return report
}
