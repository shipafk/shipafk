# Hosted workspaces

A hosted workspace is a server that we run for you, with the coding agent and the common tools already installed.

Plans and sizes are on the [pricing page](/pricing).

## Get started

1. Choose a plan on the [pricing page](/pricing), sign in, pick a name, and pay. Workspaces run in the US.
2. The workspace page shows the setup progress.
3. Scan the pairing code with the app, or choose **Open in app** on your phone. The code works once, for one hour.
4. In the app, sign in to the coding agent with your own account and add a project.

To invite others, see [Teams and roles](teams.md).

## Projects in your plan

Your plan says how many active projects the workspace can have. The project list and the server status show how many are in use.

Creating, cloning, adopting and restoring a project are refused when every place is taken. The app says `Project limit reached`. Archive a project that you do not need now, and its place is free at once. You can [restore it](sessions.md#archived-projects) later.

An archived project does not count, but its files stay and still use the disk. If a plan allows fewer projects than are active, all of them keep working. You cannot add or restore one until enough are archived.

A server of your own has no such limit.

Every feature is on from the start, as on a server of your own. You can [turn features off](security.md#turn-features-off).

## Sleep and wake

A workspace falls asleep after about 5 minutes in which nothing needs it. Everything that runs is frozen, and goes on where it was when you open the app. It stays awake while:

- a device is connected;
- a session is working, or has asked for an approval in the last 5 minutes;
- an action is running, a landing is running or an upload is being received;
- a service marked `"keep_alive": true` in [the project file](project-file.md) is running in the main checkout, or waits to be restarted there.

**A command you start in a shell terminal does not keep the workspace awake, and neither does a service unless it is marked.** When you disconnect, they freeze until you come back. A marked service that keeps crashing is restarted 5 times, then shows as Crashed and no longer counts. The mark has no effect on your own server. See [Actions and services](actions.md#keep-a-hosted-workspace-up). A session's background tasks keep it awake for at most 4 hours. Scheduled prompts do not.

While it sleeps, our provider keeps what your programs had in memory, next to the disk. Connections to other machines do not survive the sleep. Programs that hold one have to connect again.

Sometimes a workspace has to start anew instead of waking: after an update, a restart, or when our provider could not keep what was frozen. Your files are all there. Sessions that ran then show **Continue**, and commands in shell terminals have ended.

The plan **Always on** never sleeps.

To wake it, open the app. You can also choose **Wake workspace** on the workspace page. The app may show:

| Message | What to do |
|---|---|
| `Your workspace did not start in time.` | Try again. |
| `This workspace is paused.` | Check your email, the workspace page and the billing page. |

## How much your plan includes

Each plan is meant for a number of hours of agent work a month, such as editing, building and testing. The hours are a guide. What counts is what the work uses: processor time, memory and disk. Several agents at once, or long builds, use more of a month than one agent that edits. Nothing counts while the workspace sleeps.

The workspace page shows how much of the month is used. We email you at 80%. When all of it is used, the workspace sleeps until the first day of the next month (UTC), or until you choose a larger plan. Nothing is deleted.

## No root access

You work as a normal user. There is no `sudo`. Outgoing mail on ports 25, 465 and 587 is blocked.

Keep your work in your home folder, which is on the workspace's disk. Do not rely on files you put anywhere else.

Tools for one user can be installed without root, for example with `mise`. Containers run with Podman.

## System packages

System packages come from a list that is installed when the workspace starts. These are always there: `bash-completion`, `build-essential`, `file`, `less`, `nano`, `openssh-client`, `pkg-config`, `procps`, `python3`, `ripgrep`, `rsync`, `unzip`, `wget`, `xz-utils` and `zip`. Git, the GitHub CLI, `curl`, `jq`, `mise` and Podman are installed too.

To add a Debian package:

1. As the Owner, open the [status screen](server-status.md#in-the-app) and find **System packages**.
2. Type the name under **Add a package** and choose **Add**.
3. Restart the workspace from the same card. Running sessions are parked and show **Continue** afterwards.

A package shows `Installs at next boot`, `Installed`, `Install failed` or `Removed at next boot`. Removing one from the list removes it at the next start, unless something else needs it or it is one of those above.

| Message | What it means |
|---|---|
| `Use 2 to 63 characters: lowercase letters, digits, dots, plus or minus. Start with a letter or digit.` | This is not a package name. |
| `This package is already on the list.` | Nothing to do. |
| `A workspace holds up to 50 packages.` | Remove one first. |
| `Install failed` | Check the exact Debian package name. The workspace starts anyway. |

## Updates

A new server version is installed while your workspace sleeps. It then starts anew the next time. For a security update we email you, and a workspace that has not slept is restarted after 7 days. The coding agent updates itself.

## Lost devices

If you lose every paired device, choose **Reset pairing** on the workspace page. All the Owner's devices lose access, and invites that the Owner made and nobody has used yet are cancelled. The workspace restarts and shows a new code. Other members keep their devices.

## Snapshots and restore

The whole disk is copied once a day. Copies are kept for 7 days, and the workspace page lists the latest three under **Backups**.

A snapshot is a copy of the disk as if the power had been cut at that moment. A database or a Git operation that was writing may need repair. **Keep your code pushed to a remote.**

To ask for a restore:

1. Write from your account's email address to the support address shown on the workspace page.
2. Name the workspace and the moment you want to go back to.

Everything written after that snapshot is lost. We do the restore; you cannot start it yourself. Devices that were paired before connect again without a new code. A device you revoked after the snapshot is on the list again, so revoke it once more.

## What we can see

We run the machine. **We could technically access everything on it, including your code, files and sessions.** End-to-end encryption protects you from the relay and the network, not from whoever runs the machine. See [Security and trust](security.md#who-can-see-what).

The workspace also tells our service which of its devices are revoked, by id, so that they cannot wake it. It gets back your plan and the state of your subscription. To count what you have used, we see how much processor time, memory and disk the workspace needs, not what for.

The [privacy policy](/privacy) says what our services store and how access is limited.

## Payment problems

When a payment is past due, you are emailed at each step. After 7 days unpaid the workspace is stopped and locked. After 30 more days it is deleted. Copy your data before the lock.

## Leave with your data

Do this while the workspace still runs.

1. Push every branch of every project to a remote, including branches of sessions that have not landed. Run this in each project and in each session's worktree.

```sh
git push --all origin
```

It prints the branches that were pushed.

2. For files that are not in Git, pack a project folder. Run this inside the folder.

```sh
tar --exclude=backup.tar.gz -czf backup.tar.gz .
```

It prints nothing when it works. The archive includes your `.env` files, so keep it safe.

3. Download the archive in the app's file screen. One file can be up to 2 GiB. Uncommitted work in a session's worktree is not in the project folder, so commit and push it first.
4. Export any database you need from the app. See [Databases](databases.md).
5. To keep the audit log, [export it](audit-log.md#export-it).
6. On the workspace page, choose **Delete workspace**. This cancels the subscription. The workspace stops at the end of the paid period and is deleted 30 days later. A final snapshot is kept for 30 days after that.

You can delete your account on the account page once no workspace is left.

To move to your own machine, [install the server](install-linux.md) there, clone your projects and pair your devices with it.
