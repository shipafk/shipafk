# Pull requests

In a project set to **Pull request**, landing a session pushes its branch and opens a pull request on GitHub.

## Before you start

- The repository is on github.com. Forks are not supported.
- An owner or admin chose **Pull request**: open the project, then **Settings**, then **Landing**.
- You have connected GitHub under **Integrations**. The server needs the GitHub command line (`gh`), which you can install from the same screen. Each member uses their own GitHub sign-in.

## Open a pull request

1. Commit the session's work.
2. Choose **Land**. A draft opens, with a title and description taken from the commits.
3. Edit them. The title can have 256 characters and the description 8,000.
4. Choose **Create pull request**.

Nothing is pushed before the last step. The server keeps your edited text only in memory, so after a restart you get the draft from the commits again.

The branch is pushed as it is: no rebase, and the project's `check` does **not** run. Use GitHub's checks for that. If a pull request for the branch already exists, it is used.

The landing then shows [Pull request open](landing.md#every-state), and does not hold up the queue.

## Review and merge

1. Open the project's **Git**, then **Pull requests**.
2. Open a pull request to see its checks, reviews and comments.
3. Open **Files changed** to read the diff of every file and the conversations about their lines. Choose a line to comment on it, answer a conversation, or resolve it.
4. Choose **Review**, then **Approve**, **Request changes** or **Comment only**. Your comments go out as one review. Everything but approve needs some text.
5. Choose a merge method that the repository allows: merge, squash or rebase. Then choose **Merge**, and confirm `Merge this pull request?`.

Members and above can review and merge; viewers can read. You can also merge on GitHub.

## After it closes

The server looks at open pull requests every 30 seconds while a device is connected, every 5 minutes otherwise, and as soon as a device connects.

- **Merged:** the landing is finished, and the default branch of the main checkout is fast-forwarded. If it cannot be, the landing says `The pull request is merged, but the default branch of the main checkout was not moved.` Pull in the main checkout yourself; see [Git](git.md).
- **Closed without merging:** the landing is cancelled with `The pull request was closed without merging.`

## Update a branch

**Update branch** rebases a session's branch onto its base. Only the member of that session can use it. Conflicts are resolved and reviewed as in [Landing](landing.md#resolving-conflicts). No check runs, and the default branch does not move.

The rebased branch is then pushed with `--force-with-lease`, which refuses if someone else pushed to it. This is the only forced push {{name}} makes, and only to a session's branch.

## CI runs

**CI runs** lists the last 50 workflow runs. Open one to see the end of the first failed job's log, with secrets masked. **Re-run** runs the failed jobs again. **Ask the agent to fix** puts the log into the session's message box; you send it.

## Messages

| Message | What to do |
| --- | --- |
| `GitHub is not connected for you on this server. Connect it on the GitHub screen under Integrations.` | Connect it. |
| `GitHub did not accept your sign-in. Connect again on the GitHub screen under Integrations.` | Connect again. |
| `The GitHub command line (gh) is not installed on the server. Install it from the GitHub screen under Integrations.` | Install it. |
| `This project is not on GitHub.` | Use **Queue** mode. |
| `This project's repository is a fork. Pull requests from forks are not supported.` | Use a repository that is not a fork. |
| `GitHub did not find it, or your account cannot see it.` | Check your access to the repository. |
| `The server could not reach GitHub. Try again.` or `GitHub did not answer in time. Try again.` | Try again. |
| `GitHub's rate limit is used up. It resets at 2027-01-05 14:00 UTC.` | Wait until that time. |
| `The worktree has uncommitted changes.` | Commit them. |
| `Open this pull request again before you merge it.` | Reopen it, then merge. |
| `This pull request has new commits. Look at them before you merge.` | Read them, then merge. |
| `Only branches made by a session can be updated here.` | Update the branch yourself. |
| `Someone pushed to this branch.` | Look at those commits first. |
| `Another landing of this project is in progress.` | Wait for it. |
| `Load the files of this pull request again before you comment on lines.` | New commits arrived. Reload, and check your comments. |
| `This run is still in progress.` | Wait, then re-run. |
| `GitHub no longer has the logs of this run.` | Re-run it. |

GitHub's own refusals, such as branch protection or a required signature, are shown in GitHub's words.
