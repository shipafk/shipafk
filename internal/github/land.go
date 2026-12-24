// Landing by pull request: the mode "pr" of internal/landing.
//
// Land pushes the session's branch, opens its pull request and leaves the entry in pr_open,
// which holds no slot of the queue. A watcher then asks GitHub about the open entries and ends
// them. Nothing here merges a pull request, forces a push or deletes a branch.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

// ModeName is the landing mode this package serves.
const ModeName = "pr"

const (
	landRemote     = "origin"
	maxPullTitle   = 256  // characters
	maxPullText    = 8000 // characters of a body
	maxDraftLog    = 200  // commits a draft reads
	landRemoteSaid = 4096 // characters of the remote's own words in a reason

	watchTick    = 2 * time.Second // how often the watcher looks at what is due
	watchBusy    = 30 * time.Second
	watchIdle    = 5 * time.Minute // with no device connected
	forwardTries = 3               // looks before a merged entry lands without its main checkout

	reasonClosed    = "The pull request was closed without merging."
	reasonNotMoved  = "The pull request is merged, but the default branch of the main checkout was not moved. "
	reasonMainDirty = reasonNotMoved + "The main checkout has uncommitted changes."
)

var (
	errLandNotPR     = landError("failed_precondition", "This project does not land by pull request.")
	errLandNotYours  = landError("permission_denied", "Only the member of this session can do this.")
	errLandNoBranch  = landError("failed_precondition", "This session has no branch of its own to land.")
	errLandNoFolder  = landError("failed_precondition", "The worktree of this session is not there.")
	errLandDirty     = landError("failed_precondition", "The worktree has uncommitted changes.")
	errLandNoChanges = landError("failed_precondition", "This session has no changes to land.")
	errLandNoBase    = landError("failed_precondition", "This project has no default branch.")
	errLandFork      = landError("failed_precondition", "This project's repository is a fork. Pull requests from forks are not supported.")
	errLandTitle     = landError("invalid_argument", "Write a title of at most 256 characters.")
	errLandBody      = landError("invalid_argument", "The description can have at most 8,000 characters.")
	errLandAnswer    = landError("unavailable", "GitHub sent an answer that could not be read. Try again.")

	openedPull = regexp.MustCompile(`/pull/([0-9]+)`)
)

func landError(code, message string) *rpc.Error {
	return &rpc.Error{Code: -32000, DataCode: code, Message: message}
}

// pullText is the title and body of a pull request.
type pullText struct{ title, body string }

// landGH runs the GitHub command line; stdin is nil when the command reads nothing.
type landGH func(ctx context.Context, memberID, dir string, stdin []byte, args ...string) ([]byte, error)

// landState is what one service holds for its pull requests.
type landState struct {
	mu     sync.Mutex
	gh     landGH              // nil: the service's own calls
	texts  map[string]pullText // by landing: what the member edited
	forced map[string]bool     // by project: to be looked at now
	stop   context.CancelFunc  // of the watcher; nil until Start
	done   chan struct{}       // closed when the watcher has returned
	kick   chan struct{}
}

// landStates maps a *Service to its *landState.
var landStates sync.Map

func (s *Service) landState() *landState {
	v, _ := landStates.LoadOrStore(s, &landState{
		texts: map[string]pullText{}, forced: map[string]bool{}, kick: make(chan struct{}, 1),
	})
	return v.(*landState)
}

func (s *Service) landCall(ctx context.Context, memberID, dir string, stdin []byte, args ...string) ([]byte, error) {
	st := s.landState()
	st.mu.Lock()
	gh := st.gh
	st.mu.Unlock()
	switch {
	case gh != nil:
		return gh(ctx, memberID, dir, stdin, args...)
	case stdin != nil:
		return s.runInput(ctx, memberID, dir, stdin, args...)
	}
	return s.run(ctx, memberID, dir, args...)
}

// prMode lands an entry by opening a pull request.
type prMode struct{ s *Service }

var _ landing.Mode = prMode{}

// Land pushes the session's branch and opens its pull request.
func (m prMode) Land(ctx context.Context, l landing.Landing) (string, landing.Detail, error) {
	return m.s.openPull(ctx, l)
}

// Mode returns how entries of the mode ModeName are landed.
func (s *Service) Mode() landing.Mode { return prMode{s} }

