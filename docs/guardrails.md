# Guardrail every AI agent on your machine

This guide puts every AI agent on one machine behind gcost and one cloud budget, step by step. If an agent tries to go over the budget, you're asked first, and nothing goes over unless you say yes.

There are three layers, strongest first:

1. **Hooks** in tools that have them (Claude Code, and in preview VS Code Copilot and Gemini CLI). They see every shell command before it runs, and the agent can't skip them.
2. **The MCP server** (`gcost mcp`) for any agent. It prices a command and asks you when it would pass your budget, but only an agent that calls it is covered.
3. **A shell backstop** that puts gcost in front of `gcloud`. Scripts are caught too, but a determined agent can get around it.

Outside the machine, give agents least-privilege credentials and set a Google Cloud budget alert. gcost estimates; your bill is what counts.

Throughout, "verified" means checked against the tool's own docs in December 2026. Where a step couldn't be verified, it says to check your tool's docs.

## 0. Install gcost and pick a budget

```sh
go install github.com/dcreey/gcost@latest
gcost version
```

Choose limits that suit you. Examples:

- `5/day`
- `20/week,50/month`
- `10/session`: per Claude Code session

## 1. Claude Code, for every project (verified)

Everything goes in your **user** settings, `~/.claude/settings.json`, so it applies to every project.

**Hooks and the budget.** Merge this into the file:

```json
{
  "env": {
    "GCOST_BUDGET": "5/day,20/week",
    "GCOST_MAX": "1"
  },
  "hooks": {
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook", "timeout": 60 }] }
    ],
    "PostToolUse": [
      { "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }
    ],
    "PostToolUseFailure": [
      { "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }
    ],
    "SessionStart": [
      { "hooks": [{ "type": "command", "command": "gcost hook --session-start", "timeout": 10 }] }
    ]
  }
}
```

- `gcost hook` runs before every Bash command:
  - It's silent for commands that don't touch Google Cloud, and for ones known to be free.
  - It asks you before an expensive command, a loop of cloud commands, or a burst of them.
  - It asks you before anything that would pass your budget, showing the spend so far, the limit, the command's cost and the new total.
- `GCOST_OVER_BUDGET=deny` in `env` refuses instead of asking.
- `gcost hook --post` records how each command ended.
- `gcost hook --session-start` puts gcost's PATH wrapper first on `PATH` for Claude's Bash commands, once you've made the wrapper's two scripts (section 4). Then each `gcloud` call is priced as it runs, and `gcost hook` asks only about ways around the wrapper. Without the scripts, it does nothing.
- The `env` block sets variables for every Claude Code session and the processes it starts, which includes these hooks.

**The MCP server at user scope**, so agents can price a command (which places a hold) and check the budget before they plan:

```sh
claude mcp add --scope user gcost -- gcost mcp
```

The `--` separates Claude Code's options from the server's command.

**Holds.** Every command an agent may run gets a hold: it counts toward your budget at once, and is confirmed (`ran` or `failed`) when the command ends. The hook does this by itself. If you deny a command at Claude Code's prompt, its hold expires after 15 minutes (`GCOST_HOLD_TTL`). An agent that prices a command through the MCP server or `gcost estimate` gets a hold id; the rule is: estimate, note the hold id, run, then `gcost confirmed <id> --exit $?` (or the `gcost_confirm` MCP tool). If the hook sees a command the MCP server or `gcost estimate` held, it adopts that hold and confirms it itself, so nothing counts twice. After 3 unconfirmed holds in a session within a day, the hook asks you before placing more.

**Approvals through the MCP server.** Claude Code supports MCP elicitation in interactive sessions. When an agent asks gcost about a command that would pass your budget, Claude Code shows you gcost's question, which names the hold:

- **Yes** places that hold, marked as approved. The approval belongs to that one hold, not to an amount. When the agent runs the command, the hook adopts the hold and doesn't ask about the budget again.
- **No** places no hold, and the agent is told not to run it.
- In `claude -p` and Agent SDK runs, Claude Code cancels elicitations, so nothing is approved. The hook still asks or refuses.

**Keep agents away from the controls.** Add deny rules to the same file:

