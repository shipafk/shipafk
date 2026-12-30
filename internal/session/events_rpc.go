// The methods that read the events of a session: session.events and session.event.blob.
// They are registered here together with session.attach.begin.
//
// session.events answers one page that fits one control frame. session.event.blob announces
// the whole input or output of an event that was cut: one single-use "blob" grant on the
// caller's connection, for a short time. The "blob" channel kind takes one handler, which
// BlobRoutes shares between the owners of the ids by their prefix. Nothing here logs a
// payload or a path.
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// eventBlobPrefix starts the id of an event blob. It keeps the form of common.json
	// blob_id and never starts an id of another owner: those are "b_" and a ULID, whose
	// first character is at most 7.
	eventBlobPrefix = "b_Z"
	eventBlobTTL    = 5 * time.Minute
	eventBlobsEach  = 64 // announced, unopened ids kept per member; the oldest goes first
	eventBlobChunk  = 256 << 10
)

var (
	errNoEventBlob = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "There is no full text for this field of the event."}
	// errEventBlobChannel refuses a channel; it never names the file.
	errEventBlobChannel = errors.New("session: the blob is unknown, used, expired or its file changed")
)

// RegisterEventMethods registers session.events, session.event.blob and
// session.attach.begin on r, each behind the sessions switch. The session_id scope resolver
// is the one Register relies on.
func (s *Service) RegisterEventMethods(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Sessions, h))
	}
	handle("session.events", s.handleEvents)
	handle("session.event.blob", s.handleEventBlob)
	handle("session.attach.begin", s.handleAttachBegin)
}

type eventsResult struct {
	Events  []EventRecord `json:"events"`
	LastSeq int64         `json:"last_seq"`
}

