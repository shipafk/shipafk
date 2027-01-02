# Threat model

Who might attack, what stops them, and what does not. The [security checklist](SECURITY-CHECKLIST.md) lists the proof for each promise and marks what is still unproven.

## What is protected

- Your code, files, terminals and agent sessions.
- Stored secrets, such as environment values, tokens and database passwords.
- The right to run commands on your server.

## The one thing to know first

The server runs as one user of the machine, and so does everything it starts. **A member who can open a terminal can read everything that user can read**: every project, other members' files and stored sign-ins, and the server's keys and database. They can change them too. Roles and project access do not stop a person with a terminal.

Whoever controls the machine has all of it as well.

## Someone on the network

This is a person on your Wi-Fi, at your internet provider or anywhere on the way.

**What stops them**

- The session between app and server is encrypted end to end. The app learns the server's keys from the pairing code, so another machine cannot pose as your server.
- The server accepts only paired devices that are not revoked, or a valid pairing code.
- A self-hosted server that uses a relay needs no open port.

**What does not**

- They can see that you connect, when and how much, and they can delay or block it.
- With a direct connection, the server has a port that anyone can reach and try.
- The first message of a connection names the device or carries the pairing code. Someone who records it and later steals the server's key can read that message, but not what follows.
- A pairing code that they see and use before you do lets them in. On a new server they become the owner.

## The relay's operator

**What stops them**

- The relay passes on encrypted bytes and has no key to read them or to pose as your server or your device.
- You can [run your own relay](self-host-relay.md) or use a [direct connection](direct-connection.md).

**What does not**

- They see server ids, IP addresses, times and the amount of data.
- They can refuse, delay or cut your connections.
- The push gateway is a separate service. It sees a device's messaging token, the kind of notification and when it was sent. The title, text and ids are encrypted to your device.

## A stolen phone

**What stops them**

- The lock of the phone and of the app.
- Sensitive actions, such as revealing a secret value, need a fresh fingerprint, face or passcode check. The server verifies this with a signature from a key held in the phone's hardware.
- You can [revoke the device](pairing.md#remove-a-device) from another paired device. Its connections close at once and it cannot connect again.

**What does not**

- Someone who can unlock the phone and the app can do what your role allows, including typing in a terminal, until you revoke it.
- The fresh check also accepts the passcode. Someone who knows it passes.
- Revoking needs another paired device. If you lost your only one, you have to run the pairing command on the server, pair a new device and revoke the old one from it.
- Malware on an unlocked phone or Mac can do what you can do.

## A removed member

**What stops them**

- Revoked devices are disconnected and refused from then on.

**What does not**

- Whatever they copied stays copied.
- If they had a terminal, they may have left programs running, added their own way in or changed the server. Treat the machine and its secrets as exposed and replace the secrets.

## A curious member

**What stops them**

- Every request is checked against the member's role and project access. A Viewer gets no shell, cannot change files and cannot read `.env` files.

**What does not**

- With a terminal, nothing above stops them. See [the one thing to know first](#the-one-thing-to-know-first). Give the Member role or higher only to people you would give an account on the machine.
- The audit log is no proof against them, because they can change the database.

## A bad repository

This is code that you clone or adopt and that means harm.

**What stops it**

- Adopting a folder does not run the git hooks or the programs named in its git settings.
- A file path cannot leave the project through `..` or a link when it goes through the app.
- The agent is not started in a folder that Claude Code does not trust yet, until you [say so](approvals.md#trust-a-folder).
- A process that the agent started cannot answer approvals, change permissions or start a session in auto mode with the [command line](cli.md).

**What does not**

- The code you run has all the rights of the server's user. This includes package install scripts and tests.
- The [project file](project-file.md) can name commands. The `setup` command runs when a new session worktree is made, and the `check` command runs before work lands. Read this file before you work with a repository you do not trust.
- Text in the repository can mislead the coding agent. Approval questions help you see what it wants to run, but they are not a sandbox, and your agent settings can allow commands without asking.

## A bad web page in a preview

A [preview](previews.md) shows a web server that runs on your server.

**What stops it**

- A preview opens no port on the server to the outside, and reaches only ports held by processes of that project.

**What does not**

- The page's scripts run on your device. Do not count on the preview to stop them from contacting other places on the internet.
- The preview does not inspect or filter what it carries. Trust a previewed page as much as the code that serves it.

## A compromised dependency

This is a library, a tool or a build step that turned harmful.

**What stops it**

- The programs link only dependencies from a fixed list, with their checksums recorded.
- CI looks for known vulnerabilities and pins the actions of other parties to one exact version.
- The installers and the updater refuse a release whose signature does not verify.

**What does not**

- A harmful version that nobody has reported yet runs with the full rights of the server's user.
- A signature does not help if the harm was built in before signing. Signed releases that a second build can reproduce are still [open](SECURITY-CHECKLIST.md#releases-and-dependencies).
- The coding agent and the tools that you install are other people's programs. They run as your user.

## The operator of a hosted server

For a hosted server, we control the machine.

**What stops them**

- Our access is limited to support and security incidents, as the privacy policy says. This is a rule for us, not a technical barrier.

**What does not**

- **The operator of a hosted server can reach the machine**, including the code, files, sessions and secrets on it. End-to-end encryption protects against the network and the relay, not against whoever runs the machine.
- No log of that access is promised today.

If this is not acceptable to you, host the server yourself.

## Agent credentials

The coding agent signs in through its own flow and keeps the sign-in in its own folder. The server does not read or store it. A person with a terminal, or with control of the machine, can read that folder.
