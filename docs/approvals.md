# Approvals

When Claude Code needs permission to use a tool, you can answer from any of your devices.

## Turn the feature on

Approvals come with sessions. Add `"agent:claude-code"` and `"sessions"` to the `features` list in the server's `config.json`, then restart the server.

## Answer an approval

1. You get a notification such as `Bash needs your approval`, and the session shows **Approval needed**.
2. Open it and read what the agent wants to do. Values that look like secrets are masked.
3. Choose one of these.

| Choice | What it does |
| --- | --- |
| **Allow once** | The tool runs this one time. |
| **Always allow** | The tool runs, and the permission rule Claude Code suggested is applied. |
| **Edit and allow**, then **Allow edited command** | Your edited command runs instead. Only the input of a shell command can be edited. **Back to the original** drops your edit. |
| **Deny** | The tool does not run. You can add a message of up to 2,000 characters for the agent. Without one, it is told `Denied from the app.` |
| **Deny and stop** | The tool does not run, and the agent stops its turn. The session waits for your next prompt. |
| **Answer in terminal** | The app steps back, and Claude Code asks in its own terminal. |

**Always allow** shows only what Claude Code suggests: rules to always allow, folders to allow access to, or accepting all edits. Each one says how far it reaches:

- for this session
- in this project, only for you
- in this project, for everyone
- in all your projects

Read the scope before you choose. A choice for everyone in the project reaches other members too.

## Who can answer

Only the member whose session it is. Admins and the owner cannot answer for someone else, and are told:

```text
You do not have access to this.
```

The first answer counts. A second device that answers is told that the approval is already in its new state, for example `This approval is already allowed.` Notifications are then withdrawn on your devices.

## Approval states

| State | What it means | What to do |
| --- | --- | --- |
| `pending` | It waits for your answer. | Answer it. |
| `allowed` | You allowed it. | Nothing. |
| `denied` | You denied it. | Send a prompt if you want the agent to do something else. |
| `deferred` | It left the app unanswered: you chose the terminal, the session ended or failed, the server restarted, or the agent stopped waiting. | If the session is running, answer in its terminal. Otherwise resume the session. |
| `expired` | Nobody answered within 24 hours. | Open the session's terminal, where Claude Code shows its own question. |

## After 24 hours

The approval expires. It is not allowed and not denied: Claude Code falls back to its own permission prompt in the terminal and waits there.

## When the server restarts

Every waiting approval becomes `deferred`. The restart also stops the agent, so the session is [parked and resumed](sessions.md#after-a-restart-or-update). Send a prompt to carry on. If the agent tries the tool again, you get a new approval.

## Questions from the agent

When the agent asks you a question rather than for permission, the card says `The agent is asking`. Choose **Answer in terminal**.
