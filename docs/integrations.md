# Adding an integration

An integration is one folder with one file, `integration.json`. It tells the server how to find a tool, install it, sign in to it and what to add to a member's environment. No Go code is needed.

`<cli>` below stands for the name of the command-line program.

## Where the folder goes

- **On your own server:** `<data>/integrations/<id>/integration.json`, where `<data>` is the server's data folder. Run `<cli> integration reload`, and the integration appears in the app without a restart.
- **For everyone:** open a pull request that adds `integrations/<id>/integration.json` to this repository. Bundled manifests are built into the program.

A local manifest runs any command it names as the server's operating system user. Add only manifests you have read. On Linux and macOS the folder and the file must not be writable by group or others, or they are refused. Links are not followed. A local folder cannot replace a bundled integration with the same id.

## An example from start to end

A made-up tool called `acme`, saved as `integrations/acme/integration.json`:

```json
{
  "schema": 1,
  "id": "acme",
  "name": "Acme Cloud",
  "category": "cloud",
  "requires": ["runtime:node"],
  "detect": {
    "command": ["acme", "--version"],
    "version_regex": "acme (\\d+\\.\\d+\\.\\d+)",
    "min_version": "2.0.0"
  },
  "install": {
    "linux": {"command": ["npm", "install", "-g", "acme-cli"]},
    "darwin": {"command": ["npm", "install", "-g", "acme-cli"]},
    "windows": {"command": ["npm", "install", "-g", "acme-cli"]}
  },
  "auth": {
    "scope": ["member", "server"],
    "methods": [
      {"id": "interactive", "type": "pty", "command": ["acme", "login"]},
      {"id": "token", "type": "secret", "fields": [
        {"key": "ACME_TOKEN", "label": "API token", "secret": true},
        {"key": "ACME_ACCOUNT", "label": "Account ID", "secret": false}
      ]}
    ],
    "status": {
      "command": ["acme", "whoami"],
      "ok_exit": 0,
      "identity_regex": "Signed in as (\\S+)"
    },
    "logout": {"command": ["acme", "logout"]}
  },
  "env": {"ACME_CONFIG_DIR": "${member_dir}/acme"},
  "actions": [
    {"id": "deploy", "label": "Deploy", "command": "acme deploy", "params": [
      {"key": "env", "flag": "--env", "label": "Environment"}
    ]}
  ]
}
```

What happens with it:

1. The server runs `detect` to see whether the tool is there and new enough. If not, the app offers `install`, which runs in a terminal the member watches.
2. The member signs in. A `pty` method runs the tool's own login in a terminal. A `secret` method asks for the fields.
3. The server runs `status` to learn whether the sign-in works and which account it is.
4. Once connected, the member's terminals, sessions and actions get `env` and the secret values, and the actions are offered.
5. Disconnecting runs `logout` and deletes the stored values.

## Every key

The file is strict: an unknown key or a wrong type rejects the whole manifest.

