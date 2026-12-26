# Budgets and approvals

[Back to the README](../README.md)

Set a budget, and gcost keeps a running total of what your commands should cost. Anything that would go over needs your yes. An AI agent can't give it.

gcost used to judge each command alone. An AI agent that runs 10,000 commands at 10¢ each passes `--max-cost 1` every time, and spends $1,000. So gcost keeps a running total and a budget you set.

```sh
export GCOST_BUDGET=5/day,20/week,50/month   # or 10/session (per Claude Code session), 1/hour
gcost spend                                  # totals per window, top commands and buckets, holds
gcost spend --json --since 2026-12-01
```

**The ledger.** Every command gcost runs, or lets run, is recorded in a local file: `$GCOST_HOME/ledger.jsonl`, by default `gcost/ledger.jsonl` in your config folder (`~/.config` on Linux, `~/Library/Application Support` on macOS). Each line holds the time, the command (anything that looks like a token or key, and query strings, are removed), the bucket, the expected and worst cost, where it came from (`wrapper`, `hook`, `mcp` or `cli`), its state and its exit code. The file is only appended to, under a lock, so agents running at once don't corrupt it. Nothing leaves your machine.

**Holds, like a card authorisation.** Before a command runs, gcost places a *hold* for its expected cost. The hold counts toward your budget at once. When the command has run, the hold is *confirmed*, as `ran` or `failed`. A hold that's never confirmed expires after 15 minutes (`GCOST_HOLD_TTL`) and stops counting: the command was denied, or never ran.

- **The wrapper** (`gcost cp ...`) holds, runs and confirms in one process. You see no difference. The PATH wrapper's scripts do the same in three steps: `gcost before`, the tool, `gcost after`.
- **The Claude Code hook** places the hold before the Bash call, and confirms it after, with the exit code. If you deny the command at Claude Code's prompt, no post hook fires, and the hold simply expires.
- **`gcost estimate`** prints the bill and the hold: `gcost: hold 7f3a9c`. Whoever runs the command then settles it:

  ```sh
  gcost estimate cp -r ./photos gs://my-bucket      # gcost: hold 7f3a9c
  gcloud storage cp -r ./photos gs://my-bucket
  gcost confirmed 7f3a9c --exit $?                  # ran (exit 0) or failed; both count
  gcost cancel 7f3a9c                               # or: you didn't run it
  ```

  `--command "..."` checks it's the held command: a mismatch warns, and still records. Confirming twice changes nothing. An unknown id is an error. A hold confirmed after it expired is still recorded, since the command ran, but gcost exits 1 and says so. `--json` adds `hold_id`. `--no-hold` (or `--dry-run`) only estimates and records nothing.
- **The MCP server** places a hold when an agent prices a command, and the agent confirms it with `gcost_confirm` (or `gcost_cancel`).
- If the hook or the wrapper then sees a command that `gcost estimate` or the MCP server holds, it adopts that hold rather than placing a second one, and confirms it itself, so nothing is counted twice. A later `gcost confirmed` says it's already confirmed.

