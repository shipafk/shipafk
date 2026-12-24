# Sessions

A session is one run of Claude Code in a project, which you can follow and steer from any of your devices.

## Turn the feature on

Add `"agent:claude-code"` and `"sessions"` to the `features` list in the server's `config.json`, then restart the server. [Claude Code](claude-code.md) must be installed, and you must be signed in.

## Start a session

1. Open a project and choose **New session**.
2. Write what you want done, or leave it empty.
3. Choose the **Mode**: default, accept edits or plan. The mode that skips all permissions is not offered. You can also choose a model.
4. Leave **Isolated worktree** on to give the session [its own folder and branch](worktrees.md). With it off, the session works in the main checkout, and only one such session can run in a project.
5. Choose **Start session**.

## While it runs

- **Send a prompt.** While the agent works, your prompt is queued.
- **Attach files.** Up to 10 files with a prompt, each between 1 byte and 50 MiB.
- **Answer it.** See [Approvals](approvals.md). When the card says `The agent is asking`, choose **Answer in terminal**.
- **Interrupt.** Sends one Escape to the agent, and the session waits for your next prompt.
- **Open the terminal.** **Terminal** in the session menu shows Claude Code as it runs.
- **Rename** or **End session** from the menu. Ending keeps the worktree and the branch.

Only the member who started a session can send prompts, resume it, rename it or answer its approvals. An admin or the owner can also interrupt or end it. Everyone with access to the project can read it.

## Session states

| State | In the app | What it means | What to do |
| --- | --- | --- | --- |
| `starting` | Starting | The worktree and the agent are being prepared. | Wait. |
| `working` | Working | The agent is on a turn. | Wait, queue a prompt, or interrupt. |
| `awaiting_approval` | Approval needed | The agent asks to use a tool. | [Answer it](approvals.md). |
| `awaiting_input` | Idle, Awaiting input or Failed | The agent waits for you. It shows Awaiting input when it asked a question, and Failed when its last turn failed. | Send a prompt or answer the question. |
| `parked` | Parked | The server stopped the agent, for example to restart or update. | The server resumes it by itself. If it stays parked, choose **Continue**. |
| `ended` | Ended | The agent exited normally, or someone ended the session. | Choose **Resume**, or [**Land**](landing.md) the work. |
| `failed` | Failed, with `Agent crashed` | The agent exited with an error or could not start. | Read the reason, then choose **Resume**. |

## After a restart or update

Running sessions are parked, and their waiting approvals are closed. When the server starts again, it resumes them two at a time, the oldest first. A session that was working or starting then waits for your next prompt.

A session is ended when its project is archived.

## Limits

By default a server runs up to 20 sessions at once, and a new one needs 1 GiB of free memory. Ended, failed and parked sessions do not count.

```text
No new session can start: 20 of 20 sessions are running, and 3.1 GiB of memory is free where a new session needs 1024 MiB.
```

## Messages

| Message | What to do |
| --- | --- |
| `Another session already works in the main checkout of this project.` | End that session, or turn **Isolated worktree** on. |
| `This session is not running.` | Resume it first. |
| `Only a parked, ended or failed session can be resumed.` | The session is already running. |
| `The folder of this session no longer exists.` | It cannot be resumed. Start a new session. |
| `You cannot do this to this session.` | Ask the member who started it. |
| `The session could not be started.` | Try again, and check the server's log. |
| `The worktree could not be created.` | See [Worktrees](worktrees.md). |
| `The agent could not be started.` | Open [Claude Code](claude-code.md) and check the install and sign-in. |
| `The agent's settings could not be written.` | Check the disk space and the server's log. |
| `The session was interrupted before its agent started.` | Resume it, or start a new one. |
| `This session has too many unused attachments. Send a prompt with them first.` | Send a prompt that uses them. |

## Notifications

A session can notify you with `The turn finished`, `A turn failed`, `The agent is waiting for you`, `The session ended` or `The session failed`.
