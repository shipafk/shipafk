# Worktrees

An isolated session works in its own git worktree and branch, so sessions do not edit each other's files.

## Turn the feature on

Add `"sessions"` and `"agent:claude-code"` to the `features` list in the server's `config.json`, then restart the server.

## What a new worktree is

1. Start a session with **Isolated worktree** on.
2. The server creates a branch named `{{cli}}/<session-name>-<4 characters>` from the base branch you chose, or else from the project's default branch.
3. It creates the folder `worktrees/<project id>/<session-name>` in the server's data folder.
4. It copies the files named in `worktree_include`.
5. It runs `setup`.
6. The agent starts.

To see the worktrees of a project, run this in the main checkout.

```sh
git worktree list
```

It prints:

```text
/home/you/code/shop                                        3f2a9c1 [main]
/home/you/data/worktrees/prj_8d2k/fix-checkout-total       9b41e07 [{{cli}}/fix-checkout-total-4a1c]
```

## Setup and copied files

Put these in `{{cli}}.json` in the root of the main checkout. [The project file](project-file.md) lists every key.

```json
{
  "schema": 1,
  "shell": "bash",
  "setup": "npm install",
  "worktree_include": ["certs/*.pem", ".env.local"]
}
```

**Copied files.** `worktree_include` is for files that git ignores, which a new worktree would otherwise lack. Only ignored files are copied. Tracked files, links, submodules and files over 10 MiB are left out, and an existing file is never overwritten. Each part of a pattern matches one folder level.

**Setup.** `setup` runs in the new worktree with your environment, and is stopped after 15 minutes. If it fails, the session still starts and shows **Setup failed** with the end of the output. Fix the command or ask the agent to finish the setup.

| Message | What to do |
| --- | --- |
| `Setup was stopped, because it ran for more than 15 minutes.` | Make `setup` shorter. |
| `Setup did not run, because the shell set in the project file is not available on this server.` | Change `shell`, or leave it out. |
| `Setup did not run, because the shell could not be started.` | Check the server's log. |

## Overlap warnings

The server compares the files that the active isolated sessions of one project have changed, committed or not. It does this every 30 seconds, and shortly after an agent finishes using a tool.

When two sessions changed the same file, both show `Overlap with <name>`. It is only a warning: nothing is blocked. To avoid a conflict later, [land](landing.md) one of them first, or tell one agent to leave that file alone.

A session without its own worktree is not compared.

## Remove a worktree

The server does not remove a session's worktree by itself, not even after the work lands, and the apps have no button for it today. To free the space, end the session, then run this in the main checkout with the folder from the list above.

```sh
git worktree remove /home/you/data/worktrees/prj_8d2k/fix-checkout-total
```

It prints nothing when it works. Git refuses if the folder has changes that are not committed. The branch stays. A session whose folder is gone cannot be resumed.

## Messages

| Message | What to do |
| --- | --- |
| `This project has no commits yet. Make a first commit, then start a session.` | Commit something first. |
| `This project's default branch was not found. Choose a base branch, then start a session.` | Choose a base branch. |
| `The base branch was not found in this project.` | Check the branch name. |
| `This server has less than 1 GiB of free disk space, so it cannot create a worktree.` | Free some disk space. |
| `No free branch or folder name was found. Try another session name.` | Use another name. |
