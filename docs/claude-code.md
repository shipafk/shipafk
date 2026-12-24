# Claude Code

{{name}} runs Claude Code on your server, and every member signs it in with their own Claude account.

## Turn the feature on

Add `"agent:claude-code"` and `"sessions"` to the `features` list in the server's `config.json`, then restart the server. Until then, a call to these features says:

```text
This feature is turned off on this server.
```

## Install Claude Code

{{name}} needs Claude Code 2.1.295 or newer. It looks for `claude` on the `PATH`, then at `~/.local/bin/claude`.

1. In the app, open **Integrations**, then **Claude Code**.
2. Choose **Install**, or **Update** if the installed version is too old. A terminal on the server opens and runs the installer.
3. To check the version, run this on the server.

```sh
claude --version
```

It prints:

```text
2.1.295 (Claude Code)
```

The server remembers what it found for 60 seconds.

## Sign in

Everyone uses their own Claude account, through Claude Code's own sign-in.

1. In the app, open **Integrations**, then **Claude Code**.
2. Choose **Sign in**. A terminal on the server opens and runs `claude auth login`.
3. Follow what Claude Code asks. Every sign-in method it offers works.
4. The page then shows **Signed in**, with **Signed in as**, **Method** and **Expires** when Claude Code reports them.

{{name}} never reads or stores your Claude credentials. To show your status, it runs `claude auth status` and reads the sign-in method, the account and the expiry date from the answer. What you type in the sign-in terminal travels to your server like any other terminal input.

## Where the sign-in is kept

| Member | Claude Code's configuration folder |
| --- | --- |
| The server's owner | the usual folder of the user that runs the server, so a sign-in you already made there counts |
| Every other member | a separate folder for that member, open only to the server's user |

The folders keep the accounts apart. All sessions and terminals still run as the same user on the server, so only invite people you trust with that machine.

## Sign in again before it expires

The server checks expiry dates once a day and sends a notification 3 days before a sign-in expires. You can turn it off in the notification settings, under **Agent sign-in**.

## Sign out

1. In the app, open **Integrations**, then **Claude Code**.
2. Choose **Disconnect**, then **Disconnect** again to confirm. The server runs `claude auth logout` for your configuration folder.

Claude Code stays installed.

## Messages

| Message | What to do |
| --- | --- |
| `The agent is not installed on this server, or its version is too old.` | Install or update Claude Code. |
| `Claude Code is not installed.` | Install it. |
| `Claude Code is too old.` | Choose **Update**. |
| `You are not signed in to the agent.` or `Claude Code is not signed in.` | Sign in. |
| `The sign-in state could not be checked. Try again.` | Try again. |
| `Terminals are not available on this server.` | Sign-in and install need a terminal, so this server cannot do them. |
| `This server is running the most terminals it can.` | Close a terminal or end a session, then try again. |

Next: [start a session](sessions.md).
