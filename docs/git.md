# Git

You can see and change a project's repository from the app, in the main checkout or in a session's worktree.

## Turn the feature on

Add `"git"` to the `features` list in the server's `config.json`, then restart the server.

Viewers can read the status, diffs, log and branches. Changing anything needs the Member role.

## Commit

1. Open the project's **Git** and choose the main checkout or a session.
2. Read the diffs.
3. **Stage** the files you want, up to 1,000 at a time. **Unstage** takes them back.
4. Write a commit message and choose **Commit** (or **Commit staged files**).

The commit runs the repository's hooks, for at most 5 minutes, and is not signed. Your git name and email from your profile are used. Without them, your display name and an address made from your member id are used.

A list of more than 2,000 changed files is cut.

## Discard

Discarding restores changes that are not staged. An untracked file is moved to the server's trash. Changes to a tracked file that you discard cannot be brought back.

## Branches, fetch, pull and push

- **New branch** and **Check out** work in the main checkout only, on local branches. Checking out `origin/<name>` creates a local branch that follows it. The main checkout must be clean.
- Names that start with `{{cli}}/` are kept for sessions.
- **Fetch** and **Push** use the remote named `origin`. Push never forces, and sets the upstream of a new branch.
- **Pull** works in the main checkout only, and only fast-forwards.

To get work into the default branch from a session, use [Landing](landing.md).

## Messages

| Message | What to do |
| --- | --- |
| `Write a commit message.` or `Nothing is staged to commit.` | Add the message, or stage files. |
| `The head is detached, so create a branch before you commit.` | Choose **Create branch**. |
| `A merge is not finished, so finish or abort it first.` or `A rebase is not finished, so finish or abort it first.` | Do that in a terminal. |
| `The commit failed, and a hook of this repository may have refused it.` | Run the commit in a terminal to see the hook's output. |
| `The commit took longer than 5 minutes and was stopped.` | Commit in a terminal. |
| `Another git command holds a lock on this repository. Try again when it has finished.` | Wait, then try again. |
| `A path with only staged changes was left alone, and nothing was discarded; unstage it first.` | Unstage it. |
| `A file with a merge conflict cannot be discarded.` | Resolve the conflict. |
| `A file that is only marked to be added cannot be discarded; unstage it first.` | Unstage it. |
| `Branch names that start with {{cli}}/ are kept for sessions.` | Use another name. |
| `A session's worktree is using this branch.` | Choose another branch. |
| `The main checkout has uncommitted changes.` | Commit or discard them. |
| `Pull works only in the main checkout.` | Switch to the main checkout. |
| `This branch does not follow a branch on the remote, so there is nothing to pull.` | Push it first. |
| `Your branch and the remote have both moved on.` | Reconcile in a terminal, or choose **Ask the agent**. |
| `Git would have overwritten files that it does not track, so nothing was changed; move them away first.` | Move those files. |
| `The remote has commits that your branch does not have, so nothing was pushed.` | Pull first. |
| `The remote rejected the push: ...` | Read the remote's words. |
| `This project has no remote named origin.` | Add one in a terminal. |
| `A fetch, pull or push is already running for this checkout.` | Wait for it. |
| `You are not signed in to the remote, so connect GitHub or check the server's access to it.` | Sign in or check the server's keys. |
| `Your sign-in does not have permission to do this on the remote.` | Ask for access. |
| `The remote repository was not found, or your sign-in has no access to it.` | Check the address and your access. |
| `The remote could not be reached, so check the server's network and try again.` | Check the network. |
| `The server's disk is full.` | Free some space. |
| `Too many changed files to show them all. Use a terminal to see the rest.` | Run `git status` in a terminal. |
