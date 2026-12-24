# The audit log

The audit log records who did which sensitive thing on your server, from which device, and when.

## Turn it on

1. Add `"audit"` to the `features` list in the server's `config.json`.
2. Restart the server.

```sh
{{cli}} install
```

It prints the same lines as a [first install](install-linux.md#install).

The switch controls reading, exporting and deleting old entries. Most actions are recorded even when it is off. Three things are recorded only when it is on: a server update, a sign-in to an integration through a sign-in terminal, and the device of a landing.

## Read it in the app

The Owner and Admins can open the audit log in the app. You can filter by member, action and date. A Member or Viewer cannot open it. The app needs a connection the first time you open the screen.

## What is recorded

Every action is listed here once. The names in the first column are the ones in the export.

| Action | Recorded when | Target | Details |
|---|---|---|---|
| `device.pair` | a device is paired | the device's name | |
| `device.revoke` | a device is revoked | the device's name | |
| `member.invite` | an invite for a new member is made | the invited role | |
| `member.update` | a member's role or project access changes | the member's name | new role, number of projects |
| `member.remove` | a member is removed | the member's name | number of devices revoked |
| `owner.transfer` | the server is handed to another member | the new owner's name | previous owner |
| `env.reveal` | an env value is revealed | file and key name | |
| `env.set` | an env value is set | the file | key name |
| `env.unset` | an env key is deleted | the file | key name |
| `env.restore` | an earlier version of an env file is restored | the file | version, number of keys changed |
| `action.run` | an action is run, a protected service is started or restarted, or a protected run is refused | the action | environment, commit and project, or the reason for the refusal |
| `db.unlock` | writes on a remote database are unlocked | the connection | minutes, project |
| `db.write` | a statement is run while writes are unlocked | the connection | the start of the statement |
| `approval.decide` | a member answers an approval | the approval | tool name and decision |
| `landing.landed` | work lands | the landing | project and session |
| `integration.connect` | a tool or coding agent is connected | the integration | scope, and the names of the fields filled in |
| `integration.disconnect` | a tool is disconnected | the integration | scope |
| `server.update` | an update is about to start | the new version | |
| `agent.config` | the hooks in the coding agent's configuration change | the file | what changed, and the project for a project file |
| `audit.export` | the log is exported | the `--since` date, if given | |

Good to know:

- `audit.export` has no member or device, and neither does an update started on the command line.
- `owner.transfer` has no device. It names the previous owner as the member.
- A removed member's devices are counted in `member.remove`. They get no `device.revoke` entries.
- Adding another device of your own is recorded when the device pairs, not when you make the code.
- `server.update` and `integration.disconnect` are written before the work starts, so an entry can stay when the work then fails.
- Most actions fail when their entry cannot be written. A landing, a change of hooks, a sign-in through a terminal and a refused action still happen, and the failure is only written to the server log.

## What the log does not hold

Env values are never written to it. Fields you fill in to connect a tool are recorded by name only.

**A database statement is stored as text, up to 200 characters.** Values written inside a statement, such as a token in an `UPDATE`, end up in the log. A statement that contains `password` or `identified` is cut before its first quoted value. Other statements are not cut this way.

The log is not proof against someone with a terminal on the server, who can change the database. See [Security and trust](security.md#the-audit-log).

## How long entries are kept

With the `audit` feature on, entries older than 365 days are deleted when the server starts and then once a day. With it off, nothing is deleted.

## Export it

Run this on the server, as the user the server runs as.

```sh
{{cli}} audit export --since 2026-01-01
```

It prints one JSON object per line, oldest first. `ts` is the time in milliseconds since 1970, in UTC.

```text
{"id":12,"ts":1798200000000,"member":"Alex","device":"Phone","action":"member.update","target":"Sam","detail":{"projects":"1","role":"viewer"}}
{"id":13,"ts":1798200060000,"member":null,"device":null,"action":"audit.export","target":"2026-01-01","detail":{}}
```

`--since` takes a date as `YYYY-MM-DD`, counted from the start of that day in UTC. Leave it out to export everything. The export records itself first, so it is in its own output.

To keep the export in a file:

```sh
{{cli}} audit export > audit.jsonl
```

It prints nothing when it works.

If it fails, the line starts with `{{cli}}: the daemon answered:` and says `The date must have the form YYYY-MM-DD.` or `This feature is turned off on this server.`
