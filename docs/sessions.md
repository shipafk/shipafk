# Sessions

A session is one run of Claude Code in a project, which you can follow and steer from any of your devices.

[Claude Code](claude-code.md) must be installed, and you must be signed in.

## Start a session

1. Open a project and choose **New session**.
2. Write what you want done, or leave it empty.
3. Choose the **Mode**. You can also choose a model and an effort.

   | Mode | What it means |
   | --- | --- |
   | **Ask first** | Claude Code asks before it changes a file or runs a command. |
   | **Accept edits** | Files change without a question. Commands still ask. |
   | **Plan first** | Claude Code reads and plans. It changes nothing until you agree. |
   | **Auto mode** | Claude Code judges itself what is safe to run, and stops what it finds risky. You are asked much less. |

   **Auto mode can be wrong.** Use it for work whose direction you trust, and not for anything that touches live systems or data you cannot restore. It may use more of your Claude plan. If it is not available to you, Claude Code asks first instead, and the line under the message box says so. The mode that skips all permissions is not offered.
4. Leave **Isolated worktree** on to give the session [its own folder and branch](worktrees.md). With it off, the session works in the main checkout, and only one such session can run in a project.
5. Choose **Start session**.

In a folder that Claude Code has not worked in before, it first asks whether you trust it. The question comes to your device as an [approval](approvals.md#trust-a-folder).

You can also [start and steer sessions from a terminal](cli.md).

## While it runs

- **Send a prompt.** While the agent works, your prompt is queued.
- **Attach files.** Up to 10 files with a prompt, each between 1 byte and 50 MiB.
- **Use commands and files.** Type `/` for Claude Code's commands and your skills, and `@` for a file.
- **Change how it works.** The line under the message box holds the permissions, the model and the effort. A change starts with the next turn, and the conversation goes on. The line always shows the permissions that Claude Code really runs with, also when your own Claude Code settings or a key in its terminal chose them.
- **Answer it.** See [Approvals](approvals.md). When the card says `The agent is asking`, choose **Answer in terminal**.
- **Interrupt.** Sends one Escape to the agent, and the session waits for your next prompt.
- **Open the terminal.** **Terminal** in the session menu shows Claude Code as it runs.
- **Rename** or **End session** from the menu. Ending keeps the worktree and the branch.

Only the member who started a session can send prompts, resume it, rename it or answer its approvals. An admin or the owner can also interrupt or end it. Everyone with access to the project can read it.

## Read and review the changes

The top of a session says how many files changed. Open it to see every file and its diff, either everything the session changed or only what changed since the last prompt.

1. Choose a line to comment on it. Choose another line to take the lines between in.
2. Write what should change, and choose **Add comment**. Comments stay on your device until you send them.
3. Choose **Send comments**, add a summary if you like, and choose **Send to the agent**. The agent gets all of them as one prompt, each with its file, its lines and their text.

A review holds up to 100 comments. Mark a file as viewed to close it; the mark goes when the file changes again.

## Go back

You can take back a prompt and everything after it. Hold the prompt, or use the session menu, and choose **Go back a prompt**. The session must be waiting for you.

| Choice | What goes back |
| --- | --- |
| **Conversation and files** | Both. The prompt's text returns to the message box. |
| **Only the conversation** | What Claude Code remembers. The files stay as they are. |
| **Only the files** | The files. The conversation stays. |

The server keeps a copy of the session's files before every prompt, so changes made by shell commands and commits go back too, not only edits. The files you had just before are kept as well: choose **Undo** to return to them. Files that git ignores are not in the copies. If going back would overwrite one, nothing is changed.

The copies stay on the server, in the project's git repository, up to 100 for each session. A session that works in the main checkout has none, so only its conversation can go back. Files cannot go back over work that has landed.

## Copy a session

**Copy the session** starts a second session with the same conversation and the same files, in its own worktree and branch. Hold a prompt and choose **Copy the session from here** to try that prompt another way. The first session is not changed.

## Keys on a Mac, and on an iPad with a keyboard

| Key | What it does |
| --- | --- |
| `Cmd-K` | opens any session, project, screen or action by a part of its name |
| `Cmd-N` | starts a session |
| `Cmd-L` | writes a message |
| `Cmd-Return` | sends what you are writing |
| `Cmd-Y`, `Shift-Cmd-Y` | allows or denies what the agent asks |
| `Cmd-.` | interrupts the agent |
| `Cmd-D` | shows the changes beside the conversation, or hides them |
| `J`, `K` | next and previous file, in the changes |
| `N`, `P` | next and previous change in a file |
| `C`, `V` | comments on the change, marks the file as viewed |
| `Cmd-F`, `Cmd-G` | finds in the conversation, goes to the next match |
| `Option-Up`, `Option-Down` | previous and next prompt |
| `Shift-Cmd-L` | lands the session |
| `Cmd-+`, `Cmd--`, `Cmd-0` | larger, smaller and normal text |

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

Running sessions are parked, and their waiting approvals are closed. When the server starts again, it resumes them two at a time, the oldest first. A session that was in the middle of a turn is told to look at what is already done and to go on where it stopped. The app marks that prompt as sent by the server. After three restarts in a row without a prompt from you, the session waits instead. To turn this off for a project, set [`continue_after_restart`](project-file.md#continue_after_restart) to `false`.

## Archived projects

Archiving a project ends its sessions and takes it out of the project list. Its files stay on the server. **Restore project** in the settings of the archived project brings it back with its files and settings. The ended sessions stay ended; choose **Resume** to go on with one.

A project can be restored while its folder is still there and is still a Git repository.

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
| `The agent is working. Wait for the end of its turn, or interrupt it.` | Going back and copying need a session that waits for you. |
| `The files cannot go back to that moment.` | The server has no copy of the files from then. Take back only the conversation. |
| `The work of this session landed since, so its files cannot go back to that moment.` | Take back only the conversation, or change the files with a new prompt. |
| `The agent's own rewind menu did not answer as expected, so nothing was changed. Open the terminal and use /rewind there.` | Use Claude Code's own menu in the terminal. |
| `You did not trust this folder, so the agent did not start.` | Resume the session to be asked again. |
| `The session could not be started.` | Try again, and check the server's log. |
| `The worktree could not be created.` | See [Worktrees](worktrees.md). |
| `The agent could not be started.` | Open [Claude Code](claude-code.md) and check the install and sign-in. |
| `The agent's settings could not be written.` | Check the disk space and the server's log. |
| `The session was interrupted before its agent started.` | Resume it, or start a new one. |
| `This session has too many unused attachments. Send a prompt with them first.` | Send a prompt that uses them. |

## Notifications

A session can notify you with `The turn finished`, `A turn failed`, `The agent is waiting for you`, `The session ended` or `The session failed`.
