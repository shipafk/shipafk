package gitops

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

// maxReviewLines bounds the lines of one file's diff that git.changes.diff gives, over all
// its pages.
const maxReviewLines = 20000

// changedFile is one files entry of git.changes.
type changedFile struct {
	Path    string  `json:"path"`
	OldPath *string `json:"old_path"`
	Status  string  `json:"status"`
	Added   int     `json:"added"`
	Removed int     `json:"removed"`
	Binary  bool    `json:"binary"`
}

type changesReport struct {
	Base      string        `json:"base"`
	Files     []changedFile `json:"files"`
	Added     int           `json:"added"`
	Removed   int           `json:"removed"`
	Truncated bool          `json:"truncated,omitempty"`
}

type changesDiff struct {
	Hunks     []diffHunk `json:"hunks"`
	Binary    bool       `json:"binary"`
	Truncated bool       `json:"truncated,omitempty"`
	NextSkip  int        `json:"next_skip,omitempty"`
}

type changesParams struct {
	ProjectID string `json:"project_id"`
	Root      string `json:"root"`
	SinceSeq  *int64 `json:"since_seq"`
	Path      string `json:"path"`
	Skip      int    `json:"skip"`
}

// changeArgs are the flags with which both methods compare, so that they agree.
var changeArgs = []string{"--no-color", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "-M"}

// compared checks the request and says which two commits it compares.
func (s *Service) compared(ctx context.Context, req *rpc.Request) (p changesParams, dir, from, to string, err error) {
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return p, "", "", "", err
	}
	if s.cfg.Changes == nil {
		return p, "", "", "", errUnavailable
	}
	// Refuses a folder that is gone and a link in its place.
	if _, err := s.Resolve(ctx, p.ProjectID, p.Root); err != nil {
		return p, "", "", "", err
	}
	dir, from, to, err = s.cfg.Changes(ctx, p.ProjectID, p.Root, p.SinceSeq)
	return p, dir, from, to, err
}

// changes serves git.changes.
func (s *Service) changes(ctx context.Context, req *rpc.Request) (any, error) {
	_, dir, from, to, err := s.compared(ctx, req)
	if err != nil {
		return nil, err
	}
	r, err := s.reader()
	if err != nil {
		return nil, err
	}
	base, err := r.RevParse(ctx, dir, "--verify", from+"^{commit}")
	if err != nil {
		return nil, err
	}
	files, cut, err := listChanges(ctx, r, dir, from, to)
	if err != nil {
		return nil, err
	}
	report := changesReport{Base: strings.TrimSpace(base), Files: []changedFile{}, Truncated: true}
	for _, f := range files {
		report.Added += f.Added
		report.Removed += f.Removed
	}
	size, n := jsonSize(report), 0
	for ; n < min(len(files), maxStatusFiles); n++ {
		if size += jsonSize(files[n]) + 1; size > maxGitResult {
			break
		}
	}
	report.Files = append(report.Files, files[:n]...)
	report.Truncated = cut || n < len(files)
	return report, nil
}

func listChanges(ctx context.Context, r *git.Runner, dir, from, to string) (files []changedFile, cut bool, err error) {
	args := append([]string{"--raw", "--numstat", "-z"}, changeArgs...)
	res, err := r.Run(ctx, git.Cmd{Dir: dir, Sub: "diff", ReadOnly: true, Args: append(args, from, to, "--")})
	if err != nil {
		return nil, false, err
	}
	return parseChanges(res.Stdout), res.StdoutTruncated, nil
}

// parseChanges reads git diff --raw --numstat -z: first a record for each file with its
// status and one or two names, then a record for each file with its counts.
func parseChanges(out []byte) []changedFile {
	records := strings.Split(string(out), "\x00")
	records = records[:len(records)-1] // what follows the last NUL is cut or empty
	var files []changedFile
	index := map[string]int{}
	i := 0
	for ; i < len(records) && strings.HasPrefix(records[i], ":"); i++ {
		f := strings.Fields(records[i])
		if len(f) < 5 || i+1 >= len(records) {
			return files
		}
		file := changedFile{Status: f[4][:1]}
		if file.Status == "R" || file.Status == "C" {
			if i+2 >= len(records) {
				return files
			}
			old := records[i+1]
			file.Path = records[i+2]
			if file.Status == "R" {
				file.OldPath = &old
			} else {
				file.Status = "A"
			}
			i++
		} else {
			file.Path = records[i+1]
		}
		i++
		if !strings.Contains("AMDRT", file.Status) {
			file.Status = "M"
		}
		index[file.Path] = len(files)
		files = append(files, file)
	}
	for ; i < len(records); i++ {
		f := strings.SplitN(records[i], "\t", 3)
		if len(f) != 3 {
			continue
		}
		name := f[2]
		if name == "" { // a rename: both names follow
			if i+2 >= len(records) {
				break
			}
			name = records[i+2]
			i += 2
		}
		at, ok := index[name]
		if !ok {
			continue
		}
		if f[0] == "-" {
			files[at].Binary = true
			continue
		}
		files[at].Added, _ = strconv.Atoi(f[0])
		files[at].Removed, _ = strconv.Atoi(f[1])
	}
	return files
}

