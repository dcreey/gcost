# gcost

**See what a `gcloud storage` command will cost before it runs.**

Google Cloud Storage bills every upload, download, listing and early delete. A command that touches thousands of files can cost real money, and nothing tells you first. gcost puts a price in front of the command and asks before running it. It's free, open source (MIT), and one small program with no dependencies. It's made for people and especially for AI agents, which run cloud commands without seeing a price.

Project page: https://usefulailab.org/projects/gcost

## Why

The Useful AI Lab got a surprise $34 Google Cloud bill. A backup had copied about 685,000 small photos (60 GB), one by one, into an Archive-class bucket: about 685,000 separate write requests. Archive is the cheapest place to *keep* data, but it's one of the most expensive places to *write* it: each write costs 10 times what it costs in Standard, and every file is billed for a full year even if it's deleted the next day. gcost would have shown that before the first photo was copied.

## What it looks like

```
$ gcost cp -r ./photos gs://my-backup
gcost: gcloud storage cp -r ./photos gs://my-backup
  Bucket gs://my-backup: ARCHIVE, us-central1 region, soft delete 7 days; 0 objects, 0 bytes
  Local: 685,682 files, 60.00 GB (55.88 GiB) (walked on disk, free)

  Uploads, 1 per file (objects.insert): 685,682 one-shot  685,682 operations × $0.00005  =  $34.28  (worst $37.71)
  Upload bandwidth (ingress)                              55.879 GiB, free               =      $0
  Minimum storage: 365 days of archive                    20,396 GiB-days × $0.00004     = $0.8158  [committed]

  Charged as it runs:        $34.28
  Committed minimum storage: $0.8158  (owed even if the data is deleted early)
  Expected total:            $35.10
  Then storage, while kept:  $0.0671 per month

  ! Writing to archive: each write costs 10 times as much as Standard, and every file is billed for 365 days. ...
  ! 685,682 small files (average 87.5 KB). Packed into one archive they would be 1 write ($0.000050) instead of $34.28.
  ...
Run it? Expected $35.10, worst case $39.34. [y/N]
```

That's the same backup at today's prices: the writes alone come to $34.28, which is what the lab was billed. Keeping the 60 GB costs about 7 cents a month. In Standard, the same writes would have cost $3.43; packed into one archive first, a fraction of a cent.

## Install