// CreatePull opens the pull request of a session for the member memberID, with the title and
// body the member edited. It queues the session, and Land opens the pull request.
func (s *Service) CreatePull(ctx context.Context, sessionID, memberID, title, body string) (landing.Landing, error) {
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > maxPullTitle || strings.ContainsAny(title, "\x00\r\n") {
		return landing.Landing{}, errLandTitle
	}
	if utf8.RuneCountInString(body) > maxPullText || strings.ContainsRune(body, 0) {
		return landing.Landing{}, errLandBody
	}
	v, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil {
		return landing.Landing{}, err
	}
	if memberID == "" || v.MemberID != memberID {
		return landing.Landing{}, errLandNotYours
	}
	p, err := s.cfg.Projects(ctx, v.ProjectID)
	if err != nil {
		return landing.Landing{}, err
	}
	// Any other project would be queued to be merged.
	if p.Landing != ModeName {
		return landing.Landing{}, errLandNotPR
	}
	if err := s.Connected(ctx, memberID); err != nil {
		return landing.Landing{}, err
	}

	// Held over Enqueue, so that Land, which may start before Enqueue returns, finds the text.
	st := s.landState()
	st.mu.Lock()
	defer st.mu.Unlock()
	l, err := s.cfg.Landing.Enqueue(ctx, sessionID, memberID)
	if err != nil {
		return landing.Landing{}, err
	}
	st.texts[l.ID] = pullText{title, body}
	return l, nil
}

// commitText is the subject and body of one commit.
type commitText struct{ subject, body string }

// openPull is where both ways of landing end. Nothing is pushed until every check has passed.
func (s *Service) openPull(ctx context.Context, l landing.Landing) (string, landing.Detail, error) {
	fail := func(err error) (string, landing.Detail, error) { return "", landing.Detail{}, err }

	v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
	if err != nil {
		return fail(err)
	}
	p, err := s.cfg.Projects(ctx, l.ProjectID)
	if err != nil {
		return fail(err)
	}
	if err := s.Connected(ctx, v.MemberID); err != nil {
		return fail(err)
	}
	if p.DefaultBranch == "" {
		return fail(errLandNoBase)
	}
	if !v.Isolated || v.Branch == "" || v.Branch == p.DefaultBranch {
		return fail(errLandNoBranch)
	}
	if _, err := os.Stat(v.Workdir); errors.Is(err, fs.ErrNotExist) {
		return fail(errLandNoFolder)
	}
	clean, err := s.cfg.Git.Clean(ctx, v.Workdir)
	if err != nil {
		return fail(err)
	}
	if !clean {
		return fail(errLandDirty)
	}
	runner, err := s.cfg.Git.Runner(ctx, v.MemberID)
	if err != nil {
		return fail(err)
	}
	commits, err := aheadCommits(ctx, runner, p, v.Branch)
	if err != nil {
		return fail(err)
	}
	if len(commits) == 0 {
		return fail(errLandNoChanges)
	}
	if err := s.wantNoFork(ctx, v.MemberID, p.Dir); err != nil {
		return fail(err)
	}

	// Full ref names: a branch name that starts with '+' must not turn the refspec into one
	// that overwrites.
	ref := "refs/heads/" + v.Branch
	res, err := runner.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "push", Args: []string{
		"--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--no-signed", landRemote, ref + ":" + ref}})
	if err != nil {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if said := landPushRejection(res); said != "" {
			return landing.StateNeedsAttention, landing.Detail{Reason: said}, nil
		}
		if gitErr, ok := errors.AsType[*git.Error](err); ok {
			return fail(landError("failed_precondition", "The push failed: "+git.StripCredentials(gitErr.Error())))
		}
		return fail(err)
	}

	number, err := s.findPull(ctx, v.MemberID, p.Dir, v.Branch)
	if err != nil {
		return fail(err)
	}
	if number == 0 {
		if number, err = s.createPull(ctx, v.MemberID, p, v.Branch, s.textOf(l.ID, v, commits)); err != nil {
			return fail(err)
		}
	}
	// The pull request exists by now, so a cancel must not lose its number.
	if err := s.cfg.Landing.SetPRNumber(context.WithoutCancel(ctx), l.ID, number); err != nil {
		return fail(err)
	}
	s.forgetText(l.ID)
	return landing.StatePROpen, landing.Detail{}, nil
}

