# Teams and roles

This page shows how to share your server with other people and what each role can do.

## Read this before you invite anyone

**Whoever has a terminal can read everything the server's user can read.** All processes on the server run as one operating system user. A Member, Admin or Owner can open a terminal, so they can read every project (also projects the app does not show them), other members' files and stored sign-ins, and the server's keys and database. They can change these too, including who has which role. Running a coding agent gives the same reach.

Roles and project access decide what the app offers. They are not a wall against a person with a terminal. Give Member or a higher role only to people you would give an account on the machine. A Viewer gets no shell. See [Security and trust](security.md#members).

## The four roles

Each server has exactly one **Owner**. The others are **Admins**, **Members** and **Viewers**. An Owner or Admin has access to every project. A Member or Viewer has access only to the projects they were given.

| What | Owner | Admin | Member | Viewer |
|---|---|---|---|---|
| Invite, change and remove members | yes | yes, but cannot change or remove the Owner | no | no |
| Add, list and revoke their own devices, and set their notifications | yes | yes | yes | yes |
| See server status and start an update | yes | yes | no | no |
| Connect an integration for the whole server | yes | yes | no | no |
| Connect an integration for themselves | yes | yes | yes | no |
| Create and archive projects, change project settings | yes | yes | no | no |
| Start, prompt, rename, resume and approve their own sessions | yes | yes | yes | no |
| View sessions in projects they have access to | yes | yes | yes | yes |
| Interrupt or end another member's session, or remove its worktree | yes | yes | no | no |
| Cancel another member's landing | yes | yes | no | no |
| Answer an approval on another member's session | no | no | no | no |
| Open shell terminals | yes | yes | yes | no |
| Files | read and write | read and write | read and write | read only, and no `.env` files |
| Commit, branch, pull, push and land | yes | yes | yes | no |
| See env key names | yes | yes | yes | no |
| Reveal and change env values | yes | yes | yes, except in protected environments | no |
| Run actions and services | yes | yes | yes, except protected ones | no |
| Use a local database | yes | yes | yes | read only |
| Unlock writes on a remote database | yes | yes | no | no |
| Open previews | yes | yes | yes | yes |
| Change their own coding agent configuration, and a project's | yes | yes | yes | no |
| Read the audit log in the app | yes | yes | no | no |

Notes:

- A project change to the coding agent's configuration lands like any other change.
- The project file can change who may run a protected action or change its env values. See [Actions](actions.md#7-protect-an-environment).
- A hosted workspace has two more rights. An Admin can see the system package list. Only the Owner can change it and restart the workspace. See [Hosted workspaces](hosted.md#system-packages).
- Server settings are in `config.json` on the server, and integrations you write yourself are folders on the server. Neither is changed from the app. Anyone with a terminal can edit them.
- Members see other members' coding agent terminals in their projects but cannot type in them.

When a role does not allow something, the app says so, for example `Your role (Viewer) cannot do this.` Other refusals you may see are `You do not have access to this.`, `You cannot do this to this session.` and `Only the member of this session can do this.`

## Turn on team management

Changing a role, removing a member and handing over the server need the `teams` feature, which is off by default. Inviting works without it, so turn it on before you invite anyone. Otherwise you cannot remove them.

1. Add `"teams"` to the `features` list in the server's `config.json`. Add `"audit"` too if you want to read the [audit log](audit-log.md).

```json
{
  "features": ["teams", "audit"]
}
```

Keep the other keys and features that are already in the file.

2. Restart the server.

```sh
{{cli}} install
```

It prints the same lines as a [first install](install-linux.md#install). Restarting ends open shell terminals.

## Invite someone

1. As the Owner or an Admin, open the members screen in the app and choose **Invite a member**.
2. Pick the role: Admin, Member or Viewer. For a Member or Viewer, pick the projects.
3. Choose **Create invite**. You get a QR code and a link. They are valid for 24 hours and work once.
4. The other person installs the app, scans the code or pastes the link, and names their device.
5. They sign in to the coding agent and to GitHub with **their own** accounts. Sessions they start use their sign-in and their Git name and email.

When an invite has run out, your screen says `This invite is no longer valid. It ran past its 24 hours or was already used. Create a new one to let this person join.` What the other person sees is listed under [pairing errors](troubleshooting.md#pairing-errors).

A server holds up to 25 members, and each member up to 10 devices.

## Change a role or project access

Open the member in the app, change the role or the projects, and save. Their devices are disconnected and connect again with the new rights.

Nobody can change the Owner's role or access here.

## Remove a member

1. Open the member and choose **Remove member**.
2. Read the question and confirm.

The app says: `Removing a member ends their sessions, revokes their devices and deletes their member directory on <server>. Their worktrees and branches are kept.` Their stored sign-ins and secrets are deleted too. Their app shows `Access removed by <name>`.

If you did not fully trust the person and they had a terminal, treat the machine as exposed and replace its secrets. Removing them does not undo what they copied or installed.

## Hand the server to someone else

Run this on the server. The new owner can be named by their name or their member id.

```sh
{{cli}} owner transfer Alex
```

It asks for the name again. Type it exactly:

```text
Type the member's name again to confirm: Alex
Alex is now the owner.
```

You become an Admin. If it fails, the line starts with `{{cli}}: the daemon answered:` and ends with one of these:

| Message | What to do |
|---|---|
| `This member does not exist.` | Check the name. |
| `More than one member has this name. Use the member id.` | Use the id. |
| `This member is already the owner.` | Nothing to do. |
| `The name typed again does not match the member's name.` | Run it again and type the member's name, not the id. |
| `This server has no owner yet.` | [Pair the first device](pairing.md). |
| `This feature is turned off on this server.` | [Turn on team management](#turn-on-team-management). |
