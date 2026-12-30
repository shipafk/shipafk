package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
)

// attachHarness is an rpcHarness that also serves session.attach.begin and records the
// channels it grants.
type attachHarness struct {
	*rpcHarness

	mu      sync.Mutex
	granted [][2]string
}

func newAttachHarness(t *testing.T, mods ...func(*Config)) *attachHarness {
	t.Helper()
	h := &attachHarness{}
	grant := func(c *Config) {
		c.Grant = func(_ context.Context, kind, ref string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.granted = append(h.granted, [2]string{kind, ref})
			return nil
		}
	}
	h.rpcHarness = newRPCHarness(t, nil, append(mods, grant)...)
	h.s.RegisterEventMethods(h.router)
	return h
}

func (h *attachHarness) grants() [][2]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.granted)
}

type attachBegun struct {
	AttachmentID string `json:"attachment_id"`
	Upload       string `json:"upload"`
}

func attachParams(sessionID, name string, size int) map[string]any {
	return map[string]any{"session_id": sessionID, "name": name, "size": size}
}

func (h *attachHarness) announce(sessionID, name string, size int) attachBegun {
	h.t.Helper()
	return decodeInto[attachBegun](h.t, h.ok("own", "session.attach.begin", attachParams(sessionID, name, size)))
}

// attach announces and sends a whole attachment and returns its id.
func (h *attachHarness) attach(sessionID, name, content string) string {
	h.t.Helper()
	b := h.announce(sessionID, name, len(content))
	if err := h.s.ReceiveAttachment(context.Background(), b.Upload, strings.NewReader(content)); err != nil {
		h.t.Fatal(err)
	}
	return b.AttachmentID
}

func (h *attachHarness) folder(sessionID string) string {
	return filepath.Join(h.data, "sessions", sessionID, "attachments")
}

