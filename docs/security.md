# Security and trust

This page says what is encrypted, who can see what, what a member can do, and what is not protected.

## What is encrypted

Everything between the app and your server travels inside one encrypted session, `Noise_IK_25519_ChaChaPoly_SHA256`: terminal input and output, files, commands and answers. This is the same through a relay and on a direct connection. The relay passes the bytes on and has no key to read them.

- The app learns the server's keys from the pairing code, so another machine cannot pose as your server.
- The server accepts only devices that are paired and not revoked, or a valid pairing code.
- Notification text is encrypted to the receiving device before it leaves the server.

One limit: the very first message of a connection, which names the device or carries the pairing code, can be read later by someone who recorded it and afterwards steals the server's key. What follows cannot.

## Keys

The server has its own signing and encryption keys. Each device creates its own keys and never sends the private parts anywhere. Sensitive actions, such as revealing a secret value, need a fresh fingerprint, face or passcode check: the server verifies a signature from a key that the phone's hardware releases only after that check.

## Who can see what

| Who | Can see | Cannot see |
|---|---|---|
| The relay operator | server ids, IP addresses, when you connect, how much data moves | anything inside the session |
| The notification service, run by us, and Google's messaging service that delivers for it | a device's messaging token, the kind of notification, when it was sent, an encrypted blob. The service also holds the public keys of the server and device. | the title, text and ids in the notification |
| Your network or internet provider | that you connect to a relay or to your server, and how much | anything inside the session |
| GitHub | that your server asks for the latest release | your code, unless you push it there yourself |
| The certificate authority, if you use a certificate from one | your server's domain name | |
| Whoever runs the machine, including us for a hosted server | everything on it | |

End-to-end encryption protects you from the relay and the network. It does not protect you from whoever controls the machine. For a hosted server we control the machine and could technically access it.

## What is stored on the server

The data folder holds the database, settings, logs and keys, readable by your user only. The server keys and stored secrets are encrypted with a master key. On macOS that key is in your login keychain, on Windows it is protected by Windows for your user, and on Linux it is a file in the same data folder. On Linux, anyone who can read your files, or the disk or a backup of it, can read the keys. The database as a whole is not encrypted.

The coding agent keeps its own sign-in in its own folder. {{name}} does not read or store it.

## Members

A member is a person, with one or more devices. Roles decide what the app lets them do. A Viewer gets no shell, cannot change files and cannot read `.env` files.

**A member who can open a terminal can do everything your server's user can do.** All processes run as that one user. Such a member can:

- read every project, also ones the app does not show them;
- read other members' files and stored sign-ins;
- read the server's keys and database, and change them, including who has which role;
- install software and leave processes running after their access is removed.

Project access and roles are not a barrier against a person with a terminal. Give Member or a higher role only to people you would give an account on the machine. After you remove someone you did not fully trust, treat the machine and its secrets as exposed and replace the secrets.

## Hand over the server

The owner can be changed only on the server itself. This needs the `teams` feature, which is on unless you [turned it off](#turn-features-off).

```sh
{{cli}} owner transfer Alex
```

It asks for the name again. Type it exactly:

```text
Type the member's name again to confirm: Alex
Alex is now the owner.
```

The argument is a member's name, written exactly as the app shows it, or their id. The previous owner becomes an admin. With the feature off, the command prints `{{cli}}: the daemon answered: This feature is turned off on this server.`

## The audit log

The server records actions such as pairing and revoking. Print the log on the server, as the user it runs as:

```sh
{{cli}} audit export --since 2026-01-01
```

It prints one JSON object per line, oldest first. `--since` takes a date as `YYYY-MM-DD`, counted in UTC, and can be left out. The export itself is recorded. Because anyone with a terminal can change the database, the log is not proof against such a person.

## Turn features off

Every feature is on. To run a server with fewer, name those you want in `features` in the server's `config.json`:

```json
{
  "features": ["agent:claude-code", "sessions", "git"]
}
```

Then only those are on, also after an update that brings new ones. An empty list turns all of them off, and without the list all are on. Keep the other keys of the file, and restart the server:

```sh
{{cli}} install
```

| Name | What it is |
| --- | --- |
| `agent:claude-code`, `sessions` | [sessions](sessions.md) with Claude Code; both are needed |
| `git` | [git](git.md): status, commits and branches |
| `landing` | [landing](landing.md) a session's work; needs the three above |
| `github`, `connect` | [pull requests](pull-requests.md) and CI runs; signing in to integrations |
| `env` | [env files](env-files.md) |
| `actions` | [actions and services](actions.md) |
| `preview` | [previews](previews.md) of a dev server |
| `db` | [databases](databases.md) |
| `agent-config` | [the agent's configuration](agent-configuration.md) |
| `teams` | changing roles, removing members and handing over the server; see [Teams](teams.md) |
| `audit` | reading, exporting and cleaning up the [audit log](audit-log.md); most actions are recorded even when it is off |

The app then says `This feature is turned off on this server.` where it needs one of the others.

## What is not protected

- **The machine.** Anyone who controls it, or your user account on it, has everything.
- **A shared terminal.** See above.
- **The agent and the code you run.** A coding agent, a package install script or your own tests run as your user. Approving a command runs it. Approval questions are not a sandbox.
- **A compromised phone or Mac.** Malware on an unlocked device can do what you can do.
- **The pairing code.** Someone who sees it and uses it first gets in. On a new server they become the owner.
- **Traffic patterns.** A relay or network can see when and how much you communicate, and can block or delay it.
- **The release channel.** The installer script comes from GitHub over HTTPS. The script checks the download against a signature, so you trust GitHub and the holder of the signing key.

## Check the server yourself

The server, the command line, the relay and the protocol are public at `https://github.com/{{cli}}/{{cli}}`. The wire format is summarised in [Protocol overview](protocol.md). To keep our relay out of the path, [run your own](self-host-relay.md) or use a [direct connection](direct-connection.md).
