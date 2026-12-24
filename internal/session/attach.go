// The attachments of a session: session.attach.begin, the upload channel that follows it and
// the paths a prompt names.
//
// An attachment is sessions/<id>/attachments/<attachment id>-<name>. It gets that name only
// when every announced byte has arrived, so a file of that name is complete. Beside it an
// empty <attachment id>.unused stands until a prompt names it. Both are on disk, so a restart
// forgets only the uploads that have not arrived. Nothing here logs or returns a file name, a
// path or file content in an error.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	prefixAttachment id.Prefix = "att_"
	prefixUpload     id.Prefix = "u_"

	attachmentsDir = "attachments"
	unusedSuffix   = ".unused"

	attachmentMax   = 50 << 20 // bytes of one attachment
	waitingMax      = 20       // attachments of a session that no prompt has named
	nameMax         = 80
	extensionMax    = 16 // the longest extension a cut name keeps
	unusedKeep      = 24 * time.Hour
	attachSweepGap  = time.Hour
	attachReadChunk = 64 << 10
)

var (
	errAttachSize  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "An attachment must be between 1 byte and 50 MiB."}
	errAttachLimit = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This session has too many unused attachments. Send a prompt with them first."}
	// errAttachBytes is the refusal of an upload channel.
	errAttachBytes = errors.New("session: the upload is unknown or not the announced size")
)

// attachState is what the attachments keep in memory.
type attachState struct {
	attachSweep sync.Once

	attachMu sync.Mutex
	uploads  map[string]*attachUpload // by upload id; made on first use
}

// attachUpload is an announced attachment whose bytes have not all arrived.
type attachUpload struct {
	sessionID, attachmentID, name string
	size                          int64
	begun                         time.Time
	receiving                     bool // guarded by attachMu
}

// handleAttachBegin answers session.attach.begin: the session's member announces a file for a
// live session and may open one upload channel for it.
func (s *Service) handleAttachBegin(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	if v.State != StateWorking && v.State != StateAwaitingApproval && v.State != StateAwaitingInput {
		return nil, errNotLive
	}
	if p.Size < 1 || p.Size > attachmentMax {
		return nil, errAttachSize
	}
	if s.cfg.Grant == nil {
		return nil, errUnavailable
	}
	s.startAttachSweep()
	upload := s.cfg.IDs.Prefixed(prefixUpload)
	a := &attachUpload{
		sessionID: v.ID, attachmentID: s.cfg.IDs.Prefixed(prefixAttachment), name: safeName(p.Name),
		size: p.Size, begun: s.cfg.Clock.Now(),
	}
	if err := s.addUpload(upload, a); err != nil {
		return nil, err
	}
	if err := s.cfg.Grant(ctx, "upload", upload); err != nil {
		s.dropUpload(upload)
		return nil, err
	}
	return struct {
		AttachmentID string `json:"attachment_id"`
		Upload       string `json:"upload"`
	}{a.attachmentID, upload}, nil
}

// addUpload remembers an announced upload, unless its session has waitingMax attachments that
// no prompt has named.
func (s *Service) addUpload(upload string, a *attachUpload) error {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	waiting, err := s.unusedOnDisk(a.sessionID)
	if err != nil {
		return err
	}
	s.expireUploads()
	for _, o := range s.uploads {
		if o.sessionID == a.sessionID {
			waiting++
		}
	}
	if waiting >= waitingMax {
		return errAttachLimit
	}
	if s.uploads == nil {
		s.uploads = map[string]*attachUpload{}
	}
	s.uploads[upload] = a
	return nil
}

// expireUploads forgets the uploads that were never opened. The caller holds attachMu.
func (s *Service) expireUploads() {
	now := s.cfg.Clock.Now()
	for upload, a := range s.uploads {
		if !a.receiving && now.Sub(a.begun) > unusedKeep {
			delete(s.uploads, upload)
		}
	}
}

func (s *Service) dropUpload(upload string) {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	delete(s.uploads, upload)
}

