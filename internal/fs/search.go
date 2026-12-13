package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	iofs "io/fs"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxMatches    = 200              // fs.search cap (F-11 edge cases)
	maxText       = 200              // characters of a content match's line
	searchTimeout = 10 * time.Second // whole search, either engine
	maxLine       = 8 << 20          // longest line (walker) or rg JSON record read
	maxRgOutput   = 64 << 20         // rg output read per search
)

type searchParams struct {
	ProjectID string  `json:"project_id"`
	Root      string  `json:"root"`
	Query     string  `json:"query"`
	Mode      string  `json:"mode"`
	Limit     int     `json:"limit"`
	Cursor    *string `json:"cursor"`
}

type match struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text,omitempty"`
}

type searchResult struct {
	Matches    []match `json:"matches"`
	Truncated  bool    `json:"truncated"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// collector keeps up to limit matches; more records that one more existed.
type collector struct {
	limit  int
	ms     []match
	more   bool
	viewer bool
}

// add keeps m unless FS-SECRETS hides its file from a Viewer; false stops the search.
func (k *collector) add(m match) bool {
	if k.viewer && secretName(m.Path) {
		return true
	}
	if len(k.ms) == k.limit {
		k.more = true
		return false
	}
	k.ms = append(k.ms, m)
	return true
}

// search answers fs.search: the query is literal and case-insensitive; content mode runs rg
// when it is on PATH and the built-in walker otherwise, name mode always the walker. Both
// engines search hidden files and ignored files, skip .git and never follow a symlink, in
// the same order (each folder by name, depth first), so they give the same matches.
func (s *Service) search(ctx context.Context, req *rpc.Request) (any, error) {
	var p searchParams
	if json.Unmarshal(req.Params, &p) != nil || p.Query == "" || p.Limit < 1 {
		return nil, errParams
	}
	limit := min(p.Limit, maxMatches)
	off, err := cursorOffset(p.Cursor, limit)
	if err != nil {
		return nil, err
	}
	c, err := s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	k := &collector{limit: limit, viewer: c.viewer}
	re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(p.Query))
	content := p.Mode == "content"
	ran := false
	if bin, err := exec.LookPath("rg"); err == nil && content {
		ran = c.rg(ctx, bin, p.Query, k)
	}
	if !ran {
		c.walk(ctx, "", re, content, k)
	}
	if off > len(k.ms) {
		return nil, errCursor
	}
	res := searchResult{Truncated: k.more}
	budget := frameMax - envelope - len(`{"matches":[],"truncated":false,"next_cursor":"200"}`)
	res.Matches, res.NextCursor = page(k.ms, off, budget)
	return res, nil
}

// walk visits dir below the root through confine: entries by name, folders depth first,
// symlinks and .git skipped. It returns false once the search must stop.
func (c *call) walk(ctx context.Context, dir string, re *regexp.Regexp, content bool, k *collector) bool {
	if ctx.Err() != nil {
		return false
	}
	f, err := c.root.OpenDir(dir)
	if err != nil {
		return true
	}
	des, _ := f.ReadDir(-1)
	_ = f.Close()
	slices.SortFunc(des, func(a, b iofs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, de := range des {
		rel := path.Join(dir, de.Name())
		switch {
		case de.Name() == ".git" || de.Type()&iofs.ModeSymlink != 0:
		case de.IsDir():
			if !c.walk(ctx, rel, re, content, k) {
				return false
			}
		case !de.Type().IsRegular():
		case !content:
			if re.MatchString(de.Name()) && !k.add(match{Path: rel}) {
				return false
			}
		case !(k.viewer && secretName(rel)):
			if !c.grep(rel, re, k) {
				return false
			}
		}
	}
	return true
}

// grep adds the matching lines of the file rel. A NUL byte ends the file (binary, as rg
// does) and so does a line longer than maxLine.
func (c *call) grep(rel string, re *regexp.Regexp, k *collector) bool {
	f, err := c.root.Open(rel)
	if err != nil {
		return true
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	for n := 1; sc.Scan(); n++ {
		line := sc.Bytes()
		if bytes.IndexByte(line, 0) >= 0 {
			return true
		}
		if re.Match(line) && !k.add(match{Path: rel, Line: n, Text: cut(string(line))}) {
			return false
		}
	}
	return true
}

// rgText is an rg --json string: text, or base64 bytes when it is not UTF-8.
type rgText struct {
	Text  *string `json:"text"`
	Bytes []byte  `json:"bytes"`
}

func (t rgText) String() string {
	if t.Text != nil {
		return *t.Text
	}
	return string(t.Bytes)
}

// rg runs ripgrep in the root, never through a shell, with stdin closed, no config file, no
// preprocessor, no symlink following and the query after "--", so it is never an option.
// Its output and run time are bounded. false means rg could not be started.
func (c *call) rg(ctx context.Context, bin, query string, k *collector) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--json", "--no-config", "--no-follow", "--hidden", "--no-ignore",
		"--glob", "!.git", "--sort", "path", "--fixed-strings", "--ignore-case", "--no-messages", "--", query, ".")
	cmd.Dir = c.canon
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	sc := bufio.NewScanner(io.LimitReader(out, maxRgOutput))
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	for sc.Scan() {
		var ev struct {
			Type string `json:"type"`
			Data struct {
				Path       rgText `json:"path"`
				Lines      rgText `json:"lines"`
				LineNumber int    `json:"line_number"`
			} `json:"data"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Type != "match" || ev.Data.LineNumber < 1 {
			continue
		}
		rel := strings.TrimPrefix(filepath.ToSlash(ev.Data.Path.String()), "./")
		if rel == "" || !filepath.IsLocal(filepath.FromSlash(rel)) {
			continue
		}
		line := strings.TrimSuffix(strings.TrimSuffix(ev.Data.Lines.String(), "\n"), "\r")
		if !k.add(match{Path: rel, Line: ev.Data.LineNumber, Text: cut(line)}) {
			break
		}
	}
	return true
}

// cut is s as valid UTF-8, at most maxText characters.
func cut(s string) string {
	s = strings.ToValidUTF8(s, "�")
	n := 0
	for i := range s {
		if n == maxText {
			return s[:i]
		}
		n++
	}
	return s
}