You need Go 1.27 or newer, or a release binary. You also need the [Google Cloud CLI](https://cloud.google.com/sdk/docs/install) to *run* commands. gcost can estimate without it.

```sh
go install github.com/dcreey/gcost@latest
```

Or download a binary from the releases page and check it against `SHA256SUMS`:

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

## Use

```sh
gcost cp -r ./photos gs://my-bucket            # estimate, ask, then run
gcost estimate rsync -r ./site gs://my-bucket  # estimate and place a hold; never runs
gcost confirmed 7f3a9c --exit $?               # after running it yourself: settle the hold
gcost --max-cost 1 rm -r gs://my-bucket/old    # run only if it costs $1 or less (exit 4 if not)
gcost estimate --json du gs://my-bucket        # a bill for programs and agents (with hold_id)
gcost estimate --no-hold cp ./a gs://my-bucket # a pure estimate: records nothing
gcost spend                                    # what gcost let run, against your budget (GCOST_BUDGET)
gcost update                                   # fetch the latest prices
```

You can write `gcost gcloud storage cp ...`, `gcost storage cp ...` or `gcost cp ...`. Without a terminal to ask in, gcost won't run anything unless you pass `--yes` or `--max-cost` (or set `GCOST_MAX`).

When gcost can't read something, tell it: `--class ARCHIVE`, `--location us-central1`, `--objects 685682`, `--bytes 60GB`. Pass `--egress gcp` if the machine runs in Google Cloud next to the bucket. Pass `--offline` to make no lookups at all.

**What it estimates.** `cp`, `mv`, `rsync`, `ls`, `du`, `rm`, `cat`, `objects update` (including class changes), `objects list`, `objects compose`, `buckets update` and `restore`.

**What it runs with a note.** Small commands such as `buckets describe`, IAM changes and `sign-url`, which cost well under a cent.

**What it doesn't estimate.** Anything else, such as `buckets relocate`. It says "not estimated" and asks.

### For AI agents

- **MCP:** add `gcost mcp` as a stdio server. Its tool `estimate_gcloud_storage_cost` never runs anything. It places a hold for the command's cost and returns its `hold_id`; the agent runs the command, then calls `gcost_confirm` with the hold id and exit code, or `gcost_cancel` if it doesn't run it (see [Spending limits](#spending-limits)). `no_hold: true` gives a pure estimate.
- **MCP spend check:** `gcost_spend_status` shows what's been spent in each budget window, live holds, unconfirmed ones, your limits and what's left. Given an `expected_cost`, it says whether a command or batch of that cost would fit, so an agent can check before planning many commands. It's read-only: it records nothing and approves nothing.
- **Claude Code:** add both hooks in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json). Before any `gcloud storage` command estimated above $1 (set `GCOST_MAX`), Claude Code asks you first, and over your budget it refuses (see [Spending limits](#spending-limits)). Cheaper commands run as usual.
- **Any agent:** paste [`integrations/agent-instructions.md`](integrations/agent-instructions.md) into its instructions.
- `--json` gives `confidence`, `min`, `expected`, `max`, every line with its SKU and source, `assumptions`, `unknowns` and `missingPermissions`.

For price questions about other services or clouds, try [OpenCloudCosts](https://pypi.org/project/opencloudcosts/), a multi-cloud pricing MCP server.

## Spending limits

gcost used to judge each command alone. An AI agent that runs 10,000 commands at 10¢ each passes `--max-cost 1` every time, and spends $1,000. So gcost keeps a running total and a budget you set.

```sh
export GCOST_BUDGET=5/day,20/week,50/month   # or 10/session (per Claude Code session), 1/hour
gcost spend                                  # totals per window, top commands and buckets, holds
gcost spend --json --since 2026-12-01
```

**The ledger.** Every command gcost runs, or lets run, is recorded in a local file: `$GCOST_HOME/ledger.jsonl`, by default `gcost/ledger.jsonl` in your config folder (`~/.config` on Linux, `~/Library/Application Support` on macOS). Each line holds the time, the command (anything that looks like a token or key, and query strings, are removed), the bucket, the expected and worst cost, where it came from (`wrapper`, `hook`, `mcp` or `cli`), its state and its exit code. The file is only appended to, under a lock, so agents running at once don't corrupt it. Nothing leaves your machine.

**Holds, like a card authorisation.** Before a command runs, gcost places a *hold* for its expected cost. The hold counts toward your budget at once. When the command has run, the hold is *confirmed*, as `ran` or `failed`. A hold that's never confirmed expires after 15 minutes (`GCOST_HOLD_TTL`) and stops counting: the command was denied, or never ran.

- **The wrapper** (`gcost cp ...`) holds, runs and confirms in one process. You see no difference.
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
| A command gcost can't price: its worst case, or `GCOST_UNKNOWN_COST` (default $0.10), and it says so | A command gcost refused, and non-storage gcloud commands |

Spend is counted by expected cost. `gcost spend` also shows the worst case. Windows are rolling, so "day" means the last 24 hours, not since midnight. A `/session` limit follows the Claude Code session id in the hook. The wrapper applies it only when `GCOST_SESSION` names a session.

**Over budget, you decide.** When it places a hold, gcost adds the command's expected cost to what's been spent (and held) in each window. The check and the hold are one locked step, so two agents can't both take the last cent. If the total is over a limit, it asks *you*, showing the spend so far, the limit, the command's cost and the new total:

- The Claude Code hook returns "ask", so Claude Code puts the question to you. The agent can't answer it.
- The wrapper asks "Go over the budget and run it? [y/N]" when there's a terminal, and `gcost estimate` asks before placing the hold. Without a terminal both refuse with exit code 4 (even with `--yes`) and place no hold. Only a person can approve going over.
- The MCP server asks you through MCP elicitation, when the client supports it (Claude Code does in interactive sessions; VS Code Copilot does during a turn). The question names the hold ("Approve hold 7f3a9c for this one command?"). A yes places that hold, marked as approved: the approval belongs to the hold, not to an amount. When the hook or wrapper adopts it, they don't ask about the budget again. Without elicitation, the server places no hold, returns `needs_approval: true`, and tells the agent to ask you. `gcost_spend_status` never asks or approves; it only reports.
- `GCOST_OVER_BUDGET=deny` refuses instead of asking, everywhere.

`--budget 5/day` adds a limit for one command: it can make the budget stricter, never looser.

**Only you can approve or raise it.** gcost reads the budget only from its own environment (`GCOST_BUDGET`), never from the command line it's checking. Set it in your shell profile, or under `"env"` in your *user* Claude Code settings (`~/.claude/settings.json`). Don't let an agent edit that file, your shell profile or gcost's folder: add `Edit(...)` deny rules for them in Claude Code's permissions (they cover Write too; see [`docs/guardrails.md`](docs/guardrails.md)). The hook is the enforcement point for agents. With the wrapper alone, an agent controls its own environment and could change `GCOST_BUDGET` or `GCOST_HOME`, so the wrapper's budget stops runaway scripts and careless agents, not a determined one.

**Claude Code: the hooks.** They're in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json):

```json
{
  "hooks": {
    "PreToolUse":         [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook", "timeout": 60 }] }],
    "PostToolUse":        [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }],
    "PostToolUseFailure": [{ "matcher": "Bash", "hooks": [{ "type": "command", "command": "gcost hook --post", "timeout": 30 }] }]
  }
}
```

- `gcost hook` (before a Bash command) estimates every `gcloud storage` command in it. It asks you if it's over budget or expensive, and otherwise stays silent. Whatever it lets through or asks about gets a hold keyed to Claude Code's tool call id, because it may run. A live hold the MCP server placed for the same command is adopted instead.
- `gcost hook --post` (after the command, and after a failed one) confirms those holds, `ran` or `failed`. It matches by the tool call id, or by the session and the exact command. A hold that never gets a post (you said no at the prompt, or the post hook isn't installed) expires after 15 minutes. Old ledgers' `pending` entries are read as holds placed at their time.

**Repetition and loops.** The hook also asks you first:

- after more than 20 cloud commands in 10 minutes (`GCOST_BURST=20/10m`; `GCOST_BURST=off` turns it off), declined ones included. Once over, every command asks until the window rolls on.
- when `gcloud storage` (or `gsutil`) runs inside a `for`, `while` or `until` loop, `xargs`, `parallel` or `find -exec`, and gcost can't tell how many times. It suggests one recursive `gcloud storage cp -r` or `rsync -r`, or packing small files into one archive first. Over a literal list (`for f in a b c`), gcost multiplies the cost by the number of items instead.

## Guardrail every AI agent on your machine

[`docs/guardrails.md`](docs/guardrails.md) is a step-by-step guide to putting all AI work on one machine behind gcost and one budget:

- Claude Code for every project: user-level hooks, the budget, the MCP server, and permission rules so agents can't edit the controls
- Claude Desktop, VS Code Copilot, Gemini CLI, Cursor, Codex and any MCP client
- a shell backstop in front of `gcloud`, and what it can't stop
- least-privilege credentials, and Google Cloud budgets and alerts
- how to check it's working

## Billing kill switch

gcost prices commands before they run. [`killswitch/`](killswitch/README.md) is a backstop for everything else: a small Cloud Run service that unlinks billing from a Google Cloud project when it runs away. It acts on a monthly budget per project plus a total for the billing account. It also runs a usage check every 15 minutes that reads Cloud Monitoring, which is minutes behind where budgets are hours behind: the check alerts at 50% of a budget and switches off at 100%. It starts in dry-run, never touches the project it runs in, and costs $0 within Google's free tiers. It's set up with OpenTofu through `sh killswitch/setup.sh`, which plans by default.

## Works with limited permissions

gcost never stops you because it couldn't look something up, and it never lists your bucket to find out. Listing is billed. For each thing it can't read, it falls back, says what it assumed, and lowers its confidence:

- **Bucket settings.** It first tries reading them, which needs `storage.buckets.get`. If it can't, it uses your `--class`/`--location`, then the bucket in your Terraform files. Failing that, it shows a range across storage classes, for example "this could cost $3.43 (Standard) to $35.10 (Archive)".
- **How many objects a bucket holds.** This comes from Cloud Monitoring and needs `monitoring.timeSeries.list`. Without it, gcost uses `--objects`/`--bytes` or your local files. Failing that, it gives a range up to a stated ceiling, and tells you what listing would cost to find out.
- **Prices.** If prices are more than 45 days old, every bill says so.
- **gcloud.** Without gcloud, or without a login, gcost estimates from the command and your files alone.
- **Unknown flags** are listed as "not estimated", and the rest is priced.

Every bill says **high**, **medium** or **low** confidence. When the worst case is far above the expected total (more than 5×, or more than $1 above it and more than 1.5×), gcost warns loudly. With low confidence, `--max-cost` checks the worst case.

**Inputs gcost can't see** make the cost unknown, so gcost never prices them at $0. Examples are a shell variable or command (`gs://$B/`, `$(ls)`, backticks), stdin (`-`, `--read-paths-from-stdin`), a local source that doesn't exist (yet), and a glob that matches nothing. For these, the bill lists the inputs, and an upload's worst case adds up to 1 million files and 1 TiB. The command then counts at its worst case in the ledger, and the Claude Code hook, the wrapper and the MCP server all ask first with that worst case: "gcost can't see what `gs://$B/` is, so the cost is unknown: worst case $0.0550." The same worst-case check applies when gcost couldn't count part of what a command touches (objects under a prefix, an object's size) and the gap is big. The budget and `GCOST_MAX` are checked against the worst case, but the ledger keeps the expected figure.

The hook reads a Bash line the way the shell will run it, in these ways:
- It follows a `cd` earlier in the line, from Claude Code's working directory, so `cd job && gcloud storage cp -r files gs://b/` finds `job/files`.
- A `cd` it can't follow (`cd $D`, `cd -`, or one inside a loop, an `if` or after `||`) makes relative sources unknown.
- A `cd` inside `( ... )` doesn't carry past the closing parenthesis.
- Redirections (`2>&1`, `> log`) aren't arguments.

## How accurate is it?

- **Prices** are every Cloud Storage SKU from Google's own Cloud Billing Catalog API, in US dollars. They're refreshed weekly and cross-checked with [google-cloud-pricing-cost-calculator](https://github.com/Cyclenerd/google-cloud-pricing-cost-calculator).
- **Rules** are in [`data/ops.yaml`](data/ops.yaml). They map each command to Google's billed operations (Class A, Class B, free), and each rule cites the Google page it comes from and the date it was checked. They cover:
  - listing at 1,000 per page
  - resumable and parallel composite uploads
  - sliced downloads
  - retries
  - minimum storage durations and early-delete fees
  - retrieval fees
  - soft delete
  - class changes
  - egress, inter-region transfer and replication
  - the free tier
- **It can't know:**
  - your free-tier use this month (so it never subtracts the free tier)
  - discounts and taxes
  - the age of many objects at once
  - whether destination names already exist
  - how many objects sit under a prefix (Google's metrics count whole buckets)
- **It assumes:**
  - your machine is outside Google Cloud for downloads
  - retries add up to 10% in the worst case
- **Before each release**, end-to-end tests compare its predicted operation counts with what Google itself counted on a real bucket.

gcost estimates; your Google Cloud bill is what counts. Set a budget alert on every project.

## How it stays up to date

- **Weekly:** a GitHub workflow fetches prices from Google (free) and opens a pull request when any changed.
- **Monthly:** another workflow checks whether the Google pages behind each rule have changed, and opens an issue if so.
- **Your copy:** `gcost update` fetches the newest prices yourself.

Details: [`docs/updating.md`](docs/updating.md). Design and plans: [`docs/plan.md`](docs/plan.md). Tests: [`docs/testing.md`](docs/testing.md).

## What it costs

Nothing to use or to run. It runs on your machine. The end-to-end tests cost under $0.001 a run. See [`docs/costs.md`](docs/costs.md).

### What gcost costs to run

gcost makes a small, fixed number of lookups per estimate, however many files or objects the command touches. It never lists a bucket.

- **The calls:** gcloud's settings are read from its own files (gcost doesn't start gcloud for them); at most 2 bucket reads (`buckets.get`, a Class B operation, $0.0000004 each in Standard); at most 2 reads of named objects (the same price; others are assumed the average size); one access token and 2 Cloud Monitoring queries per bucket counted (free up to 1 million a month). Each one is shown on the bill, and `--offline` skips them all.
- **The cache:** answers are kept for a day under `$GCOST_HOME/cache/` (`GCOST_CACHE_TTL` or `--cache-ttl`, `0` to turn it off). A repeat estimate makes no calls at all, and the bill says "from cache, 3h old". Use `--refresh` to look again, or `gcost cache clear`. A "permission denied" answer is kept for an hour at most. Access tokens are never written.
- **Bounds:** for a Bash line with no storage command, the Claude Code hook returns in microseconds without opening anything. The ledger is read back only 32 days, so a big one doesn't slow each command. Walking local files stops at 1 million entries or 2 seconds; past that the bill gives a lower bound at low confidence. Pass `--local-files`/`--local-bytes` for a huge tree.
- **Speed** (an M-series Mac, SSD): an estimate with no lookups to make takes about 5 ms, and the hook about 3 ms for an ordinary command. Sizing local files reads 4 folders at a time: 10,000 files in about 10 ms, 100,000 in about 80 ms. Past 4 the disk, not gcost, is the limit.

## Licence

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE), which credits the projects gcost cross-checks with and learned from.

Part of the [Useful AI Lab](https://usefulailab.org): free, useful tools with no running cost, no tracking and open source code.