// OwnsUpload says whether upload was announced by session.attach.begin and has not ended.
func (s *Service) OwnsUpload(upload string) bool {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	_, ok := s.uploads[upload]
	return ok
}

// ReceiveAttachment takes the bytes of the upload channel of an attachment. Exactly the
// announced size must arrive; anything else leaves no file.
func (s *Service) ReceiveAttachment(ctx context.Context, upload string, r io.Reader) error {
	if !s.cfg.Features.On(feature.Sessions) {
		return errUnavailable
	}
	s.attachMu.Lock()
	a, ok := s.uploads[upload]
	ok = ok && !a.receiving
	if ok {
		a.receiving = true
	}
	s.attachMu.Unlock()
	if !ok {
		return errAttachBytes
	}
	defer s.dropUpload(upload)
	return s.storeAttachment(ctx, a, r)
}

// storeAttachment writes the bytes to a temporary file and gives it the attachment's name
// once it is whole.
func (s *Service) storeAttachment(ctx context.Context, a *attachUpload, r io.Reader) (err error) {
	root, _, err := s.openAttachments(a.sessionID, true)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := "." + a.attachmentID + ".tmp"
	f, err := root.Create(tmp, 0o600)
	if err != nil {
		return err
	}
	marker := a.attachmentID + unusedSuffix
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = root.Remove(tmp)
			_ = root.Remove(marker)
		}
	}()
	if err := receiveExactly(ctx, f, r, a.size); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The mark is there first, so that no complete file is ever taken for a used one.
	m, err := root.Create(marker, 0o600)
	if err != nil {
		return err
	}
	if err := m.Close(); err != nil {
		return err
	}
	return root.Rename(tmp, a.attachmentID+"-"+a.name)
}

// receiveExactly copies size bytes from r to w. Like the file upload, it does not wait for
// the peer to close once the last announced byte is there.
func receiveExactly(ctx context.Context, w io.Writer, r io.Reader, size int64) error {
	buf := make([]byte, attachReadChunk)
	for got := int64(0); got < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := r.Read(buf)
		if got+int64(n) > size {
			return errAttachBytes
		}
		if _, err := w.Write(buf[:n]); err != nil {
			return err
		}
		got += int64(n)
		if rerr != nil && got < size {
			return errors.Join(errAttachBytes, rerr)
		}
	}
	return nil
}

// resolveAttachments returns the absolute paths of the attachments ids of a session, in their
// order, and marks them used. An id that is not a complete attachment of this session refuses
// all of them and marks none.
func (s *Service) resolveAttachments(ctx context.Context, sessionID string, ids []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.startAttachSweep()
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	root, dir, err := s.openAttachments(sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoAttachment
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := entriesOf(root)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(ids))
	for _, want := range ids {
		name := attachmentFile(entries, want)
		if name == "" {
			return nil, errNoAttachment
		}
		paths = append(paths, filepath.Join(dir, name))
	}
	for _, used := range ids {
		if err := root.Remove(used + unusedSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("session: an attachment could not be marked as used")
		}
	}
	return paths, nil
}

// attachmentFile is the file name of the attachment want among entries, or "".
func attachmentFile(entries []fs.DirEntry, want string) string {
	if !id.ValidPrefixed(prefixAttachment, want) {
		return ""
	}
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), want+"-") {
			return e.Name()
		}
	}
	return ""
}

// sentAttachments returns the ids of the attachments of the prompt that was typed into a
// session and that the agent now reports as reported; it is empty, never nil, when there are
// none. It finds the prompt that sentPrompt finds.
func (s *Service) sentAttachments(id, reported string) []string {
	ids := []string{}
	if p := s.unconfirmed(id, reported); p != nil {
		ids = append(ids, p.attachments...)
	}
	return ids
}

