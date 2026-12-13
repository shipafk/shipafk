// The download side of F-11: fs.download.begin, the blobs of fs.read and their channels
// (FS-RESUME).
//
// fs.download.begin confines and opens the file, answers its size and etag and makes one
// single-use "download" grant; fs.read's blob descriptor makes one single-use "blob" grant.
// Each announced id keeps (member, project, root, path, offset) and the file's identity, size
// and mtime in a bounded in-memory table for a short time. Opening the channel uses the id up,
// resolves the root and opens the file ONCE through confine again (D-59 and FS-SECRETS apply
// as on every read), refuses a file that is no longer the announced one, seeks to the offset
// and streams bounded chunks, each read checked against a fresh fstat before it is sent, so a
// file that changes during the transfer ends the channel with an error (a reset), never a
// mix. Nothing is streamed past the announced end or the 2 GiB cap. Nothing here logs a path
// or file content.
package fs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	downloadPrefix = "d_"      // common.json download_id
	downloadMax    = 1 << 31   // the fs.upload.begin maximum, 2 GiB (SPEC 6.2)
	sendChunk      = 256 << 10 // the most one channel write carries
	transferTTL    = 10 * time.Minute
	transfersEach  = 64 // announced, unopened ids kept per member; the oldest goes first
)

var (
	errDownloadArg = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The offset is not within the file, or the file is over the 2 GiB download limit."}
	// errTransfer refuses a channel; it never names the file.
	errTransfer = errors.New("fs: the transfer is unknown, used, expired, over the cap, or its file changed")
)

// DownloadConfig configures the download side (fs.download.begin and fs.read blobs).
type DownloadConfig struct {
	// Clock ages announced ids.
	Clock clock.Clock
	// Grant announces ("download", <id>) or ("blob", <id>) on the caller's connection.
	Grant func(ctx context.Context, kind, ref string) error
}

// Downloader serves fs.download.begin, the blobs of fs.read and their channels.
type Downloader struct {
	w   *Writer
	cfg DownloadConfig
	max int64 // size cap; the test seam SetDownloadCap lowers it

	mu sync.Mutex
	ts map[string]*transfer
}

// transfer is one announced download or blob: who may open it, which file, from where.
type transfer struct {
	kind                string
	who                 rpc.Principal
	member              string
	project, root, path string
	offset              int64
	fi                  iofs.FileInfo // the file as announced: identity, size, mtime
	etag                string
	born                time.Time
}

// NewDownloader returns the download side of w.
func NewDownloader(w *Writer, cfg DownloadConfig) (*Downloader, error) {
	if w == nil || cfg.Clock == nil || cfg.Grant == nil {
		return nil, errors.New("fs: NewDownloader needs a Writer, a Clock and a Grant")
	}
	return &Downloader{w: w, cfg: cfg, max: downloadMax, ts: map[string]*transfer{}}, nil
}

// Register registers fs.download.begin on r and replaces fs.read (registered by the Service
// first) with the same read that also announces its blob descriptor.
func (d *Downloader) Register(r *rpc.Router) {
	r.Register("fs.download.begin", d.begin)
	r.Register("fs.read", d.read)
}

type downloadParams struct {
	ProjectID string `json:"project_id"`
	Root      string `json:"root"`
	Path      string `json:"path"`
	Offset    int64  `json:"offset"`
}

// begin answers fs.download.begin: a confined regular file of at most the cap, an offset
// within it, then {download, size, etag} and one grant.
func (d *Downloader) begin(ctx context.Context, req *rpc.Request) (any, error) {
	var p downloadParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	if p.Offset < 0 {
		return nil, errDownloadArg
	}
	st, err := d.stat(ctx, req, p.ProjectID, p.Root, p.Path)
	if err != nil {
		return nil, err
	}
	if st.Size() > d.max || p.Offset > st.Size() {
		return nil, errDownloadArg
	}
	t := &transfer{kind: "download", project: p.ProjectID, root: p.Root, path: p.Path, offset: p.Offset, fi: st, etag: etagOf(st)}
	ref := downloadPrefix + d.w.ids.ULID()
	if err := d.announce(ctx, req, ref, t); err != nil {
		return nil, err
	}
	return map[string]any{"download": ref, "size": st.Size(), "etag": t.etag}, nil
}

