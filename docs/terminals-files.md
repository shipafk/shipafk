# Terminals and files

A paired app can open terminals on your server and work with the files of your projects.

## Before you start

[Pair a device](pairing.md). Terminals and files belong to a project, so add a project in the app first: clone a repository from a URL, add a folder that is already on the server, or create an empty one. New projects live in the workspace folder, `workspaces` in your home folder unless you [chose another](install-linux.md#all-install-flags).

## Open a terminal

1. Open the project in the app and start a new terminal.
2. Type. The terminal runs on the server as the user you installed with.
3. Close the app whenever you like. The process keeps running, and you see the screen again when you come back.

| Server | Shell by default | Other choices |
|---|---|---|
| Linux, macOS | your `$SHELL`, else `/bin/sh` | bash, zsh |
| Windows | PowerShell, else CMD | PowerShell, CMD, Git Bash, a WSL distribution |

- When you come back, up to 10,000 lines or 4 MiB of earlier output are shown, whichever is less.
- Up to 50 terminals can run at once.
- Several devices can watch the same terminal.
- A plain shell ends when the server restarts, which also happens on `{{cli}} install` and `{{cli}} update`.
- A Viewer cannot open a terminal or type in one, but can watch one in a project they have access to.

## Work with files

1. Open the project's files in the app.
2. Browse, search, open, edit, rename, delete, upload or download.

| Action | Limit |
|---|---|
| Entries shown in one folder | 5,000 |
| File you can edit | 2 MiB |
| File you can upload or download | 2 GiB |
| Search results | 200 |

- File requests stay inside the project. A path or link that leads outside it is refused.
- A save is refused if the file changed after you opened it, so you do not overwrite someone else's work by accident.
- Uploads and downloads that were interrupted continue where they stopped.
- Search uses `rg` when it is installed and a built-in search otherwise.
- Deleted files are moved to the `trash` folder inside the server's data folder and kept for 7 days.
- A Viewer can read but not change files, and cannot read `.env`, `.env.*` or `.git/config`.

The limits on file paths apply to the file screens only. A terminal is not limited to the project. See [Security and trust](security.md).