// safeName is the last part of name with everything but ASCII letters, digits, dots, dashes
// and underscores replaced, at most nameMax characters and never empty. A cut name keeps its
// extension, which says what the file is.
func safeName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
	// Windows drops dots at the end of a name.
	name = strings.TrimRight(name, ".")
	if len(name) > nameMax {
		ext := path.Ext(name)
		if len(ext) > extensionMax {
			ext = ""
		}
		name = strings.TrimRight(name[:nameMax-len(ext)], ".") + ext
	}
	if name == "" {
		return "file"
	}
	return name
}

// openAttachments opens the attachment folder of a session, made first when create, and
// returns its absolute path. Anything but a real folder in its place is refused.
func (s *Service) openAttachments(sessionID string, create bool) (*confine.Root, string, error) {
	session, err := s.sessionDir(sessionID)
	if err != nil {
		return nil, "", err
	}
	dir, err := filepath.Abs(filepath.Join(session, attachmentsDir))
	if err != nil {
		return nil, "", err
	}
	// A link in place of the session's folder would take the attachments elsewhere.
	switch info, err := os.Lstat(session); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, "", err
	case !info.IsDir():
		return nil, "", errors.New("session: the session folder is not a folder")
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", errors.New("session: the attachment folder is not a folder")
	}
	root, err := confine.OpenRoot(dir)
	return root, dir, err
}

func entriesOf(root *confine.Root) ([]fs.DirEntry, error) {
	d, err := root.OpenDir("")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

// unusedID is the attachment id that the entry name marks as unused.
func unusedID(name string) (string, bool) {
	marked, ok := strings.CutSuffix(name, unusedSuffix)
	return marked, ok && id.ValidPrefixed(prefixAttachment, marked)
}

// unusedOnDisk counts the complete attachments of a session that no prompt has named.
func (s *Service) unusedOnDisk(sessionID string) (int, error) {
	root, _, err := s.openAttachments(sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	entries, err := entriesOf(root)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if _, ok := unusedID(e.Name()); ok {
			n++
		}
	}
	return n, nil
}

// startAttachSweep starts, once, the goroutine that removes unused attachments. It ends with
// the service.
func (s *Service) startAttachSweep() {
	if !s.cfg.Features.On(feature.Sessions) {
		return
	}
	s.attachSweep.Do(func() {
		// begin makes spawn safe against a Close that runs at the same time.
		s.begin()
		s.spawn(func() {
			for {
				if err := s.sweepAttachments(); err != nil {
					// The error itself may name a file.
					s.log.Warn("unused attachments were not all removed", "error_type", fmt.Sprintf("%T", err))
				}
				t := s.cfg.Clock.NewTimer(attachSweepGap)
				select {
				case <-s.ctx.Done():
					t.Stop()
					return
				case <-t.C():
				}
			}
		})
	})
}

// sweepAttachments removes, in every session, the attachments that have been unused for
// unusedKeep and the temporary files that old.
func (s *Service) sweepAttachments() error {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.expireUploads()
	if s.cfg.DataDir == "" {
		return nil
	}
	sessions, err := os.ReadDir(filepath.Join(s.cfg.DataDir, "sessions"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range sessions {
		if e.IsDir() {
			errs = append(errs, s.sweepSession(e.Name()))
		}
	}
	return errors.Join(errs...)
}

// sweepSession is sweepAttachments for one session. The caller holds attachMu.
func (s *Service) sweepSession(sessionID string) error {
	root, _, err := s.openAttachments(sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := entriesOf(root)
	if err != nil {
		return err
	}
	now := s.cfg.Clock.Now()
	var errs []error
	remove := func(name string) bool {
		err := root.Remove(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			return false
		}
		return true
	}
	for _, e := range entries {
		marked, unused := unusedID(e.Name())
		temporary := strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".tmp")
		if !unused && !temporary {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) <= unusedKeep {
			continue
		}
		if unused {
			// The mark stays while its file does, so that a later sweep tries again.
			if file := attachmentFile(entries, marked); file != "" && !remove(file) {
				continue
			}
		}
		remove(e.Name())
	}
	return errors.Join(errs...)
}
