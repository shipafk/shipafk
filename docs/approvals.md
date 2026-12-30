# Approvals

When Claude Code needs permission to use a tool, you can answer from any of your devices.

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

## Plans

In plan mode, Claude Code writes a plan before it changes anything. The plan opens as a formatted page.

| Choice | What it does |
| --- | --- |
| **Start** | The agent works to the plan and asks before each edit. |
| **Start, accept edits** | The agent works to the plan and edits files without asking. |
| **Keep planning** | The agent stays in plan mode. Write what should be different, and it plans again. |

An answered plan stays in the conversation.

## Trust a folder

The first time Claude Code works in a folder, it asks whether you trust the files in it, before it reads anything. Allow it only for code you know: a project can bring its own settings and commands. If you deny it, the session does not start. The answer is Claude Code's own setting and counts for that folder from then on.

## Questions from the agent

Claude Code can ask up to four multiple-choice questions at once. You get a notification such as `The agent has a question`, and the session shows **Answer needed**.

1. Open it and pick an option for each question. Where several are allowed, pick as many as fit.
2. To answer in your own words, choose **Other** and type up to 2,000 characters.
3. Choose **Send answer**. The agent goes on with it.

**Deny**, **Deny and stop** and **Answer in terminal** work as for any approval. If the app cannot read the questions, answer them in the terminal.

When the card says `The agent is asking` and offers no answers, choose **Answer in terminal**.