// changesDiff serves git.changes.diff: one file of git.changes, a page at a time.
func (s *Service) changesDiff(ctx context.Context, req *rpc.Request) (any, error) {
	p, dir, from, to, err := s.compared(ctx, req)
	if err != nil {
		return nil, err
	}
	if _, err := checkDiffPath(dir, p.Path); err != nil {
		return nil, err
	}
	r, err := s.reader()
	if err != nil {
		return nil, err
	}
	files, _, err := listChanges(ctx, r, dir, from, to)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.Path != p.Path {
			continue
		}
		args := append([]string{"-U3"}, changeArgs...)
		args = append(args, from, to, "--", ":(literal)"+f.Path)
		if f.OldPath != nil { // both names, so that git shows it as a rename
			args = append(args, ":(literal)"+*f.OldPath)
		}
		res, err := r.Run(ctx, git.Cmd{Dir: dir, Sub: "diff", ReadOnly: true, Args: args})
		if err != nil {
			return nil, err
		}
		hunks, binary := ParsePatch(string(res.Stdout))
		return page(hunks, binary || f.Binary, res.StdoutTruncated, p.Skip), nil
	}
	return changesDiff{Hunks: []diffHunk{}}, nil
}

// ParsePatch reads the hunks of one file's patch.
func ParsePatch(text string) (hunks []diffHunk, binary bool) {
	in := false
	for l := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			in = true
			hunks = append(hunks, diffHunk{Header: l, Lines: []diffLine{}})
		case !in:
			if strings.HasPrefix(l, "Binary files ") || l == "GIT binary patch" {
				return nil, true
			}
		case strings.HasPrefix(l, "diff --git "):
			in = false
		case strings.HasPrefix(l, `\`): // "\ No newline at end of file"
		default:
			line := diffLine{T: " "}
			if l != "" {
				line.S = l[1:]
				if l[0] == '+' || l[0] == '-' {
					line.T = l[:1]
				}
			}
			h := &hunks[len(hunks)-1]
			h.Lines = append(h.Lines, line)
		}
	}
	return hunks, false
}

// page returns the hunks after the first skip lines, as many as fit one control frame. A page
// that begins inside a hunk begins with a hunk without a header.
func page(hunks []diffHunk, binary, cut bool, skip int) changesDiff {
	out := changesDiff{Hunks: []diffHunk{}, Binary: binary, Truncated: true, NextSkip: maxReviewLines}
	size, line := jsonSize(out), 0
	out.Truncated, out.NextSkip = false, 0
	for _, h := range hunks {
		if line+len(h.Lines) <= skip && skip > 0 {
			line += len(h.Lines)
			continue
		}
		lines, header := h.Lines, h.Header
		if line < skip {
			lines, header = lines[skip-line:], ""
			line = skip
		}
		next := diffHunk{Header: header, Lines: []diffLine{}}
		if size += jsonSize(next) + 1; size > maxGitResult {
			out.NextSkip = line
			return out
		}
		out.Hunks = append(out.Hunks, next)
		at := &out.Hunks[len(out.Hunks)-1]
		for _, l := range lines {
			if line >= maxReviewLines {
				out.Truncated = true
				return out
			}
			if n := jsonSize(l) + 1; n > maxGitResult/2 { // a line that no page could hold
				l.S, cut = strings.ToValidUTF8(l.S[:maxDiffLineBytes], ""), true
			}
			if size += jsonSize(l) + 1; size > maxGitResult {
				out.NextSkip = line
				return out
			}
			at.Lines = append(at.Lines, l)
			line++
		}
	}
	out.Truncated = cut
	return out
}

const maxDiffLineBytes = 4000