// files returns the names in the attachment folder of a session.
func (h *attachHarness) files(sessionID string) []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.folder(sessionID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (h *attachHarness) typed(sessionID string) string {
	h.t.Helper()
	proc, _ := h.process(sessionID)
	return string(proc.Input())
}

func attachPrompt(sessionID, text string, ids ...string) map[string]any {
	return map[string]any{"session_id": sessionID, "text": text, "attachments": ids}
}

type attachedEvent struct {
	Text        string   `json:"text"`
	Attachments []string `json:"attachments"`
}

func TestF14_4_promptWithAnAttachmentTypesTheTextAndThePath(t *testing.T) {
	h := newAttachHarness(t)
	v := h.ownSession(storeProject, "attach")
	const content = "not really an image"
	b := h.announce(v.ID, "screenshot.png", len(content))
	if got := h.grants(); !slices.Equal(got, [][2]string{{"upload", b.Upload}}) {
		t.Fatalf("%d channels granted, want one upload channel for the id", len(got))
	}
	if err := h.s.ReceiveAttachment(context.Background(), b.Upload, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	h.ok("own", "session.prompt", attachPrompt(v.ID, "look at this", b.AttachmentID))

	path := filepath.Join(h.folder(v.ID), b.AttachmentID+"-screenshot.png")
	if h.typed(v.ID) != "look at this\n"+path+"\r" {
		t.Error("want the text and then the absolute path on its own line")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Fatalf("the file is not complete: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
	if names := h.files(v.ID); len(names) != 1 {
		t.Errorf("%d files, want only the used attachment", len(names))
	}
	if n := len(h.events(v.ID, "user_prompt")); n != 1 {
		t.Errorf("%d user_prompt events", n)
	}
}

func TestF14_promptWithAnAttachmentIsRecordedWithoutThePath(t *testing.T) {
	clk := clock.NewFake(time.Now())
	h := newAttachHarness(t, func(c *Config) { c.Clock = clk })
	h.reports = false
	v := h.ownSession(storeProject, "unreported")
	id := h.attach(v.ID, "a.png", "bytes")
	h.until("the sweeper's wait", func() bool { return clk.Pending() == 1 })

	done := make(chan error, 1)
	go func() {
		_, err := h.s.promptWith(context.Background(), v.ID, promptSpec{text: "look", byDevice: "Own phone", attachments: []string{id}})
		done <- err
	}()
	h.until("the wait for the report", func() bool { return clk.Pending() == 3 })
	full := "look\n" + filepath.Join(h.folder(v.ID), id+"-a.png")
	if h.typed(v.ID) != full+"\r" {
		t.Error("the agent did not get the text and the path")
	}
	if text, device, ok := h.s.sentPrompt(v.ID, full); !ok || text != "look" || device != "Own phone" {
		t.Error("sentPrompt does not give the member's own text for the typed one")
	}
	if p := h.s.sentFor(v.ID, full); p == nil || !slices.Equal(p.attachments, []string{id}) {
		t.Error("the typed prompt is not found with its attachment")
	}
	if h.s.sentFor(v.ID, "something else") != nil {
		t.Error("an unknown report is taken for the typed prompt")
	}
	for i := range submitTries {
		clk.Advance(submitWait)
		// The wait for the report, that for the next Enter while there is one, and the sweeper.
		want := 3
		if i == submitTries-1 {
			want = 2
		}
		h.until("the next wait for the report", func() bool { return clk.Pending() == want })
	}
	clk.Advance(confirmWait)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	list := h.events(v.ID, "user_prompt")
	if len(list) != 1 {
		t.Fatalf("%d user_prompt events", len(list))
	}
	got := decodeInto[attachedEvent](t, list[0].Payload)
	if got.Text != "look" || !slices.Equal(got.Attachments, []string{id}) {
		t.Error("the card does not hold the own text and the ids")
	}
	if strings.Contains(string(list[0].Payload), "a.png") {
		t.Error("the card holds a path")
	}
}

func TestF14_aReportOfTheTypedOrTheOwnTextConfirmsThePrompt(t *testing.T) {
	for _, c := range []struct {
		name, text string
		own        bool // the event already holds the member's text, as the intake makes it
	}{
		{"typed", "look", false},
		{"own", "look", true},
		{"typed without text", "", false},
		{"own without text", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newAttachHarness(t)
			h.reports = false
			v := h.ownSession(storeProject, "reported")
			id := h.attach(v.ID, "a.png", "bytes")
			type result struct {
				seq int64
				err error
			}
			done := make(chan result, 1)
			go func() {
				seq, err := h.s.promptWith(context.Background(), v.ID, promptSpec{text: c.text, byDevice: "", attachments: []string{id}})
				done <- result{seq, err}
			}()
			h.until("the typed prompt", func() bool { return strings.HasSuffix(h.typed(v.ID), "\r") })
			full := strings.TrimSuffix(h.typed(v.ID), "\r")
			path := filepath.Join(h.folder(v.ID), id+"-a.png")
			want := path
			if c.text != "" {
				want = c.text + "\n" + path
			}
			if full != want {
				t.Fatal("the typed text is not the text and the path")
			}

			reported, attachments := full, []string{}
			if c.own {
				text, _, ok := h.s.sentPrompt(v.ID, full)
				if !ok || text != c.text {
					t.Fatal("sentPrompt does not give the member's own text")
				}
				reported, attachments = text, h.s.sentFor(v.ID, full).attachments
			}
			payload, err := json.Marshal(map[string]any{"text": reported, "attachments": attachments, "by_device": nil, "queued": false})
			if err != nil {
				t.Fatal(err)
			}
			seq, err := h.s.Append(context.Background(), v.ID, agent.Event{Kind: "user_prompt", Payload: payload})
			if err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err != nil || got.seq != seq {
				t.Fatalf("the prompt was not confirmed by the report: %v", got.err)
			}
			if n := len(h.events(v.ID, "user_prompt")); n != 1 {
				t.Errorf("%d user_prompt events, want one", n)
			}
		})
	}
}

func TestF14_aReportWithPictureMarksIsOfThePromptThatWasTyped(t *testing.T) {
	const a, b = "/data/att_1-a.png", "/data/att_2-notes.txt"
	for _, c := range []struct {
		name, text, typed, got string
		pictures               int
		want                   bool
	}{
		{"a picture", "look", "look\n" + a, " look", 1, true},
		{"a picture without a text", "", a, "", 1, true},
		{"a picture and another file", "look", "look\n" + a + "\n" + b, " look\n" + b, 1, true},
		{"another text", "look", "look\n" + a, " stop", 1, false},
		{"more pictures than were sent", "look", "look\n" + a, " look", 2, false},
		{"fewer pictures than were sent", "look", "look\n" + a + "\n" + b, " look", 1, false},
		{"a prompt without attachments", "look", "look", " look", 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &sentText{text: c.text, typed: c.typed}
			if got := p.pictured(c.got, c.pictures); got != c.want {
				t.Errorf("pictured = %v, want %v", got, c.want)
			}
		})
	}
}

func TestF14_aPictureIsRecordedOnceWithTheOwnTextAndItsId(t *testing.T) {
	h := newAttachHarness(t)
	h.reports = false
	v := h.ownSession(storeProject, "pictured")
	id := h.attach(v.ID, "a.png", "bytes")
	done := make(chan error, 1)
	go func() {
		_, err := h.s.promptWith(context.Background(), v.ID, promptSpec{text: "look", byDevice: "Own phone", attachments: []string{id}})
		done <- err
	}()
	h.until("the typed prompt", func() bool { return strings.HasSuffix(h.typed(v.ID), "\r") })
	payload, p := h.s.asTyped(v.ID, agent.Event{Kind: "user_prompt",
		Payload: json.RawMessage(`{"text":"[Image #1] look","attachments":[],"by_device":null,"queued":false}`), Pictures: 1, Bare: " look"})
	if p == nil {
		t.Fatal("the report is not taken for the typed prompt")
	}
	got := decodeInto[attachedEvent](t, payload)
	if got.Text != "look" || !slices.Equal(got.Attachments, []string{id}) {
		t.Error("the card does not hold the own text and the id")
	}
	seq, err := h.s.Append(context.Background(), v.ID, agent.Event{Kind: "user_prompt", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	h.s.reported(p, seq)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(h.events(v.ID, "user_prompt")); n != 1 {
		t.Errorf("%d user_prompt events, want one", n)
	}
}

func TestF14_attachmentNamesAreMadeSafe(t *testing.T) {
	long := strings.Repeat("a", 200)
	for _, c := range []struct{ label, in, want string }{
		{"parent folders", "../../x", "x"},
		{"backslashes", `..\..\y.txt`, "y.txt"},
		{"device name", "CON", "CON"},
		{"empty", "", "file"},
		{"newline", "a\nb.png", "a_b.png"},
		{"dots", "..", "file"},
		{"folder", "x/", "file"},
		{"spaces and marks", "my shot: 1?.png", "my_shot__1_.png"},
		{"not ASCII", "caf\u00e9.png", "caf_.png"},
		{"long", long + ".png", long[:76] + ".png"},
		{"long extension", "a." + long, "a." + long[:78]},
	} {
		t.Run(c.label, func(t *testing.T) {
			h := newAttachHarness(t)
			v := h.ownSession(storeProject, "names")
			id := h.attach(v.ID, c.in, "bytes")
			want := []string{id + "-" + c.want, id + ".unused"}
			slices.Sort(want)
			if got := h.files(v.ID); !slices.Equal(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
		})
	}
}

func TestF14_attachBeginRefusals(t *testing.T) {
	t.Run("another member", func(t *testing.T) {
		h := newAttachHarness(t)
		v := h.ownSession(storeProject, "mine")
		for _, who := range []string{"owner", "admin", "other", "viewer", "outsider"} {
			h.refused(who, "session.attach.begin", attachParams(v.ID, "a.png", 1), "permission_denied")
		}
		if len(h.grants()) != 0 {
			t.Error("a refused call granted a channel")
		}
	})
	t.Run("size", func(t *testing.T) {
		h := newAttachHarness(t)
		v := h.ownSession(storeProject, "sized")
		for _, size := range []int{-1, 0, attachmentMax + 1} {
			h.refused("own", "session.attach.begin", attachParams(v.ID, "a.png", size), "invalid_argument")
		}
		if len(h.grants()) != 0 {
			t.Error("a refused call granted a channel")
		}
		h.announce(v.ID, "a.png", attachmentMax)
	})
	t.Run("ended session", func(t *testing.T) {
		h := newAttachHarness(t)
		v := h.ownSession(storeProject, "over")
		id := h.attach(v.ID, "a.png", "bytes")
		if _, err := h.s.End(context.Background(), v.ID); err != nil {
			t.Fatal(err)
		}
		h.refused("own", "session.attach.begin", attachParams(v.ID, "a.png", 1), "failed_precondition")
		h.refused("own", "session.prompt", attachPrompt(v.ID, "look", id), "failed_precondition")
		if len(h.grants()) != 1 {
			t.Error("a refused call granted a channel")
		}
	})
}

func TestF14_aWrongSizeOrABrokenChannelLeavesNoFile(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name string
		ctx  context.Context
		r    io.Reader
	}{
		{"short", context.Background(), strings.NewReader("abc")},
		{"long", context.Background(), strings.NewReader("abcdefgh")},
		{"reset", context.Background(), io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(errors.New("reset")))},
		{"cancelled", cancelled, strings.NewReader("abcde")},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newAttachHarness(t)
			v := h.ownSession(storeProject, "broken")
			b := h.announce(v.ID, "a.png", 5)
			if err := h.s.ReceiveAttachment(c.ctx, b.Upload, c.r); err == nil {
				t.Fatal("want a refusal")
			}
			if n := len(h.files(v.ID)); n != 0 {
				t.Errorf("%d files are left", n)
			}
			if h.s.OwnsUpload(b.Upload) {
				t.Error("the upload is still open")
			}
			h.refused("own", "session.prompt", attachPrompt(v.ID, "look", b.AttachmentID), "not_found")
			if h.typed(v.ID) != "" {
				t.Error("a refused prompt was typed")
			}
		})
	}
}

func TestF14_promptRefusesAnAttachmentThatIsNotItsOwn(t *testing.T) {
	h := newAttachHarness(t)
	first := h.ownSession(storeProject, "first")
	second := h.ownSession(storeProject, "second")
	theirs := h.attach(first.ID, "a.png", "bytes")
	mine := h.attach(second.ID, "b.png", "bytes")
	incomplete := h.announce(second.ID, "c.png", 5).AttachmentID
	for _, bad := range []string{theirs, incomplete, "att_01J0000000000000000000000A"} {
		h.refused("own", "session.prompt", attachPrompt(second.ID, "look", mine, bad), "not_found")
	}
	// The schema refuses what is not an attachment id, and so does the resolver on its own.
	for _, bad := range []string{"../" + mine, ""} {
		h.refused("own", "session.prompt", attachPrompt(second.ID, "look", mine, bad), "invalid_argument")
		if _, err := h.s.resolveAttachments(context.Background(), second.ID, []string{mine, bad}); !errors.Is(err, errNoAttachment) {
			t.Errorf("resolveAttachments: %v", err)
		}
	}
	if h.typed(second.ID) != "" {
		t.Error("a refused prompt was typed")
	}
	// A refused prompt marks nothing as used.
	if !slices.Contains(h.files(first.ID), theirs+".unused") || !slices.Contains(h.files(second.ID), mine+".unused") {
		t.Error("a refused prompt marked an attachment as used")
	}
}

func TestF14_atMostTwentyAttachmentsWait(t *testing.T) {
	h := newAttachHarness(t)
	v := h.ownSession(storeProject, "many")
	sent := h.attach(v.ID, "a.png", "bytes")
	for range waitingMax - 1 {
		h.announce(v.ID, "b.png", 5)
	}
	h.refused("own", "session.attach.begin", attachParams(v.ID, "c.png", 5), "resource_exhausted")
	h.ok("own", "session.prompt", attachPrompt(v.ID, "look", sent))
	h.announce(v.ID, "c.png", 5)
}

func TestF14_onlyAnnouncedUploadsAreOwned(t *testing.T) {
	h := newAttachHarness(t)
	v := h.ownSession(storeProject, "owned")
	// An id of fs.upload.begin must still go to the file uploads.
	const unknown = "u_01J0000000000000000000000A"
	if h.s.OwnsUpload(unknown) {
		t.Error("an unknown upload is owned")
	}
	if err := h.s.ReceiveAttachment(context.Background(), unknown, strings.NewReader("x")); err == nil {
		t.Error("an unknown upload was received")
	}
	b := h.announce(v.ID, "a.png", 1)
	if !h.s.OwnsUpload(b.Upload) {
		t.Error("an announced upload is not owned")
	}
	if err := h.s.ReceiveAttachment(context.Background(), b.Upload, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if h.s.OwnsUpload(b.Upload) {
		t.Error("a finished upload is still owned")
	}
}

func TestF14_unusedAttachmentsAreRemovedAfterADay(t *testing.T) {
	h := newAttachHarness(t)
	v := h.ownSession(storeProject, "old")
	used := h.attach(v.ID, "used.png", "bytes")
	h.ok("own", "session.prompt", attachPrompt(v.ID, "look", used))
	stale := h.attach(v.ID, "stale.png", "bytes")
	fresh := h.attach(v.ID, "fresh.png", "bytes")
	old := time.Now().Add(-unusedKeep - time.Hour)
	for _, name := range []string{used + "-used.png", stale + "-stale.png", stale + ".unused"} {
		if err := os.Chtimes(filepath.Join(h.folder(v.ID), name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.s.sweepAttachments(); err != nil {
		t.Fatal(err)
	}
	want := []string{used + "-used.png", fresh + "-fresh.png", fresh + ".unused"}
	slices.Sort(want)
	if got := h.files(v.ID); !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}

	// The folder goes with the session.
	if err := h.s.pruneSession(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.folder(v.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the attachment folder is still there: %v", err)
	}
}

func TestF14_attachBeginIsUnavailableWithTheSwitchOff(t *testing.T) {
	h := newAttachHarness(t, func(c *Config) { c.Features = nil })
	const id = "00000000-0000-4000-8000-000000000000"
	h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub-agent', 'off', 'awaiting_input', '', 1, 1, 1)`, id, storeProject, rpcOwn)
	h.refused("own", "session.attach.begin", attachParams(id, "a.png", 1), "unavailable")
	if len(h.grants()) != 0 || len(h.files(id)) != 0 {
		t.Error("something was granted or written")
	}
}
