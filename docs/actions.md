# Actions and services

An action is a command that you define once for a project and then start from the app, as a task or as a service.

## 1. Turn the feature on

Add `"actions"` to the `features` list in the server's `config.json`, then restart the server.

## 2. Define an action

Add it under `actions` in [the project file](project-file.md). A `task` runs once and ends. A `service` keeps running.

```json
{
  "actions": [
    { "id": "test", "label": "Tests", "kind": "task", "command": "npm test" },
    { "id": "web", "label": "Web server", "kind": "service", "command": "npm run dev", "port": 3000 }
  ]
}
```

Actions and environments are read from the main checkout only. A session cannot remove a protection by editing its own copy of the file.

A connected integration can offer tasks of its own. If one has the same id as an action in the project file, the project file's action is used.

## 3. Run a task

Open the project, then **Actions**, and choose **Run**. Under **Run in**, pick the main checkout or a session. You need the member role or higher.

**Run log** shows the output. Env values of 8 characters or more are masked in it. A log holds up to 50 MiB and is kept for 30 days. **Cancel run** sends Ctrl-C, and closes the terminal after 10 seconds. Only the member who started the run, or an admin, can cancel it. A restart of the server marks running tasks as failed.

## 4. Run a service

Choose **Start**. The **Processes** screen has Start, Stop and Restart, and shows each service as Running, Stopped, Restarting or Crashed.

- One copy of a service runs for each folder.
- A service that stops by itself is started again after 1, 2, 4, 8 and 16 seconds. After those 5 restarts it shows as Crashed.
- After 10 healthy minutes the count starts again.
- Stopping sends Ctrl-C, and closes the terminal after 10 seconds.
- Services that run when the server stops are started again when it starts.
- When the env file sets no `PORT`, the service gets the declared `port` as `PORT`. If that port is already taken, the service still starts.
- If you remove a running service from the project file, only an admin can stop it.

### Keep a hosted workspace up

A [hosted workspace](hosted.md#sleep-and-wake) stops when nothing needs it. For a service that has to go on while no device is connected, such as a bot or a receiver of web hooks, set `"keep_alive": true`:

```json
{ "id": "bot", "label": "Bot", "kind": "service", "command": "npm run bot", "keep_alive": true }
```

- It counts while the service runs in the main checkout, also while it waits to be restarted. A copy that runs in a session's worktree does not count.
- A service that you stopped, or that shows as Crashed, does not count. There is no time limit otherwise.
- The value is read when the service starts. After you change it, restart the service.
- It has no effect on your own server.

## 5. Give an action an environment

Set `environment` to a name under `environments`. The action gets the variables of that environment's `env_file`, always from the main checkout. It also gets the variables of the project's local [databases](databases.md). Where both set a name, the env file wins.

A task does not run if the env file is missing or cannot be read. A service treats a missing file as empty.

## 6. Require a clean main checkout

With `"require_clean_main": true`, the action runs only when you start it in the main checkout, on the default branch, with nothing uncommitted and not behind the remote. Otherwise the message names what is wrong, for example:

```text
The main checkout has uncommitted changes, so commit or discard them first.
```

## 7. Protect an environment

Set `"protected": true`. This table shows the result with no `min_role` set.

| Role | Run a task, or start or restart a service | Stop a service | See key names, masked values and history | Reveal, change or restore values |
| --- | --- | --- | --- | --- |
| Viewer | No | No | No | No |
| Member | No | No | Yes | No |
| Admin | Yes, with a device confirmation | Yes | Yes | Yes, with a device confirmation |
| Owner | Yes, with a device confirmation | Yes | Yes | Yes, with a device confirmation |

In an environment that is not protected, a member can do all of these. Revealing and changing values still needs a device confirmation.

`min_role` changes the table in two ways:

- For actions and services, it replaces the role needed. So `"min_role": "member"` lets members run a protected action, still with a device confirmation. No value lets a viewer run one.
- For env values, it can only raise the role needed. A protected file always needs an admin or the owner.

If several environments name one env file, the strictest one applies to its values.

Before a protected action runs, the app shows the command, environment, branch and commit for you to confirm. If one of them changes after that, you are asked to check and confirm again. Protected runs and refusals are recorded in the audit log.

Protection applies to what you do with actions and on the Env screen. It changes no file permissions, so it does not limit what a terminal or an agent session on the server can read.
