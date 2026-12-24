package daemon

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/approval"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/worktree"
)

func init() { Register(Module{Name: "session", Order: OrderSession, Init: initSession}) }

// sweepTimeout bounds the repair of the worktree records at the start.
const sweepTimeout = 30 * time.Second

// initSession builds the masker and the worktree and session services, registers the
// session methods on the core router behind the sessions switch and provides all three. With
// the switch on it also makes the session service the handler of the hook calls, starts the
// overlap watcher and, in the background, the sweep of worktree records. It starts and
// resumes no session. The session_id scope resolver is the one the terminal module sets.
func initSession(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the session module needs the services of the core module")
	}
	terminals, ok1 := Lookup[*terminal.Manager](d)
	auth, ok2 := Lookup[*agentauth.Service](d)
	hooks, ok3 := Lookup[*hook.Server](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the session module needs the terminal, agent and hook modules")
	}
	// Hooks and fsmonitor are off, as for the projects service: a repository's own
	// configuration must never start a program.
	runner, err := git.New(git.Options{Logger: d.Log, Config: []git.ConfigPair{
		{Key: "core.fsmonitor", Value: "false"},
		{Key: "core.hooksPath", Value: os.DevNull},
	}})
	if err != nil {
		return err
	}
	clk := clock.Real{}
	trees, err := worktree.New(worktree.Config{
		DB: db, Git: runner, Clock: clk, Logger: d.Log, DataDir: d.Layout.Data,
		// A removed worktree stops its services. The service module starts after this one.
		BeforeRemove: func(ctx context.Context, projectID, dir string) error {
			if services, ok := Lookup[*service.Service](d); ok {
				return services.StopWorkdir(ctx, projectID, dir)
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	// The services that hold secrets register their values here when they start.
	masker := redact.New()
	svc, err := session.New(session.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Notifier: notifier, Features: features,
		Terminals: terminals, Auth: auth, Hooks: hooks, Worktrees: trees, DataDir: d.Layout.Data,
		Masker: masker, Approvals: lazyApprovals{d}, Push: lazyPush{d}, Grant: conn.Grant,
	})
	if err != nil {
		return err
	}
	// Stops run in reverse, so the sessions end before the terminals they run in.
	d.OnStop(svc.Close)
	svc.Register(router, baseCheck(runner))
	svc.RegisterEventMethods(router)
	// After the event methods: a request for a session's events holds back its pushes.
	svc.RecordViewing(router)
	if features.On(feature.Sessions) {
		hooks.SetHandler(svc)
		if err := startWorktreeWork(d, svc, trees, features, clk); err != nil {
			return err
		}
	}
	return errors.Join(Provide(d, svc), Provide(d, trees), Provide(d, masker))
}

// lazyApprovals is the approval service, which starts after the sessions and so is looked
// up when it is needed. Without it a request is left to the agent's own prompt.
type lazyApprovals struct{ d *Deps }

func (l lazyApprovals) Ask(ctx context.Context, sess session.Session, req agent.ApprovalRequest) (agent.Decision, error) {
	svc, ok := Lookup[*approval.Service](l.d)
	if !ok {
		return agent.Decision{Behavior: "terminal"}, errors.New("daemon: there is no approval service")
	}
	return svc.Ask(ctx, sess, req)
}

func (l lazyApprovals) Withdraw(ctx context.Context, sessionID, reason string) {
	if svc, ok := Lookup[*approval.Service](l.d); ok {
		svc.Withdraw(ctx, sessionID, reason)
	}
}

// lazyPush is the push sender, which starts after the sessions and so is looked up when a
// push is due.
type lazyPush struct{ d *Deps }

var errNoPush = errors.New("daemon: there is no push sender")

func (l lazyPush) Notify(ctx context.Context, deviceIDs []string, category string, c push.Content) error {
	n, ok := Lookup[*push.Notifier](l.d)
	if !ok {
		return errNoPush
	}
	return n.Notify(ctx, deviceIDs, category, c)
}

func (l lazyPush) Withdraw(ctx context.Context, deviceID, collapse string) error {
	n, ok := Lookup[*push.Notifier](l.d)
	if !ok {
		return errNoPush
	}
	return n.Withdraw(ctx, deviceID, collapse)
}

// startWorktreeWork connects the overlap watcher to the sessions and sweeps the worktree
// records. The sweep runs in the background: the daemon must answer soon after its start.
// Both are stopped before the sessions.
func startWorktreeWork(d *Deps, svc *session.Service, trees *worktree.Service, features *feature.Set, clk clock.Clock) error {
	watcher, err := worktree.NewWatcher(worktree.WatcherConfig{
		Service: trees, Sessions: svc.Watched, OnChange: svc.OverlapsChanged,
		Features: features, Clock: clk, Logger: d.Log,
	})
	if err != nil {
		return err
	}
	d.OnStop(watcher.Close)
	svc.TouchOnEdit(watcher.Touch)
	watcher.Start(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), sweepTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := trees.Sweep(ctx); err != nil && !errors.Is(ctx.Err(), context.Canceled) {
			d.Log.Warn("worktree records not swept", "error", err)
		}
	}()
	d.OnStop(func() error {
		cancel()
		<-done
		return nil
	})
	return nil
}

// baseCheck refuses a base that names no commit of the repository, as the worktree service
// does when it creates the worktree, but before a session exists.
func baseCheck(runner *git.Runner) session.BaseCheck {
	refuse := func(code, message string) error {
		return &rpc.Error{Code: -32000, DataCode: code, Message: message}
	}
	return func(ctx context.Context, dir, base string) error {
		if !strings.ContainsFunc(base, unicode.IsControl) {
			_, err := runner.RevParse(ctx, dir, "--verify", "--quiet", "--end-of-options", base+"^{commit}")
			if err == nil {
				return nil
			}
			if _, said := errors.AsType[*git.Error](err); !said {
				return err
			}
		}
		res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "rev-list", Args: []string{"--max-count=1", "--all"}, ReadOnly: true})
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(res.Stdout)) == "" {
			return refuse("failed_precondition", "This project has no commits yet. Make a first commit, then start a session.")
		}
		return refuse("invalid_argument", "The base branch was not found in this project.")
	}
}