// aheadCommits reads the commits of branch that the default branch does not have, the oldest
// first. The default branch is the one of the remote as it was last fetched, or the local one
// when there is none.
func aheadCommits(ctx context.Context, runner *git.Runner, p Project, branch string) ([]commitText, error) {
	base := "refs/remotes/" + landRemote + "/" + p.DefaultBranch
	res, err := runner.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "for-each-ref", Args: []string{"--format=%(objectname)", base}})
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(res.Stdout))) == 0 {
		base = "refs/heads/" + p.DefaultBranch
	}
	res, err = runner.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "log", Args: []string{
		"--reverse", "--max-count=" + strconv.Itoa(maxDraftLog), "--no-show-signature", "-z", "--format=%s%x00%b",
		base + "..refs/heads/" + branch, "--"}})
	if err != nil {
		return nil, err
	}
	// Each commit is two fields, each ended by NUL. Output that was cut loses its last ones.
	fields := strings.Split(strings.ToValidUTF8(string(res.Stdout), "\uFFFD"), "\x00")
	var commits []commitText
	for i := 0; i+1 < len(fields); i += 2 {
		commits = append(commits, commitText{fields[i], strings.TrimSpace(fields[i+1])})
	}
	return commits, nil
}

// draftPull is the title and body of a pull request the member did not edit.
func draftPull(sessionName string, commits []commitText) pullText {
	title, body := commits[0].subject, commits[0].body
	if len(commits) > 1 {
		if name := strings.Join(strings.Fields(sessionName), " "); name != "" {
			title = name
		}
		lines := make([]string, len(commits))
		for i, c := range commits {
			lines[i] = "- " + c.subject
		}
		body = strings.Join(lines, "\n")
	}
	if strings.TrimSpace(title) == "" {
		title = "Changes"
	}
	return pullText{firstRunes(title, maxPullTitle), firstRunes(body, maxPullText)}
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// textOf is what the member edited for the entry, and otherwise the draft.
func (s *Service) textOf(landingID string, v session.Session, commits []commitText) pullText {
	st := s.landState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if text, ok := st.texts[landingID]; ok {
		return text
	}
	return draftPull(v.Name, commits)
}

func (s *Service) forgetText(landingID string) {
	st := s.landState()
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.texts, landingID)
}

// wantNoFork refuses a repository that is a fork.
func (s *Service) wantNoFork(ctx context.Context, memberID, dir string) error {
	raw, err := s.landCall(ctx, memberID, dir, nil, "repo", "view", "--json", "isFork")
	if err != nil {
		return err
	}
	var repo struct {
		IsFork *bool `json:"isFork"`
	}
	if json.Unmarshal(raw, &repo) != nil || repo.IsFork == nil {
		return errLandAnswer
	}
	if *repo.IsFork {
		return errLandFork
	}
	return nil
}

// findPull returns the number of the open pull request of branch, and 0 without one.
func (s *Service) findPull(ctx context.Context, memberID, dir, branch string) (int, error) {
	raw, err := s.landCall(ctx, memberID, dir, nil,
		"pr", "list", "--head", branch, "--state", "open", "--json", "number,isCrossRepository")
	if err != nil {
		return 0, err
	}
	var found []struct {
		Number            int  `json:"number"`
		IsCrossRepository bool `json:"isCrossRepository"`
	}
	if json.Unmarshal(raw, &found) != nil {
		return 0, errLandAnswer
	}
	for _, f := range found {
		// A fork may have a branch of the same name.
		if !f.IsCrossRepository && f.Number > 0 {
			return f.Number, nil
		}
	}
	return 0, nil
}

// createPull opens the pull request and returns its number. When that fails although one is
// open by now, such as one opened meanwhile on GitHub, it returns that one.
func (s *Service) createPull(ctx context.Context, memberID string, p Project, branch string, text pullText) (int, error) {
	out, createErr := s.landCall(ctx, memberID, p.Dir, []byte(text.body),
		"pr", "create", "--head", branch, "--base", p.DefaultBranch, "--title", text.title, "--body-file", "-")
	if createErr == nil {
		if m := openedPull.FindAllSubmatch(out, -1); len(m) > 0 {
			if n, err := strconv.Atoi(string(m[len(m)-1][1])); err == nil && n > 0 {
				return n, nil
			}
		}
	}
	number, err := s.findPull(ctx, memberID, p.Dir, branch)
	switch {
	case err == nil && number > 0:
		return number, nil
	case createErr != nil:
		return 0, createErr
	case err != nil:
		return 0, err
	}
	return 0, errLandAnswer
}

