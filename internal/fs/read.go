package fs

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	iofs "io/fs"
	"path"
	"slices"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxEntries = 5000      // fs.list entries per folder (F-11 edge cases)
	maxInline  = 48 * 1024 // fs.read inline content (SPEC 6.2)
)

type pathParams struct {
	ProjectID string  `json:"project_id"`
	Root      string  `json:"root"`
	Path      string  `json:"path"`
	Cursor    *string `json:"cursor"`
}

type entry struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

type listResult struct {
	Entries    []entry `json:"entries"`
	Truncated  bool    `json:"truncated"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// list answers fs.list: folders first, then everything else, each by name; at most 5,000
// entries over pages that each fit one frame. A symlink is listed as one, never followed.
func (s *Service) list(ctx context.Context, req *rpc.Request) (any, error) {
	var p pathParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	off, err := cursorOffset(p.Cursor, maxEntries)
	if err != nil {
		return nil, err
	}
	c, err := s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	dir := cmp.Or(p.Path, ".")
	if fi, err := c.root.Stat(dir); err != nil {
		return nil, pathErr(err)
	} else if !fi.IsDir() {
		return nil, errNotDir
	}
	f, err := c.root.OpenDir(dir)
	if err != nil {
		return nil, pathErr(err)
	}
	des, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return nil, errDenied
	}
	var realDir string
	if c.viewer {
		var ok bool
		if realDir, ok = c.realRel(dir); !ok {
			return nil, errDenied
		}
	}
	slices.SortFunc(des, func(a, b iofs.DirEntry) int {
		if a.IsDir() != b.IsDir() {
			if a.IsDir() {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name(), b.Name())
	})
	var all []entry
	for _, de := range des {
		if c.viewer && (secretName(path.Join(dir, de.Name())) || secretName(path.Join(realDir, de.Name()))) {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue // removed since the folder was read
		}
		e := entry{Name: de.Name(), Type: "file", Size: info.Size(), Mtime: info.ModTime().UnixMilli()}
		switch {
		case de.Type()&iofs.ModeSymlink != 0:
			e.Type = "symlink"
		case de.IsDir():
			e.Type = "dir"
		}
		all = append(all, e)
	}
	res := listResult{Truncated: len(all) > maxEntries}
	all = all[:min(len(all), maxEntries)]
	if off > len(all) {
		return nil, errCursor
	}
	budget := frameMax - envelope - len(`{"entries":[],"truncated":false,"next_cursor":"5000"}`)
	res.Entries, res.NextCursor = page(all, off, budget)
	return res, nil
}

type readResult struct {
	Encoding string  `json:"encoding,omitempty"`
	Content  *string `json:"content,omitempty"`
	Etag     string  `json:"etag"`
	Blob     string  `json:"blob,omitempty"`
	Size     *int64  `json:"size,omitempty"`
}

// read answers fs.read: valid UTF-8 up to 48 KiB whose answer fits one frame comes inline,
// anything else as a blob descriptor {blob, size, etag}. The blob is opened as a blob
// channel; files over 2 MiB are viewed in pages through it and the fs.download.begin offset
// (S63b adds the channel handler and its grant for the descriptor's id).
func (s *Service) read(ctx context.Context, req *rpc.Request) (any, error) {
	var p pathParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	c, err := s.open(ctx, req, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if c.viewer && secretName(p.Path) {
		return nil, errDenied
	}
	if fi, err := c.root.Stat(p.Path); err != nil {
		return nil, pathErr(err)
	} else if !fi.Mode().IsRegular() {
		return nil, errNotFile
	}
	f, err := c.root.Open(p.Path)
	if err != nil {
		return nil, pathErr(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, errDenied
	}
	if c.viewer && c.secret(p.Path, st) {
		return nil, errDenied
	}
	size := st.Size()
	etag := fmt.Sprintf("m%d-%d", st.ModTime().UnixMilli(), size)
	if size <= maxInline {
		b, err := io.ReadAll(io.LimitReader(f, maxInline+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) == size && utf8.Valid(b) {
			text := string(b)
			if res := (readResult{Encoding: "utf8", Content: &text, Etag: etag}); fits(res) {
				return res, nil
			}
		}
	}
	return readResult{Blob: s.ids.Prefixed(id.PrefixBlob), Size: &size, Etag: etag}, nil
}
