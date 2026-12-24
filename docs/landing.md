# Landing

Landing moves a session's commits into the project's default branch, one session at a time in each project.

This page describes **Queue** mode. An owner or admin sets the mode in the app: open the project, then **Settings**, then **Landing**, and choose **Queue** or **Pull request**. A new project starts with **Queue**. For the other mode, see [Pull requests](pull-requests.md).

## Turn the feature on

Add `"agent:claude-code"`, `"sessions"`, `"git"` and `"landing"` to the `features` list in the server's `config.json`, then restart the server.

## The promise

**Main only moves forward.** Landing only ever moves the default branch to a commit that descends from where it was, and it never force-pushes it. There is one exception: if landing has moved the branch and the push then fails, it takes back its own unpushed move. It does that only if the branch is still where landing put it, so commits made by anyone else are never dropped.

## Land a session

1. Make sure the agent has finished and committed its work.
2. Open the session menu and choose **Land**. An ended session has a **Land** button on its card.
3. Follow it under the project's **Git**, then **Landing queue**.

Only the member whose session it is can land it, and the session needs its own branch.

## The seven steps

1. **Check the worktree.** It must have no uncommitted changes. The entry then waits its turn.
2. **Update the default branch.** The server fetches and fast-forwards it. If the main checkout is on that branch, it must have no uncommitted changes.
3. **Rebase** the session's branch onto it. No merge commits are made, and commits that become empty are dropped.
4. **Resolve conflicts,** if there are any. The agent resolves them, and you approve or reject the result.
5. **Run the check** named by `check` in the worktree's [project file](project-file.md). Without one, the app shows `No checks configured` and goes on.
6. **Fast-forward** the default branch to the session's commits.
7. **Push,** unless `push_on_land` is false or the project has no remote named `origin`.

## Every state

| State | In the app | What it means | What to do |
| --- | --- | --- | --- |
| `queued` | Queued | It waits for the entries ahead of it. | Wait, or **Cancel landing**. |
| `rebasing` | Rebasing | The branch is being updated and rebased. | Wait, or cancel. |
| `conflict` | Conflict | The rebase stopped on conflicting files. | Nothing. The agent is asked to resolve them. |
| `resolving` | Resolving | The agent is editing the conflicting files. | Watch the session, or cancel. |
| `awaiting_review` | Review needed | The agent's resolution waits for you. The project's queue waits too. | Read the diff, then **Approve** or **Reject**. |
| `checking` | Checking | The check is running. | Wait, or cancel. |
| `checks_failed` | Checks failed | The check did not pass. The rebase was undone and the default branch is unchanged. | **Ask the agent to fix**, then **Retry**. |
| `pushing` | Pushing | The result is being pushed. It can no longer be cancelled. | Wait. |
| `pr_open` | Pull request open | A [pull request](pull-requests.md) is open on GitHub. | Review and merge it. |
| `landed` | not listed in the queue | The work is in the default branch. | Nothing. |
| `cancelled` | not listed in the queue | Someone cancelled it, or its pull request was closed. | Choose **Land** again if you still want it. |
| `needs_attention` | Needs attention, or Stopped | It could not go on. The card says why. | Fix the cause, then **Retry** or cancel. |

## Retry and cancel

**Retry** puts the entry at the end of the queue, and it runs again from the first step.

**Cancel landing** undoes a rebase in progress, and interrupts the agent if it is resolving. The member of the session or an admin may cancel; the app shows the buttons to the session's member. If git has left a lock in the worktree, the server says `A git lock is left in this worktree, so the rebase cannot be undone yet.` and keeps trying every minute.

## Resolving conflicts

A parked or ended session is resumed for this. The agent gets 30 minutes and at most five rounds. New files it leaves unstaged are moved to the server's trash.

In the review, secrets are masked and a diff over 16 KiB is shown as cut. You can approve a cut diff, so read the files in the session first. A resolution with no diff to show cannot be approved in the app.

**Reject** aborts the rebase and leaves the branch as it was.

**Ask the agent to fix** puts the end of the check's output into the session's message box. Nothing is sent until you send it.

## When the main checkout has changes

The entry stops, and the app offers **Stash and continue**. It runs `git stash push --include-untracked` in the main checkout, so your uncommitted and untracked files leave the folder. They are **not** put back. The stash is named `landing <id>`.

1. After the landing, find the stash in the main checkout.

```sh
git stash list
```

It prints:

```text
stash@{0}: On main: landing lnd_7q2m
```

2. Put the changes back with the number from the list.

```sh
git stash apply 'stash@{0}'
```

It prints the state of your checkout, and keeps the stash.

## After a restart

A landing that was rebasing, checking or pushing goes back to the front of the queue. One with a conflict in progress is undone and needs attention. Finished entries are listed for 30 days. The output of a check, with known secret values masked and very long lines left out, is kept on the server for 30 days, up to 20 MiB, in `logs/landing/<landing id>.log` in the data folder.

## Messages

| Message | What to do |
| --- | --- |
| `The worktree has 2 uncommitted file(s).` | Commit them, or have the agent do it. |
| `This session already has a landing that is not finished.` | Retry or cancel that one. |
| `This session has no branch of its own to land.` | Only isolated sessions can land. |
| `This session has no changes to land.` | There is nothing to do. |
| `The session is still working. Wait for it to finish.` | Retry when the turn ends. |
| `A rebase is already in progress in this worktree.` | Finish or abort it in a terminal, then retry. |
| `The worktree is not on the session's branch.` | Check out the session's branch in the worktree. |
| `The worktree of this session is not there.` | The folder was removed, so it cannot land. |
| `Your branch and the remote have both moved on.` | The default branch has diverged. Reconcile it in a terminal. |
| `A session's worktree is using the default branch.` | Switch that worktree to its own branch. |
| `This project has no default branch.` | Set one up in the repository. |
| `The remote rejected the push: ...` | The server tried three times. Read the remote's words. |
| `The default branch kept moving while this session's work was checked.` | Retry. |
| `The push failed and the default branch could not be put back, so it still holds this session's commits, which are not pushed.` | Check the main checkout in a terminal. |
| `The checks failed with exit code 1.` | Fix the code or the check. |
| `The checks were stopped, because they ran for more than 900 seconds.` | Raise `check_timeout_s` or speed up the check. |
| `The checks changed files.` | Make the check leave tracked files alone. The changes were reset. |
| `The agent did not finish within 30 minutes.` | Resolve in a terminal, or retry. |
| `The conflicts were not resolved after five rounds.` | Resolve them yourself. |
| `The agent left conflict markers in the files.` | Retry. |
| `The resolution was rejected.` | Change the work, then retry. |
| `Only the member of this session can do this.` | Ask that member. |

A notification tells you when a resolution needs approval, the checks fail, the work lands or a landing needs attention.
