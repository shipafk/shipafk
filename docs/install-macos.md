# Install on macOS

This page installs the {{name}} server for your own user on a Mac, with Apple or Intel processors.

## Before you start

- A normal user account. The installer refuses to run as root, so do not use `sudo`.
- Git 2.40 or newer. With Homebrew:

```sh
brew install git
```

Homebrew prints its download and install progress.

## Install

1. Run the installer in Terminal.

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://github.com/{{cli}}/{{cli}}/releases/latest/download/install.sh | sh
```

It prints:

```text
Installed {{cli}} and {{daemon}} in /Users/you/.local/bin
Service <label> registered and started; waiting for {{name}} to answer
{{name}} is running.

Next step: pair your first device with
  {{cli}} pair
```

`<label>` is the name of the LaunchAgent. The installer checks the release's Ed25519 signature before it unpacks anything, and prints `Signature check failed` if the check fails.

2. If the output asked you to, add the folder to your `PATH`.

```sh
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zprofile
```

It prints nothing. Open a new Terminal window.

3. Check that it runs.

```sh
{{cli}} status
```

It prints:

```text
{{name}} 1.0.0 (darwin/arm64)   server srv_k3f9…   name studio
link     relay wss://relay.example.com
agent    none
sessions none                         devices 0 paired, 0 online
```

4. [Pair your phone](pairing.md).

## What to know about a Mac

- The server is a LaunchAgent. It runs while you are logged in. After a restart, log in once to start it.
- A sleeping Mac cannot be reached. If you want to use it from your phone, set it not to sleep.
- The key that protects the server keys is kept in your login keychain. If the keychain is locked, the server cannot read its keys.
- The data folder is `~/Library/Application Support/{{cli}}`. It holds `config.json` and `logs/{{daemon}}.log`.

## Update and uninstall

The commands are the same as on Linux. See [Update](install-linux.md#update), [Uninstall](install-linux.md#uninstall) and [All install flags](install-linux.md#all-install-flags).