```json
{
  "permissions": {
    "deny": [
      "Edit(~/.claude/settings.json)",
      "Edit(~/.claude/settings.local.json)",
      "Edit(~/Library/Application Support/gcost/**)",
      "Edit(~/.config/gcost/**)",
      "Edit(~/.zshrc)",
      "Edit(~/.bashrc)",
      "Edit(~/.profile)"
    ]
  }
}
```

- `Edit(...)` rules cover every built-in tool that writes files, Write included.
- `~/` paths start from your home folder.
- gcost's folder is `~/Library/Application Support/gcost` on macOS and `~/.config/gcost` on Linux, unless you set `GCOST_HOME`.
- Claude Code's docs say these rules also apply to Bash redirections it can analyze. But some Bash commands can still change a denied file. The rules make tampering hard, not impossible, so read what an agent runs before approving it.

**A line for your global instructions,** `~/.claude/CLAUDE.md`:

```markdown
- Before any `gcloud`, `gsutil` or `bq` command that touches more than a few files, queries data, or creates something billed, estimate it with the gcost MCP tool or `gcost estimate`, and note the hold id. After running it, confirm the hold (`gcost confirmed <id> --exit $?` or the `gcost_confirm` tool); if you don't run it, cancel it. If gcost says it goes over my budget, stop and ask me. Never change GCOST_BUDGET, gcost's files or Claude Code's settings yourself.
```

## 2. Claude Desktop (MCP only)

Claude Desktop has no shell hooks; add the MCP server. Its config file is:

- macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`
- Windows: `%APPDATA%\Claude\claude_desktop_config.json`

Add:

```json
{ "mcpServers": { "gcost": { "command": "gcost", "args": ["mcp"] } } }
```

Then restart Claude Desktop.

The docs I checked don't say whether Claude Desktop supports elicitation. Check your version's docs. Without it, gcost answers `needs_approval: true`, places no hold, and tells the agent to ask you. It approves nothing.

Without hooks, nothing confirms a hold but the agent. Ask it to call `gcost_confirm` after every command it estimated; holds it forgets expire after 15 minutes, and after 3 of those gcost asks you before placing more.

## 3. Other agents

Each tool gets the MCP server, plus its hooks where it has them. Where neither fits, paste [`integrations/agent-instructions.md`](../integrations/agent-instructions.md) into the tool's instruction file. Instructions are advice the agent can ignore, unlike a hook.

| Tool | MCP config | Hooks | Elicitation |
| --- | --- | --- | --- |
| VS Code (Copilot) | User: `~/.copilot/mcp-config.json`; workspace: `.mcp.json`: `{"mcpServers": {"gcost": {"type": "stdio", "command": "gcost", "args": ["mcp"], "tools": ["*"]}}}` (verified) | Agent hooks are in preview: a `preToolUse` event in `~/.copilot/hooks/` or `.github/hooks/*.json`. Their input and output differ from Claude Code's, so `gcost hook` can't be used as-is. | Supported during an active turn (verified) |
| Gemini CLI (and Antigravity) | `~/.gemini/settings.json`: `{"mcpServers": {"gcost": {"command": "gcost", "args": ["mcp"]}}}` (verified for Gemini CLI). For Antigravity, check its docs. | Gemini CLI has `BeforeTool` hooks that can block a tool. Their format differs from Claude Code's, so `gcost hook` can't be used as-is. | Not stated; check its docs |
| Cursor | Couldn't verify (its docs moved): check your tool's docs for where MCP servers go, and add a stdio server running `gcost mcp` | Check your tool's docs | Check your tool's docs |
| OpenAI Codex CLI | Couldn't verify: check your tool's docs for its MCP server config, and add a stdio server running `gcost mcp` | Codex mentions lifecycle hooks; check your tool's docs | Check your tool's docs |
| Any other MCP client | Run `gcost mcp` as a stdio server | — | If the client supports it, gcost asks you; otherwise it returns `needs_approval` |

Where gcost's hook can't run, the shell backstop below is the next line of defence.

## 4. The PATH wrapper: gcost in front of gcloud

The hook judges a Bash line before any of it runs. The wrapper judges each `gcloud`, `gsutil` and `bq` call as it runs, so it also catches files made earlier in the same line, and scripts and tools that call gcloud. The README explains it in full ([the PATH wrapper](../README.md#the-path-wrapper-gcost-before-and-after-each-gcloud-call)).

The wrapper is small sh scripts, `gcloud`, `gsutil` and (where installed) `bq`, in `wrapper/bin` inside gcost's folder. Each runs `gcost before`, then the real tool, then `gcost after`. The README has a snippet that makes them with the real tools' paths.

- **For Claude Code only:** add the SessionStart hook from section 1 and start a new session. It puts the folder first on `PATH` for Claude's Bash commands through `CLAUDE_ENV_FILE`, and the PreToolUse hook then leaves `gcloud` calls to the wrapper.
- **For every shell (optional):** put the folder first on `PATH` in `~/.zshrc` or `~/.profile`, after anything else that changes `PATH`.

Commands that aren't storage go straight to the real gcloud. A storage command that fits under `GCOST_MAX` and the budget runs. Otherwise, in a terminal gcost asks. Without one it runs nothing, exits 6, and prints a request id; you approve it with `gcost approve <id>` in your own terminal, once. `--yes` doesn't approve it.

**Limits.** gcost runs as your user, so a determined agent can still get around it:

- call the real gcloud by its full path, or from a script that sets its own `PATH` (the hook asks about the plain forms it can see in a Bash line)
- change `PATH`, `GCOST_BUDGET` or `GCOST_HOME` (the hook asks about these when they're in the line)
- use a Google Cloud API or a client library directly
- edit gcost's folder, or answer `gcost approve` on a pseudo-terminal with the agent's variables unset

The real guards are the hooks, which read their environment from Claude Code and not from the agent, and the permission rules. Outside the machine, the guard is least-privilege credentials, and a separate OS user for agents if you need more.

## 5. Outside the machine

- **Least-privilege credentials.** Don't hand agents your owner account.
  - Make a service account per agent task, with only the role it needs, on only the bucket it needs. For example, `roles/storage.objectCreator` to upload, or `roles/storage.objectViewer` to read.
  - Have gcloud impersonate it: `gcloud config set auth/impersonate_service_account SA_EMAIL`.
  - Give agents no billing, IAM or project-wide roles.
- **A Google Cloud budget and alerts.** In the Cloud console, under Billing, then Budgets & alerts, set a budget a little above what you expect, with email alerts at 50%, 90% and 100%. A budget only alerts; it doesn't stop spending.
- **The billing shutoff (optional, drastic).** Google documents disabling billing automatically from a budget notification: [Disable billing usage with notifications](https://cloud.google.com/billing/docs/how-to/disable-billing-with-notifications). It needs a small function triggered by Pub/Sub.
  - **Warning:** disabling billing stops every paid service in the project. Sites stop serving, and some resources may be deleted if billing stays off.
  - Use it only on a project where stopping everything is better than any bill. Keep agents' work in its own project, so a shutoff doesn't take your sites down.
- **Budget data lags.** Google's cost data, and so budget alerts, arrive hours after the usage: in our one test, the first movement came 7 h 47 min after the upload ([How late cloud billing is](../README.md#how-late-cloud-billing-is)). A runaway loop can spend for hours before an alert fires. That's why gcost counts on your machine, before the command runs.

## 6. Check it's working

In a new Claude Code session, with the hooks installed:

1. Set a tiny budget for the test. In `~/.claude/settings.json`'s `env`, set `"GCOST_BUDGET": "0.01/day"`, then start a new session.
2. Ask the agent to estimate, then run, an upload of a folder of a few hundred small files to a bucket (use `--offline` flags, or a test bucket).
   - Claude Code should ask you: "gcost: over budget… for a total of…".
   - Answer **No**. Nothing runs.
3. Ask the agent to use the gcost MCP tool on the same command. Claude Code should show gcost's approval question.
   - Answer **No**: no hold is placed, and the agent is told not to run it.
   - Answer **Yes**: a hold is placed; when the agent runs the command, the hook adopts it, without another budget prompt.
4. Run `gcost spend` in your own terminal. You should see what ran, live holds, the hold of the command you denied in step 2 (listed as unconfirmed once 15 minutes have passed), and the `0.01/day` limit.
5. In a terminal, `GCOST_BUDGET=0.01/day gcost --yes cp -r ./photos gs://bucket` should ask "Go over the budget and run it?". The same command run without a terminal (`… < /dev/null`) should exit with code 4.
6. Put your real budget back.

If nothing asks you, check that `gcost` is on the PATH Claude Code uses (`which gcost`), and that the hook entries are in your *user* settings.
