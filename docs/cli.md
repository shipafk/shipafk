# Sessions from a terminal

Start, steer, review and land sessions with the `{{cli}}` command on the server's own machine, and go on with the same session on your phone.

## Before you start

The commands act for the server's owner and need the daemon to run. They work without a network. A new server needs its owner first: [pair a device](pairing.md) once.

## Start one where you are

```sh
cd ~/code/shop
{{cli}} new "Add a rate limit to the login page"
```

The session gets [its own worktree and branch](worktrees.md), and Claude Code opens in this terminal. If the folder is not a project yet, you are asked whether to add it.

Without `--plan`, `--accept-edits` or `--auto`, the permission mode of your own Claude Code settings applies.

Press `Ctrl-]` to leave. The agent goes on, and the session is on all your devices. Come back with `{{cli}} attach`.

| Flag | What it does |
| --- | --- |
| `--plan` | plan first, change nothing |
| `--accept-edits` | edit files without asking |
| `--auto` | let Claude Code judge itself what is safe to run. [It can be wrong](sessions.md#start-a-session) |
| `--model M`, `--effort E` | the model, and how much to think |
| `--base BRANCH` | the branch to start from |
| `--here` | work in this checkout instead of a new worktree |
| `--name N` | the name in the list |
| `--detach` | start it and return at once |
| `--json` | print the session as JSON and do not open it |

## Every command

`SESSION` is a session's name, a part of it, or its id. Inside a session's worktree you can leave it out.

| Command | What it does |
| --- | --- |
| `{{cli}} ls` | lists your sessions, those that need you first; `--all` adds the ended ones |
| `{{cli}} attach [SESSION]` | opens the session's own terminal here |
| `{{cli}} send SESSION PROMPT` | sends a prompt |
| `{{cli}} allow [SESSION]` | allows what it asks for, once |
| `{{cli}} deny [SESSION] [MESSAGE]` | denies it, and tells the agent why |
| `{{cli}} diff [SESSION]` | shows what it changed; `--last` only since the last prompt, `--stat` only the files |
| `{{cli}} rewind [SESSION]` | goes back to before the last prompt; `--prompts N` for more, `--only files` or `--only conversation` for one of the two |
| `{{cli}} fork [SESSION] [PROMPT]` | [copies the session](sessions.md#copy-a-session); `--before N` leaves out the last N prompts |
| `{{cli}} land [SESSION]` | [lands](landing.md) the work and waits for the result |
| `{{cli}} end SESSION` | ends it; the branch stays |

`{{cli}} ls --json` prints one session on each line, for scripts.

## What an agent cannot do with it

A command that the agent itself runs can read sessions, but it cannot allow or deny a question, change a session's permissions or open a session's terminal. Those are refused for every process that Claude Code started.

This stops an agent that tries the obvious way. It is not a sandbox: the agent runs as the same user as the server. See [Security and trust](security.md).
