# Updates and rollback

This page shows how to update your server, what happens to running work, and how a failed update is undone.

It is about servers you run yourself. We update [hosted workspaces](hosted.md#updates) for you.

## Hear about new versions

The server looks for a new version once a day. When it finds one, the app tells the Owner and Admins, once for each version.

To turn the check off, set `"update_check": false` in `config.json` and restart the server.

```sh
{{cli}} install
```

It prints the same lines as a [first install](install-linux.md#install).

## Before you update

- Running sessions are parked and then resumed with their conversation.
- Open shell terminals end when the server restarts.

## Update from the app

1. As the Owner or an Admin, open the [server status screen](server-status.md#in-the-app).
2. Choose **Update to** and the version.
3. Read the question and choose **Update now**.

The app shows four steps: park the sessions, swap the server software, restart the server and resume the sessions. It reconnects by itself.

## Update on the server

1. Look for a newer version without changing anything.

```sh
{{cli}} update --check
```

It prints one of these:

```text
{{name}} 1.0.0 is up to date.
```

```text
{{name}} 1.0.0 is installed, 1.1.0 is available. Install it with: {{cli}} update
```

2. Install it.

```sh
{{cli}} update
```

It prints:

```text
Updating {{name}} from 1.0.0 to 1.1.0. 2 session(s) will be parked and resumed.
The daemon restarts once the new version is verified. Follow it with: {{cli}} status
```

The sentence about sessions appears only when sessions are running.

3. Check the version.

```sh
{{cli}} status
```

It prints the status block, with the new version on the first line.

## What the server checks

The server downloads the release and checks its signature before it unpacks it. It installs only a version that is newer than the running one.

## Rollback

After the swap, the server restarts and must answer with the new version within 30 seconds. If it does not, the previous version is put back and started again. You do nothing.

To see how the last update ended, read the log.

```sh
{{cli}} logs --lines 100
```

It prints the last 100 lines of the server's log.

If the previous version does not answer either, start the service by hand and run `{{cli}} doctor`. See [Troubleshooting](troubleshooting.md). Copies of the database made before upgrades sit next to it, with `.bak-` and a version number in the name.

## Messages

`{{cli}} update` puts `{{cli}}: the daemon answered:` in front of these:

| Message | Meaning |
|---|---|
| `No newer version is available.` | You are up to date. |
| `An update is already running.` | Wait, then check with `{{cli}} status`. |
| `The release host cannot be reached right now.` | Check the server's network and try again. |
| `The running version cannot be compared with the latest release.` | This build does not carry a normal version number. Install a release. |
| `This build cannot verify releases, so it does not install updates.` | This build has no release key. Install a release. |

If the server does not run, the command prints `{{name}} is not running. Start it with:` and the command.