| Key | Meaning |
|---|---|
| `schema` | Required. The number `1`. |
| `id` | Required. Equals the folder name: 1 to 64 characters of `a-z`, `0-9`, `-`, `_`, starting with a letter or digit. |
| `name` | Required. The name the app shows. |
| `category` | Required. A short group name such as `cloud` or `git`; `agent` is for coding agents. |
| `adapter` | Required for category `agent` only: the id of an adapter that exists in the core. |
| `requires` | List of things the tool needs, such as `runtime:node`; it is recorded, and nothing enforces it yet. |
| `detect` | How to find the tool; without it the tool counts as installed. |
| `detect.command` | Required inside `detect`. A command that exits 0 when the tool is there. |
| `detect.version_regex` | Regular expression whose first group is the version. |
| `detect.min_version` | Oldest accepted version, dotted numbers; an older one counts as missing. |
| `install` | Install commands by system; leave a system out when there is no safe one. |
| `install.linux.command` | Install command on Linux. |
| `install.darwin.command` | Install command on macOS. |
| `install.windows.command` | Install command on Windows. |
| `auth` | How to sign in, check and sign out. |
| `auth.scope` | `member` (each their own) and `server` (one shared by all, set up by an Owner or Admin). |
| `auth.methods` | The ways to sign in. |
| `auth.methods[].id` | Required. Name of the method. |
| `auth.methods[].type` | Required. `pty` (the tool's own login) or `secret` (values typed into the app). |
| `auth.methods[].command` | The login command, for `pty` only. |
| `auth.methods[].fields` | The values to ask for, for `secret` only; at least one. |
| `auth.methods[].fields[].key` | Required. Name of the environment variable that gets the value. |
| `auth.methods[].fields[].label` | Text shown next to the input. |
| `auth.methods[].fields[].secret` | `false` for a value that is not sensitive, such as an account id; default `true`. |
| `auth.status` | How to tell whether the sign-in works; without it a `pty` sign-in never becomes connected. |
| `auth.status.command` | Required inside `auth.status`. Runs with the member's environment, for at most 10 seconds. |
| `auth.status.ok_exit` | Exit code that means signed in, default `0`. |
| `auth.status.identity_regex` | Regular expression whose first group is the account; output that does not match means not signed in. |
| `auth.logout.command` | Command that signs out. |
| `env` | Environment variables of the tool; `${member_dir}` is the member's own folder and the only thing expanded. |
| `actions` | Commands the app offers once connected. |
| `actions[].id` | Required. Name of the action. |
| `actions[].label` | Text on the button. |
| `actions[].command` | Required. A command line, run by the project's shell. |
| `actions[].params` | Inputs of the action. |
| `actions[].params[].key` | Required. Name of the input. |
| `actions[].params[].flag` | Flag put before the value, as its own argument. |
| `actions[].params[].label` | Text shown next to the input. |
| `actions[].params[].prefix` | Text put directly before the value in the same argument (`node@` and `22` give `node@22`); a prefixed input must have a value. |

## Rules for commands

- A command is a list: the program, then each argument. It is not run by a shell, so pipes, `&&` and `$VARIABLES` do nothing. Actions are the one exception: their `command` is a line for the shell, and values typed by a member are passed as separate quoted arguments.
- No `sudo`, no downloading a script to run it, and only `https` addresses. A tool that needs an administrator to install gets no `install` command for that system.
- A command must end by itself, except `install` and a `pty` login, which run in a terminal.

## Rules that are easy to miss

- With `identity_regex`, the sign-in counts only when the exit code is `ok_exit` **and** the output matches. Write a pattern that matches every signed-in output, or leave the key out.
- A tool without sign-in still needs `auth.status` (a version command is enough) to become connected, because only then are its actions offered.
- Keep each member's tool state apart. Point the tool's configuration variable at `${member_dir}`.
- If you set `XDG_CONFIG_HOME`, use the value `${member_dir}/config`. Other manifests set it too, and only one value can win.
- Wrangler prefers an existing `~/.wrangler` folder of the server's operating system user. If there is one, all members share that sign-in; remove or rename it.
- When a status check fails for a connected tool, the app shows an error with the tool's message and offers to reconnect. A failure that is clearly the network, or a timeout, keeps the old state (with the connect switch on).

## Rules for secrets

- A manifest never holds a secret: no token, password or key, and no path into a user's home.
- Ask for a secret with a `secret` method. The value is stored encrypted and given to that member's processes as an environment variable; a shared one goes to everyone who may run processes. Viewers get none.
- Never put a secret in `env`, in a command argument or in an action. Arguments are visible to other processes and in logs.
- The status command is tried with the new values before they are kept, so it must fail when they are wrong.
- The status command must not print the secret. The server removes known values and token-like text from messages, but do not rely on that.
- Secret sign-ins work only when the server's `connect` switch is on.

## Testing your manifest

```sh
<cli> integration validate integrations/acme
```

It prints one line per problem as `file: field: message` and exits 1; it prints nothing and exits 0 for a valid file. It needs no running server. It does not run any command, so also try the whole path on a server:

1. Copy the folder to `<data>/integrations/` and run `<cli> integration reload`.
2. Run `<cli> integration list` and check that the id is there. If it is not, the server log has a line `integration manifest skipped` with the file and the reason.
3. In the app, install, connect and disconnect. Sign in as two members and check that each sees their own account.