// read answers fs.read as the Service does and announces a blob descriptor's id: the file
// is opened once more to keep its identity; a change in between fails the blob at open.
func (d *Downloader) read(ctx context.Context, req *rpc.Request) (any, error) {
	res, err := d.w.s.read(ctx, req)
	r, ok := res.(readResult)
	if err != nil || !ok || r.Blob == "" {
		return res, err
	}
	var p pathParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	st, err := d.stat(ctx, req, p.ProjectID, p.Root, p.Path)
	if err != nil {
		return nil, err
	}
	t := &transfer{kind: "blob", project: p.ProjectID, root: p.Root, path: p.Path, fi: st, etag: r.Etag}
	if err := d.announce(ctx, req, r.Blob, t); err != nil {
		return nil, err
	}
	return r, nil
}

// stat confines and opens the file a caller asks for (D-59, FS-SECRETS) and returns what
// the opened handle saw.
func (d *Downloader) stat(ctx context.Context, req *rpc.Request, project, root, p string) (iofs.FileInfo, error) {
	c, err := d.w.s.open(ctx, req, project, root)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if c.viewer && secretName(p) {
		return nil, errDenied
	}
	f, st, err := c.openRead(p)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return st, nil
}

// announce keeps t under ref and grants one open of it on the caller's connection. Expired
// ids are dropped, and a member over the per-member bound loses its oldest id.
func (d *Downloader) announce(ctx context.Context, req *rpc.Request, ref string, t *transfer) error {
	t.who, t.member, t.born = req.Principal, memberOf(req), d.cfg.Clock.Now()
	d.mu.Lock()
	maps.DeleteFunc(d.ts, func(_ string, o *transfer) bool { return t.born.Sub(o.born) > transferTTL })
	var oldest string
	n := 0
	for k, o := range d.ts {
		if o.member != t.member {
			continue
		}
		if n++; oldest == "" || o.born.Before(d.ts[oldest].born) {
			oldest = k
		}
	}
	if n >= transfersEach {
		delete(d.ts, oldest)
	}
	d.ts[ref] = t
	d.mu.Unlock()
	if err := d.cfg.Grant(ctx, t.kind, ref); err != nil {
		d.mu.Lock()
		delete(d.ts, ref)
		d.mu.Unlock()
		return err
	}
	return nil
}

// take uses up the announced id ref of kind; nil when unknown, used or expired.
func (d *Downloader) take(kind, ref string) *transfer {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.ts[ref]
	if !ok || t.kind != kind {
		return nil
	}
	delete(d.ts, ref)
	if d.cfg.Clock.Now().Sub(t.born) > transferTTL {
		return nil
	}
	return t
}

// Send streams the download channel of id into w.
func (d *Downloader) Send(ctx context.Context, id string, w io.Writer) error {
	return d.send(ctx, d.take("download", id), w)
}

// SendBlob streams the blob channel of id into w.
func (d *Downloader) SendBlob(ctx context.Context, id string, w io.Writer) error {
	return d.send(ctx, d.take("blob", id), w)
}

// send opens t's file once, refuses it unless it is still the announced file within the
// cap, and streams it from the offset to the announced end in chunks of at most sendChunk.
// Every chunk is sent only after an fstat taken after its read still matches. Any error
// leaves the channel unfinished (the handler resets it); the file is closed on every exit.
func (d *Downloader) send(ctx context.Context, t *transfer, w io.Writer) error {
	if t == nil {
		return errTransfer
	}
	c, err := d.w.s.open(ctx, &rpc.Request{Principal: t.who}, t.project, t.root)
	if err != nil {
		return err
	}
	defer c.close()
	if c.viewer && secretName(t.path) {
		return errDenied
	}
	f, st, err := c.openRead(t.path)
	if err != nil {
		return err
	}
	defer f.Close()
	end := t.fi.Size()
	if !t.same(st) || end > d.max {
		return errTransfer
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, min(sendChunk, end-t.offset))
	for pos := t.offset; pos < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(buf)), end-pos)
		if pos+n > d.max {
			return errTransfer
		}
		if _, err := io.ReadFull(f, buf[:n]); err != nil {
			return errTransfer
		}
		if cur, err := f.Stat(); err != nil || !t.same(cur) {
			return errTransfer
		}
		if _, err := w.Write(buf[:n]); err != nil {
			return err
		}
		pos += n
	}
	return nil
}

// same reports whether fi is still the announced file: the same identity, size, mtime and
// etag.
func (t *transfer) same(fi iofs.FileInfo) bool {
	return os.SameFile(fi, t.fi) && fi.Size() == t.fi.Size() && fi.ModTime().Equal(t.fi.ModTime()) && etagOf(fi) == t.etag
}