// landPushRejection is what the remote answered when it refused the push, and "" when git did
// not get as far as asking it.
func landPushRejection(res git.Result) string {
	var summary string
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 && f[0] == "!" {
			summary = strings.TrimSpace(f[2])
			break
		}
	}
	if summary == "" {
		return ""
	}
	message := []string{"The remote rejected the push: " + summary}
	for _, line := range strings.FieldsFunc(string(res.Stderr), func(c rune) bool { return c == '\n' || c == '\r' }) {
		if said, ok := strings.CutPrefix(line, "remote:"); ok && strings.TrimSpace(said) != "" {
			message = append(message, strings.TrimSpace(said))
		}
	}
	return firstRunes(git.StripCredentials(strings.ToValidUTF8(strings.Join(message, "\n"), "\uFFFD")), landRemoteSaid)
}

// Start begins to watch the open pull requests. The daemon calls it only with the GitHub
// switch on.
func (s *Service) Start() error {
	st := s.landState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.stop, st.done = cancel, make(chan struct{})
	done := st.done
	go func() {
		defer close(done)
		s.watch(ctx, st)
	}()
	return nil
}

// Look makes the watcher look at a project's open pull requests at once.
func (s *Service) Look(projectID string) {
	st := s.landState()
	st.mu.Lock()
	st.forced[projectID] = true
	st.mu.Unlock()
	select {
	case st.kick <- struct{}{}:
	default: // it is about to look anyway
	}
}

// Close stops the watcher and waits for it.
func (s *Service) Close() error {
	v, ok := landStates.Load(s)
	if !ok {
		return nil
	}
	st := v.(*landState)
	st.mu.Lock()
	stop, done := st.stop, st.done
	st.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
	landStates.Delete(s)
	return nil
}

// watcher is what the watching goroutine remembers between its looks.
type watcher struct {
	devices int
	looked  map[string]time.Time // by project: when GitHub was last asked
	failed  map[string]int       // by landing: looks that could not move the main checkout
}

func (s *Service) watch(ctx context.Context, st *landState) {
	w := &watcher{looked: map[string]time.Time{}, failed: map[string]int{}}
	for {
		s.lookDue(ctx, st, w)
		timer := s.cfg.Clock.NewTimer(watchTick)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-st.kick:
		case <-timer.C():
		}
		timer.Stop()
	}
}

// lookDue asks GitHub about each project with open entries whose look is due. Deciding that
// calls only the database.
func (s *Service) lookDue(ctx context.Context, st *landState, w *watcher) {
	st.mu.Lock()
	forced := st.forced
	st.forced = map[string]bool{}
	st.mu.Unlock()

	devices := 0
	if s.cfg.Devices != nil {
		devices = s.cfg.Devices()
	}
	connected := devices > w.devices
	w.devices = devices
	every := watchIdle
	if devices > 0 {
		every = watchBusy
	}

	open, err := s.cfg.Landing.PullEntries(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Error("the open pull requests were not read", "error", err)
		}
		return
	}
	projects := map[string][]landing.Landing{}
	for _, l := range open {
		if l.Mode == ModeName && l.PRNumber > 0 {
			projects[l.ProjectID] = append(projects[l.ProjectID], l)
		}
	}
	// A project that has nothing open is looked at as soon as it has again.
	for projectID := range w.looked {
		if _, ok := projects[projectID]; !ok {
			delete(w.looked, projectID)
		}
	}
	for projectID, entries := range projects {
		last, seen := w.looked[projectID]
		now := s.cfg.Clock.Now()
		if seen && !connected && !forced[projectID] && now.Sub(last) < every {
			continue
		}
		w.looked[projectID] = now
		if err := s.lookProject(ctx, w, projectID, entries); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("the pull requests of a project were not read", "project", projectID, "error", err)
		}
		s.dropTexts(ctx)
	}
}