// handleEvents answers the events after after_seq, or the ones just below before_seq, oldest
// first in both cases, as many as fit one frame and at least one.
func (s *Service) handleEvents(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		SessionID string `json:"session_id"`
		AfterSeq  *int64 `json:"after_seq"`
		BeforeSeq *int64 `json:"before_seq"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	var after, before int64
	if p.AfterSeq != nil {
		after = *p.AfterSeq
	}
	backward := p.BeforeSeq != nil
	if backward {
		before = max(*p.BeforeSeq, 1) // nothing is below 1, and 0 would mean no bound
	}
	events, err := s.Events(ctx, p.SessionID, after, before, p.Limit)
	if err != nil {
		return nil, err
	}
	// Read after the events, so that it is never below the number of one of them.
	v, err := s.Get(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	if events, err = fitEvents(events, backward); err != nil {
		return nil, err
	}
	return eventsResult{Events: events, LastSeq: v.LastSeq}, nil
}

// fitEvents returns as many of events as fit one frame, and at least one. The ones kept are
// next to where the page starts: the last ones of a backward page, else the first ones, so
// that the following page leaves no gap.
func fitEvents(events []EventRecord, backward bool) ([]EventRecord, error) {
	empty, err := json.Marshal(eventsResult{Events: []EventRecord{}, LastSeq: math.MaxInt64})
	if err != nil {
		return nil, fmt.Errorf("session: encode the events: %w", err)
	}
	room := frameMax - envelope - len(empty)
	n := 0
	for ; n < len(events); n++ {
		i := n
		if backward {
			i = len(events) - 1 - n
		}
		b, err := json.Marshal(events[i])
		if err != nil {
			return nil, errEventPayload
		}
		if room -= len(b) + 1; room < 0 && n > 0 { // the 1 is its comma
			break
		}
	}
	if backward {
		return events[len(events)-n:], nil
	}
	return events[:n], nil
}

type eventBlobResult struct {
	Blob string `json:"blob"`
	Size int64  `json:"size"`
}

// eventBlob is one announced blob: whose it is, which file and how long it was.
type eventBlob struct {
	s             *Service
	member        string
	session, name string
	size          int64
	born          time.Time
}

func (b *eventBlob) expired(now time.Time) bool { return now.Sub(b.born) > eventBlobTTL }

// eventBlobs are the announced ids that were not opened yet. The ids are unique, so one
// table serves every Service.
var eventBlobs = struct {
	sync.Mutex
	m map[string]*eventBlob
}{m: map[string]*eventBlob{}}

// handleEventBlob announces the whole input or output of an event whose row holds it cut.
func (s *Service) handleEventBlob(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := requestCaller(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		SessionID string `json:"session_id"`
		Seq       int64  `json:"seq"`
		Field     string `json:"field"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || (p.Field != "input" && p.Field != "output" && p.Field != "diff") {
		return nil, errParams
	}
	var payload string
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT payload FROM session_events WHERE session_id = ? AND seq = ?`,
		p.SessionID, p.Seq).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoEventBlob
	}
	if err != nil {
		return nil, fmt.Errorf("session: read an event: %w", err)
	}
	var fields map[string]json.RawMessage
	mark := "truncated"
	if p.Field == "diff" {
		mark = "diff_truncated"
	}
	if json.Unmarshal([]byte(payload), &fields) != nil || string(fields[mark]) != "true" || fields[p.Field] == nil {
		return nil, errNoEventBlob
	}
	if s.cfg.Grant == nil {
		return nil, errUnavailable
	}

	b := &eventBlob{s: s, member: c.MemberID(), session: p.SessionID, name: strconv.FormatInt(p.Seq, 10) + "-" + p.Field}
	f, size, err := s.openEventBlob(b.session, b.name)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, errNoEventBlob // the other field was the one that was cut
	}
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	b.size, b.born = size, s.cfg.Clock.Now()

	// The first character of the ULID gives way to the prefix; the rest keeps it unique.
	ref := eventBlobPrefix + s.cfg.IDs.ULID()[1:]
	announceEventBlob(ref, b)
	if err := s.cfg.Grant(ctx, "blob", ref); err != nil {
		takeEventBlob(ref)
		return nil, err
	}
	return eventBlobResult{Blob: ref, Size: size}, nil
}

// openEventBlob opens a file of sessions/<id>/blobs through a root confined to that folder
// and returns it with its size.
func (s *Service) openEventBlob(sessionID, name string) (io.ReadCloser, int64, error) {
	dir, err := s.sessionDir(sessionID)
	if err != nil {
		return nil, 0, err
	}
	root, err := confine.OpenRoot(filepath.Join(dir, "blobs"))
	if err != nil {
		return nil, 0, fmt.Errorf("session: open the blob folder: %w", err)
	}
	defer root.Close() // an open file stays open without it
	f, err := root.Open(name)
	if err != nil {
		return nil, 0, fmt.Errorf("session: open a blob: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: read a blob: %w", err)
	}
	return f, st.Size(), nil
}

// announceEventBlob keeps b under ref. Expired ids are dropped, and a member over the bound
// loses its oldest id.
func announceEventBlob(ref string, b *eventBlob) {
	eventBlobs.Lock()
	defer eventBlobs.Unlock()
	var oldest string
	n := 0
	for k, o := range eventBlobs.m {
		if o.expired(o.s.cfg.Clock.Now()) {
			delete(eventBlobs.m, k)
			continue
		}
		if o.s != b.s || o.member != b.member {
			continue
		}
		if n++; oldest == "" || o.born.Before(eventBlobs.m[oldest].born) {
			oldest = k
		}
	}
	if n >= eventBlobsEach {
		delete(eventBlobs.m, oldest)
	}
	eventBlobs.m[ref] = b
}

// takeEventBlob uses up the announced id ref; nil when unknown, used or expired.
func takeEventBlob(ref string) *eventBlob {
	eventBlobs.Lock()
	defer eventBlobs.Unlock()
	b, ok := eventBlobs.m[ref]
	if !ok {
		return nil
	}
	delete(eventBlobs.m, ref)
	if b.expired(b.s.cfg.Clock.Now()) {
		return nil
	}
	return b
}

// sendEventBlob streams the event blob of ref into w.
func sendEventBlob(ctx context.Context, ref string, w io.Writer) error {
	b := takeEventBlob(ref)
	if b == nil {
		return errEventBlobChannel
	}
	f, size, err := b.s.openEventBlob(b.session, b.name)
	if err != nil {
		return err
	}
	defer f.Close()
	if size != b.size {
		return errEventBlobChannel
	}
	buf := make([]byte, min(eventBlobChunk, size))
	for left := size; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(buf)), left)
		if _, err := io.ReadFull(f, buf[:n]); err != nil {
			return errEventBlobChannel
		}
		if _, err := w.Write(buf[:n]); err != nil {
			return err
		}
		left -= n
	}
	return nil
}

// blobOwners is the registry of the id prefixes of the "blob" channel that this package
// serves.
var blobOwners = map[string]func(ctx context.Context, ref string, w io.Writer) error{
	eventBlobPrefix: sendEventBlob,
}

// BlobRoutes returns the sender for the one handler of the "blob" channel kind: an id with a
// prefix of the registry goes to its owner, every other id to other.
func BlobRoutes(other func(context.Context, string, io.Writer) error) func(context.Context, string, io.Writer) error {
	return func(ctx context.Context, ref string, w io.Writer) error {
		for prefix, send := range blobOwners {
			if strings.HasPrefix(ref, prefix) {
				return send(ctx, ref, w)
			}
		}
		return other(ctx, ref, w)
	}
}
