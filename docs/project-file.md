# The project file

The file `{{cli}}.json` tells {{name}} how to set up, check and run a project.

## 1. Create the file

Put `{{cli}}.json` in the root of the project's main checkout. A project works without it, and then every key has its default.

## 2. Add the keys you need

Every key is optional at the top level. A key set to `null` counts as left out.

| Key | Type | Default | Limits | Example |
| --- | --- | --- | --- | --- |
| `schema` | whole number | none | see below | `"schema": 1` |
| `shell` | text | the server's default shell | see below | `"shell": "bash"` |
| `setup` | text, a shell command | none | stopped after 15 minutes | `"setup": "npm install"` |
| `check` | text, a shell command | none | time limit is `check_timeout_s` | `"check": "npm test"` |
| `check_timeout_s` | whole number of seconds | `900` | 10 to 7200 | `"check_timeout_s": 1200` |
| `landing` | text, `"queue"` or `"pr"` | none | has no effect, see below | `"landing": "queue"` |
| `push_on_land` | true or false | `true` | none | `"push_on_land": false` |
| `env_globs` | list of patterns | `[".env", ".env.*"]` | 100 patterns | `"env_globs": [".env*"]` |
| `worktree_include` | list of patterns | `[]` | 100 patterns | `"worktree_include": ["certs/*.pem"]` |
| `environments` | object, one entry for each environment | none | 50 entries | `"environments": {"staging": {"env_file": ".env.staging"}}` |
| `actions` | list of objects | none | 200 entries | `"actions": [{"id": "test", "kind": "task", "command": "npm test"}]` |
| `continue_after_restart` | true or false | `true` | none | `"continue_after_restart": false` |
| `databases` | list of objects | none | 20 entries | `"databases": [{"id": "main", "engine": "postgres"}]` |

### schema

The version of the file format. Write `1`. The server does not check the number today. A value of the wrong type only writes a warning to the server's log.

### shell

The shell that runs `setup`, `check`, actions and services.

| Server | Values | When left out |
| --- | --- | --- |
| Linux and macOS | `bash`, `zsh` | the shell named by `SHELL`, else `/bin/sh` |
| Windows | `pwsh`, `cmd`, `git-bash`, `bash` (means Git Bash), `wsl:<distribution>` | PowerShell, else `cmd` |

If the shell is not available on the server, the command does not run. No other shell is used in its place.

### setup

Runs in a new session worktree, after the `worktree_include` files are copied. If it fails, the session still starts and shows `Setup failed`.

### check and check_timeout_s

The check runs in the session's worktree before the work lands. It is read from the file in that worktree, so a session can change its own check. With no `check`, landing runs no check. A `check_timeout_s` outside the limits is ignored, and the default applies.

### landing

The server accepts this key, but it has no effect. An owner or admin sets the landing mode in the app: open the project, then **Settings**, then **Landing**, and choose **Queue** or **Pull request**. A new project starts with **Queue**.

A wrong type or any other value only writes a warning to the server's log, and the rest of the file still loads.

### push_on_land

When `true`, landed work is pushed if the repository has a remote.

### continue_after_restart

When the server restarts in the middle of a turn, the agent is told to go on where it stopped. It does so at most three times in a row. With `false`, the session waits for your next prompt. See [After a restart or update](sessions.md#after-a-restart-or-update).

### env_globs and worktree_include

A pattern is relative. It cannot start with `/` or a drive letter, and cannot contain `\` or `..`.

`env_globs` chooses the files the app shows as env files. A pattern with `/` matches the whole path. A pattern without `/` matches the file name in any folder.

`worktree_include` copies files that git ignores from the main checkout into a new session worktree. Each part of the pattern matches one folder level. Tracked files, links and files over 10 MiB are not copied, and an existing file is never overwritten.

### environments

The name of an entry starts with a lower case letter or a digit, holds lower case letters, digits, `_` and `-`, and has at most 64 characters.

| Field | Type | Default | Limits | Example |
| --- | --- | --- | --- | --- |
| `env_file` | text, a path in the project | none | none | `"env_file": ".env.production"` |
| `protected` | true or false | `false` | none | `"protected": true` |
| `min_role` | text | `member`, or `admin` when protected | `viewer`, `member`, `admin` or `owner` | `"min_role": "owner"` |

If any field of an environment is wrong, the whole environment is dropped, and so is every action that names it. A damaged protected environment is therefore never used as an unprotected one. What protection changes is on [Actions and services](actions.md).

### actions

| Field | Type | Default | Limits | Example |
| --- | --- | --- | --- | --- |
| `id` | text, required | none | same form as an environment name, unique | `"id": "web"` |
| `label` | text | none | none | `"label": "Web server"` |
| `kind` | text, required | none | `service` or `task` | `"kind": "service"` |
| `command` | text, required | none | not empty | `"command": "npm run dev"` |
| `environment` | text | none | a name under `environments` | `"environment": "local"` |
| `port` | whole number | none | 1 to 65535 | `"port": 3000` |
| `require_clean_main` | true or false | `false` | none | `"require_clean_main": true` |
| `keep_alive` | true or false | `false` | services only | `"keep_alive": true` |

What `keep_alive` does is on [Actions and services](actions.md). On a `task` it has no effect and writes a warning to the server's log, and the rest of the action still loads.

### databases

| Field | Type | Default | Limits | Example |
| --- | --- | --- | --- | --- |
| `id` | text, required | none | same form as an environment name, unique | `"id": "main"` |
| `engine` | text, required | none | `postgres` or `mysql` | `"engine": "postgres"` |
| `image` | text | `postgres:19.0` or `mysql:9.7.4.1` | a valid image name | `"image": "postgres:19.0"` |
| `port` | whole number | `5432` or `3306` | 1 to 65535 | `"port": 5433` |
| `env` | object of text values | none | see [Databases](databases.md) | `"env": {"DB_PORT": "{port}"}` |

## 3. Start from a full example

```json
{
  "schema": 1,
  "shell": "bash",
  "setup": "npm install",
  "check": "npm test",
  "check_timeout_s": 1200,
  "push_on_land": true,
  "env_globs": [".env", ".env.*"],
  "worktree_include": ["certs/*.pem"],
  "environments": {
    "local": {
      "env_file": ".env"
    },
    "production": {
      "env_file": ".env.production",
      "protected": true,
      "min_role": "admin"
    }
  },
  "actions": [
    {
      "id": "web",
      "label": "Web server",
      "kind": "service",
      "command": "npm run dev",
      "environment": "local",
      "port": 3000
    },
    {
      "id": "deploy",
      "label": "Deploy",
      "kind": "task",
      "command": "npm run deploy",
      "environment": "production",
      "require_clean_main": true
    }
  ],
  "databases": [
    {
      "id": "main",
      "engine": "postgres",
      "image": "postgres:19.0",
      "port": 5432,
      "env": {
        "DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"
      }
    }
  ]
}
```

## 4. Check the server's log

A mistake in the file never stops the server. The log names the key, not the value.

| Log message | What it means |
| --- | --- |
| `project file ignored` | The file is not readable, is over 1 MiB or is not a JSON object. All defaults apply. |
| `project file partly ignored` | One key or entry was dropped. The rest of the file loads. |

An unknown key causes a warning only. A list with too many entries is cut at its limit.