// dropTexts forgets the edited texts of entries that are finished.
func (s *Service) dropTexts(ctx context.Context) {
	st := s.landState()
	st.mu.Lock()
	defer st.mu.Unlock()
	for id := range st.texts {
		var state string
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT state FROM landings WHERE id = ?`, id).Scan(&state)
		if err == nil && (state == landing.StateLanded || state == landing.StateCancelled) {
			delete(st.texts, id)
		}
	}
}

// pullStates asks GitHub for the state of each number with one call, as the first of the
// members whose call succeeds.
func (s *Service) pullStates(ctx context.Context, dir string, members []string, numbers []int) (map[int]string, error) {
	var query strings.Builder
	query.WriteString("query($owner:String!,$repo:String!){repository(owner:$owner,name:$repo){")
	for _, n := range numbers {
		fmt.Fprintf(&query, "p%d:pullRequest(number:%d){number state} ", n, n)
	}
	query.WriteString("}}")

	var failed error
	for _, memberID := range members {
		if err := s.Connected(ctx, memberID); err != nil {
			failed = err
			continue
		}
		raw, err := s.landCall(ctx, memberID, dir, nil, "api", "graphql",
			"-F", "owner={owner}", "-F", "repo={repo}", "-f", "query="+query.String())
		if err != nil {
			failed = err
			continue
		}
		var answer struct {
			Data struct {
				Repository map[string]*struct {
					Number int    `json:"number"`
					State  string `json:"state"`
				} `json:"repository"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &answer) != nil {
			return nil, errLandAnswer
		}
		states := map[int]string{}
		for _, pr := range answer.Data.Repository {
			if pr != nil {
				states[pr.Number] = pr.State
			}
		}
		return states, nil
	}
	return nil, failed
}

// lookProject ends the entries of one project whose pull requests are merged or closed.
func (s *Service) lookProject(ctx context.Context, w *watcher, projectID string, entries []landing.Landing) error {
	p, err := s.cfg.Projects(ctx, projectID)
	if err != nil {
		return err
	}
	owners := map[string]string{} // by landing
	var members []string
	var numbers []int
	for _, l := range entries {
		v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
		if err != nil {
			return err
		}
		owners[l.ID] = v.MemberID
		if !slices.Contains(members, v.MemberID) {
			members = append(members, v.MemberID)
		}
		if !slices.Contains(numbers, l.PRNumber) {
			numbers = append(numbers, l.PRNumber)
		}
	}
	states, err := s.pullStates(ctx, p.Dir, members, numbers)
	if err != nil {
		return err
	}
	for _, l := range entries {
		var to string
		var detail landing.Detail
		switch states[l.PRNumber] {
		case "MERGED":
			var retry bool
			detail, retry = s.forward(ctx, p, owners[l.ID])
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if retry && w.failed[l.ID]+1 < forwardTries {
				w.failed[l.ID]++
				continue
			}
			to = landing.StateLanded
		case "CLOSED":
			to, detail = landing.StateCancelled, landing.Detail{Reason: reasonClosed}
		default:
			continue
		}
		err := s.cfg.Landing.FinishPull(context.WithoutCancel(ctx), l.ID, to, detail)
		// Cancelled, or taken for an update of its branch, meanwhile.
		if refused, ok := errors.AsType[*rpc.Error](err); ok && refused.DataCode == "conflict" {
			continue
		}
		if err != nil {
			return err
		}
		delete(w.failed, l.ID)
		s.forgetText(l.ID)
	}
	return nil
}

// forward moves the default branch of the main checkout forward after a merge. The detail says
// why it was not moved, and retry that a later look may manage it.
func (s *Service) forward(ctx context.Context, p Project, memberID string) (detail landing.Detail, retry bool) {
	if p.DefaultBranch == "" {
		return landing.Detail{}, false
	}
	defer s.cfg.Git.Lock(p.ID)()
	err := s.cfg.Git.FastForward(gitops.WithMember(ctx, memberID),
		gitops.Root{ProjectID: p.ID, Dir: p.Dir, Main: true}, p.DefaultBranch)
	if err == nil {
		return landing.Detail{}, false
	}
	refused, ok := errors.AsType[*rpc.Error](err)
	if !ok {
		s.cfg.Logger.Error("the default branch was not moved", "project", p.ID, "error", err)
		return landing.Detail{Reason: reasonNotMoved + "The server log has the details."}, true
	}
	switch refused.DataCode {
	case "main_checkout_dirty":
		return landing.Detail{Dirty: true, Reason: reasonMainDirty}, false
	case "failed_precondition", "not_found", "permission_denied":
		return landing.Detail{Reason: reasonNotMoved + refused.Message}, false
	}
	return landing.Detail{Reason: reasonNotMoved + refused.Message}, true
}
