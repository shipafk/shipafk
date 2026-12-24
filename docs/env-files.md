# Edit env files

{{name}} lets you read and change a project's env files from the app, and keeps earlier versions of each file.

## 1. Turn the feature on

Add `"env"` to the `features` list in the server's `config.json`, then restart the server. The list is read once, at start.

## 2. Open a file

In the app, open the project, then **Env**. The list shows the files in the main checkout that match `env_globs` in [the project file](project-file.md). The default is `.env` and `.env.*`. Links, `node_modules`, `.git` and linked worktrees are skipped, and at most 100 files are listed.

Values are masked. A value shorter than 12 characters is hidden fully. A longer one shows at most a third of itself.

## 3. Reveal or change a value

You need the member role or higher, and a fresh confirmation from your device. A protected environment asks for more: see [Actions and services](actions.md).

Reveal one value, or use **Add a key** or **Delete key**. The rules for a change are:

- A key starts with a letter or `_`, holds letters, digits and `_`, and has at most 128 characters.
- A value is text of at most 64 KiB.
- A file over 1 MiB cannot be changed here.
- Comments, order and unchanged lines stay as they are.
- A new key goes to the end of the file.
- Deleting a key also removes the comment lines above it that only name the key.

The file is read the way Node's dotenv reads it. In particular, `#` ends a value without quotes, even with no space before it. `\n` and `\r` are expanded only inside double quotes.

The new file is written in one step. On Linux and macOS only the server's user can read it (mode `0600` or less). On Windows its access list holds only that user.

If something else changed the file in the meantime, you see:

```text
The file was changed by something else. Load it again.
```

## 4. Copy the change to open sessions

A session worktree has its own copy of the file. Choose **Apply to open worktrees** to make the same key change in the copies of sessions that have not ended or failed. It never creates a missing file, and never replaces a copy with the main file.

## 5. Go back to an earlier version

Open **History**. The server keeps the last 20 versions of each file, encrypted. Each entry shows the time, the member and the names of the changed keys. **Restore version** writes the earlier content back exactly. It needs the same role and confirmation as a change, and it does not change session worktrees.

Reveals and changes are recorded in the audit log with the file and key names, never with values.

## 6. Stop tracking a file in git

An env file that git tracks is marked **Tracked by git**. You can still edit it. To stop tracking it and keep the file on disk, run this in the project:

```sh
git rm --cached .env
```

Git prints:

```text
rm '.env'
```

Commit that change. Earlier commits still hold the old values, so replace any secret that was in them.
