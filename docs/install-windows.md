# Install on Windows

This page installs the {{name}} server for your own user on Windows, with Intel or ARM processors.

## Before you start

- A normal PowerShell window. The installer refuses to run elevated, so do not choose "Run as administrator".
- Git 2.40 or newer.

```powershell
winget install --id Git.Git -e --source winget
```

`winget` prints its download and install progress.

## Install

1. Run the installer in PowerShell.

```powershell
irm https://github.com/{{cli}}/{{cli}}/releases/latest/download/install.ps1 | iex
```

It prints:

```text
Installed {{cli}} and {{daemon}} in C:\Users\you\AppData\Local\Programs\{{cli}}
Service {{daemon}} registered and started; waiting for {{name}} to answer
{{name}} is running.

Next step: pair your first device with
  {{cli}} pair
```

The installer checks the release's Ed25519 signature before it unpacks anything, and stops with `Signature check failed` if the check fails.

2. If the output asked you to, add the folder to the `Path` of your user. In Windows, search for "Edit environment variables for your account", edit `Path`, add the folder from the message, and open a new PowerShell window.

3. Check that it runs.

```powershell
{{cli}} status
```

It prints:

```text
{{name}} 1.0.0 (windows/amd64)   server srv_k3f9…   name studio
link     relay wss://relay.example.com
agent    none
sessions none                         devices 0 paired, 0 online
```

4. [Pair your phone](pairing.md).

## What to know about Windows

- The server is a Scheduled Task named `{{daemon}}` that starts when you log on. After a restart, log on once to start it. There is no flag that installs it as a Windows Service.
- A sleeping PC cannot be reached. If you want to use it from your phone, set it not to sleep.
- The data folder is `%LOCALAPPDATA%\{{cli}}`. It holds `config.json` and `logs\{{daemon}}.log`.

## Update and uninstall

The commands are the same as on Linux. See [Update](install-linux.md#update), [Uninstall](install-linux.md#uninstall) and [All install flags](install-linux.md#all-install-flags).

Windows does not let a program delete itself while it runs. `{{cli}} uninstall` then adds a line that names the file you have to delete afterwards:

```text
Not removed: C:\Users\you\AppData\Local\Programs\{{cli}}\{{cli}}.exe is the program running now and Windows keeps it locked; delete it once this command has finished
```