`gcost spend` lists live holds, and expired ones as "unconfirmed". After 3 holds in one Claude Code session (or from the MCP server) expire unconfirmed within a day, the hook and the MCP server ask you before placing more, and say why: commands are being denied, or run without gcost seeing them end. `gcost estimate` warns. To clear one sooner, `gcost cancel <id>` (it didn't run) or `gcost confirmed <id>` (it did); the ids are in `gcost spend`.

**What counts.**

| Counts toward spend | Doesn't |
| --- | --- |
| A command that ran (`ran`) | `gcost estimate --no-hold`, `--dry-run`, `gcost_spend_status` |
| A command that failed (`failed`): it may have written part of its files first | A hold that expired unconfirmed, or was cancelled |
| A live hold: placed, not yet confirmed, cancelled or expired | A prompt you answered no (recorded as `declined`, for the repetition count only) |
| A command gcost can't price: its worst case, or `GCOST_UNKNOWN_COST` (default $0.10), and it says so | A command gcost refused, free commands, and ones it doesn't know |

Spend is counted by expected cost. `gcost spend` also shows the worst case. Windows are rolling, so "day" means the last 24 hours, not since midnight. A `/session` limit follows the Claude Code session id in the hook. The wrapper applies it only when `GCOST_SESSION` names a session.

**Over budget, you decide.** When it places a hold, gcost adds the command's expected cost to what's been spent (and held) in each window. The check and the hold are one locked step, so two agents can't both take the last cent. If the total is over a limit, it asks *you*, showing the spend so far, the limit, the command's cost and the new total:

- The Claude Code hook returns "ask", so Claude Code puts the question to you. The agent can't answer it.
- The wrapper asks "Go over the budget and run it? [y/N]" when there's a terminal, and `gcost estimate` asks before placing the hold. Without a terminal both refuse with exit code 4 (even with `--yes`) and place no hold. Only a person can approve going over.
- The MCP server asks you through MCP elicitation, when the client supports it (Claude Code does in interactive sessions; VS Code Copilot does during a turn). The question names the hold ("Approve hold 7f3a9c for this one command?"). A yes places that hold, marked as approved: the approval belongs to the hold, not to an amount. When the hook or wrapper adopts it, they don't ask about the budget again. Without elicitation, the server places no hold, returns `needs_approval: true`, and tells the agent to ask you. `gcost_spend_status` never asks or approves; it only reports.
- `GCOST_OVER_BUDGET=deny` refuses instead of asking, everywhere.

`--budget 5/day` adds a limit for one command: it can make the budget stricter, never looser.

**Only you can approve or raise it.** gcost reads the budget only from its own environment (`GCOST_BUDGET`), never from the command line it's checking. Set it in your shell profile, or under `"env"` in your *user* Claude Code settings (`~/.claude/settings.json`). Don't let an agent edit that file, your shell profile or gcost's folder: add `Edit(...)` deny rules for them in Claude Code's permissions (they cover Write too; see [`guardrails.md`](guardrails.md)). The hook is the enforcement point for agents: it reads its environment from Claude Code, and it asks you about any line that sets a `GCOST_*` variable. With a wrapper alone (`gcost cp`, or the PATH wrapper), an agent controls its own environment and could change `GCOST_BUDGET` or `GCOST_HOME`, so the wrapper's budget stops runaway scripts and careless agents, not a determined one.

**Claude Code: the hooks.** They're in [`integrations/claude-code-settings.json`](../integrations/claude-code-settings.json):

```json
{
  "hooks": {
    "PreToolUse":         [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook", "timeout": 60 }] }],
    "PostToolUse":        [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }],
    "PostToolUseFailure": [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }],
    "SessionStart":       [{ "hooks": [{ "type": "command", "command": "gcost hook --session-start", "timeout": 10 }] }]
  }
}
```

- `gcost hook --session-start` turns on the PATH wrapper for the session, if it's installed (see [the PATH wrapper](wrapper.md)). Without it, the other hooks work as described here.
- `gcost hook` (before a Bash command) estimates every `gcloud storage` command in it, unless the PATH wrapper covers the session. It asks you if it's over budget or expensive, and otherwise stays silent. Whatever it lets through or asks about gets a hold keyed to Claude Code's tool call id, because it may run. A live hold the MCP server placed for the same command is adopted instead.
- `gcost hook --post` (after the command, and after a failed one) confirms those holds, `ran` or `failed`. It matches by the tool call id, or by the session and the exact command. A hold that never gets a post (you said no at the prompt, or the post hook isn't installed) expires after 15 minutes. Old ledgers' `pending` entries are read as holds placed at their time.

**Repetition and loops.** The hook also asks you first:

- after more than 20 cloud commands in 10 minutes (`GCOST_BURST=20/10m`; `GCOST_BURST=off` turns it off), declined ones included. Once over, every command asks until the window rolls on.
- when `gcloud storage` (or `gsutil`) runs inside a `for`, `while` or `until` loop, `xargs`, `parallel` or `find -exec`, and gcost can't tell how many times. It suggests one recursive `gcloud storage cp -r` or `rsync -r`, or packing small files into one archive first. Over a literal list (`for f in a b c`), gcost multiplies the cost by the number of items instead.
