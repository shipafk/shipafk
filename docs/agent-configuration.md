# Agent configuration

{{name}} lets you edit the instructions, skills and settings of Claude Code from the app, for yourself or for a project.

## 1. Turn the feature on

Add `"agent-config"` to the `features` list in the server's `config.json`, then restart the server. To change a project's files, `"landing"` must be on too.

## 2. Open the configuration

In the app, open **Servers**, then **Agent configuration**, and choose **Manage**. You need the member role or higher.

## 3. Choose whose files to change

| Scope | What it changes | Where the files are |
| --- | --- | --- |
| Global | Your own configuration on the server | Your configuration folder |
| Project | What everyone working on the project shares | The project's repository |

For a project, pick it under **Choose a project**. You need access to that project.

## 4. Edit a file

| Kind | Global | Project |
| --- | --- | --- |
| Instructions | `CLAUDE.md` | `CLAUDE.md` |
| Rules | `rules/<name>.md` | `.claude/rules/<name>.md` |
| Skills | `skills/<name>/SKILL.md` | `.claude/skills/<name>/SKILL.md` |
| Commands | `commands/<name>.md` | `.claude/commands/<name>.md` |
| Agents | `agents/<name>.md` | `.claude/agents/<name>.md` |
| Settings | `settings.json` | `.claude/settings.json` |
| MCP servers | not offered | `.mcp.json` |

A name holds lower case letters, digits and `-`, does not start with `-`, and has at most 64 characters. A file can be at most 256 KiB, and a file too large to send to the app cannot be opened there.

If your organisation manages settings on the server, that file is shown and can only be read.

## 5. Pass the checks

A skill, command or agent starts with a block between `---` lines. It holds a `name` equal to the file's name and a `description` of 1 to 1024 characters.

```markdown
---
name: release-notes
description: Writes release notes from the commits since the last tag.
---

List the changes in plain words.
```

Settings must be one JSON object, without comments. A mistake is reported with its line and column. In the project's `.mcp.json`, do not write a secret. Name an environment variable instead, as in `${API_TOKEN}`.

## 6. Save

A global file is saved at once, and the server keeps its 20 last versions. If the file changed since you opened it, load it again.

A project file is read from the default branch. Saving makes one commit, as you, on a branch that starts with `config/`, and lands it like other work. It shows in the landing queue as **Configuration**. An owner or admin sets the landing mode in the app: open the project, then **Settings**, then **Landing**. The project needs at least one commit, and the file must not be ignored by git.

While an earlier change of the same file is still landing, a new one is refused.

## 7. Delete a file

Rules, skills, commands and agents can be deleted. Other files can only be emptied.
