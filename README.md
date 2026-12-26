# gcost

**See what a Google Cloud command will cost before it runs.**

Many cloud commands cost money: some bill for every file they touch, some for the data they read, and some by the hour until you delete what they made. Nothing tells you first. gcost puts a price in front of the command and asks before running it. It covers `gcloud`, `gsutil` and `bq`. It's free, open source (MIT), and one small program with no dependencies. It's made for people and especially for AI agents, which run cloud commands without seeing a price.

Project page: https://usefulailab.org/projects/gcost

## Why

Any command can hide a big bill. Ours was a storage backup: the Useful AI Lab got a surprise $34 Google Cloud bill. A backup had copied about 685,000 small photos (60 GB), one by one, into an Archive-class bucket: about 685,000 separate write requests. Archive is the cheapest place to *keep* data, but it's one of the most expensive places to *write* it: each write costs 10 times what it costs in Standard, and every file is billed for a full year even if it's deleted the next day. gcost would have shown that before the first photo was copied.

## What it looks like

The example is a Cloud Storage upload. Every command gcost can price gets the same kind of bill.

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

These examples use Cloud Storage; `gcost estimate` takes [`bq`](#bigquery-bq) and [other `gcloud` commands](#other-gcloud-commands-billed-resources) the same way, and those run through the [PATH wrapper](#the-path-wrapper-gcost-before-and-after-each-gcloud-call). For storage you can write `gcost gcloud storage cp ...`, `gcost storage cp ...` or `gcost cp ...`. Without a terminal to ask in, gcost won't run anything unless you pass `--yes` or `--max-cost` (or set `GCOST_MAX`). The [PATH wrapper](#the-path-wrapper-gcost-before-and-after-each-gcloud-call) is different: called as plain `gcloud`, it runs what fits under `GCOST_MAX` and the budget without asking, and needs you only for the rest.

When gcost can't read something, tell it: `--class ARCHIVE`, `--location us-central1`, `--objects 685682`, `--bytes 60GB`. Pass `--egress gcp` if the machine runs in Google Cloud next to the bucket. Pass `--offline` to make no lookups at all.

**Storage commands it estimates.** `cp`, `mv`, `rsync`, `ls`, `du`, `rm`, `cat`, `objects update` (including class changes), `objects list`, `objects compose`, `buckets update` and `restore`.

**Storage commands it runs with a note.** Small ones such as `buckets describe`, IAM changes and `sign-url`, which cost well under a cent.

**Storage commands it doesn't estimate.** Anything else, such as `buckets relocate`. It says "not estimated" and asks.

### BigQuery (`bq`)

gcost prices `bq` commands too: through the wrapper (a `bq` script beside the others), the Claude Code hook, `gcost estimate bq ...` and the MCP tool.

- **`bq query`:** gcost runs `bq query --dry_run` on the same query, project and location (free: "you are not charged for performing a dry run", [Google](https://docs.cloud.google.com/bigquery/docs/running-queries)) and prices the bytes it would read at the on-demand rate, $6.25 per TiB in the `us` multi-region, with BigQuery's 10 MB minimum per table. The dry run is cached like gcost's other lookups (`GCOST_CACHE_TTL`, a day by default), so if a table grows within that time the estimate for the same query can be too low; `GCOST_CACHE_TTL=0` always asks again. An approval covers that exact query text, project and location, once.
  - It doesn't subtract the 1 TiB a month free tier (gcost can't see how much of it is used). On reservations or editions you pay for slots instead, so the price is an upper bound. `LIMIT` doesn't lower it.
  - **Unknown, so it asks:** a query on stdin (gcost won't take stdin from bq), `$` or a backtick in the query when the hook or MCP sees it before the shell runs (the wrapper sees the final text), an unknown flag or a `--flagfile` that sets flags, a statement type the per-TiB rate doesn't settle (scripts, `CALL`, `EXPORT DATA`, models), a dry run that gives only a lower bound, a failed dry run, a dry run that says 0 bytes over tables (row-level security, some external tables), a location gcost has no price for (only `us` so far), and a `--schedule`d query. With `--maximum_bytes_billed`, that's the worst case; add it to cap any query.
  - gcost adds `--dry_run` to its own command; it never edits yours. If bq's answer doesn't say it was a dry run, gcost doesn't trust it.
- **Free, passed silently:** `ls`, `show`, `head`, `rm`, `wait`, `cancel`, IAM commands, a plain `mk` (dataset, table or view), and your own `query --dry_run`.
- **Asks (it can't price them):** `load`, `cp`, `partition` (new data is stored monthly), `extract` (writes to Cloud Storage), `insert` (streaming), `update`, `shell`, `truncate`, and `mk` of a reservation, commitment, transfer, connection or materialized view.
- **Anything else** runs with a one-line note that its cost is unknown, and isn't counted.

Prices come from `data/rates.json`, which cites its source and date for every price. A price gcost doesn't have isn't guessed: the command asks.

### Other gcloud commands: billed resources

Every other `gcloud` command goes through gcost too (wrapper, hook, `gcost estimate`, MCP). gcost reads only the command's flags and gcloud's configured project, zone and region; it never looks a resource up.

- **Free, passed silently:** reads (`list`, `describe`, `get-*`, `logging read`, `ssh`), `config`, `auth`, IAM, `projects`, `services`, and stops and deletes.
- **Priced**, as "$X/hour, about $Y/month while it runs":
  - `compute instances create` (machine type incl. custom types, boot disk, local SSD, external IP, several names or `--count`; Spot at the on-demand rate)
  - `compute disks create`, `compute addresses create`
  - `container clusters create` and `node-pools create` (the $0.10/hour cluster fee plus the nodes; `--num-nodes` is per zone, so a regional cluster counts 3 zones; autoscaling's `--max-nodes` is the worst case)
  - `sql instances create` with a `db-custom-CPUS-MiB` tier or `--cpu`/`--memory` (zonal or high availability, SSD or HDD storage)
- **Priced once, as a build:** `builds submit` (and its alpha and beta) with `--tag` (a Dockerfile) or `--pack` (buildpacks), which only make an image. A build's length can't be known beforehand, so gcost counts its whole timeout on its machine as both the expected and the worst case, as if the free minutes were used up. The timeout is `--timeout` (a bare number is seconds; `10m`, `2h15m5s` and `PT1H` work too), else gcloud's `builds/timeout` setting, else Cloud Build's default of 60 minutes. The machine is `--machine-type`, else `e2-standard-2`. Disk beyond the free 100 GB (`--disk-size`) is priced for the same time. With the defaults that's 60 minutes × $0.006 = $0.36, so it runs under the default `GCOST_MAX` of $1. Every billing account gets 2,500 free build-minutes a month on `e2-standard-2` in the default pool, so the real charge may be $0; gcost doesn't assume any are left. Not priced: the uploaded source, the image in Artifact Registry and the logs, which are billed as storage. A build's hold lasts its timeout plus `GCOST_HOLD_TTL`, so it counts until the build can have ended, and an approval covers that build only: the same machine, timeout and disk, and for a config build the same file with the same contents.
- **Asks:** anything it can't price that creates, starts, resizes, deploys or updates something: GPUs, `instances start`/`set-machine-type`, managed instance groups, cluster and node-pool resizes, Autopilot (the fee is shown, the pods aren't), `sql instances patch`, `run deploy` (from source it also runs a build; the service isn't priced), `functions deploy`, a `builds submit` from a build config (`--config`, or `cloudbuild.yaml` in the current directory when there's no `--tag` or `--pack`: its steps can deploy or create anything, so gcost shows the minutes, using the config's timeout and machine type, and still asks; a remote config, a substitution in those fields, YAML it can't read or a private pool ask without a price), `builds submit --worker-pool`, a machine type it has no rate for, `builds triggers run`, `builds retry`, `builds approve`, Redis, Filestore, AlloyDB, Spanner, Bigtable, Dataproc, Vertex AI endpoints, and a command with no zone or region given or configured. Also an unknown flag followed by a word, or `--flags-file`.
- **Anything else** runs with a one-line note that its cost is unknown.

**Prices.** The table has VM vCPU and memory for the E2, N1, N2, N2D, T2D, C3, C3D and C4 families and the shared-core types, Cloud SQL (Enterprise edition), persistent disks, local SSD, IP addresses and the GKE fee, all in `us-central1`, plus Cloud Build's per-minute rates for the default pool's six machine types and its extra disk (one price for every region; read from [its pricing page](https://cloud.google.com/build/pricing) on 25 December 2026) (each row cites its page and date; the kill switch uses the same table). The VM, shared-core and Cloud Run rates were carried over from the kill switch's earlier table (recorded 24 December 2026); the Cloud SQL, disk, IP and GKE rates were read from Google's pages on 25 December 2026, and the disk rates' region label is assumed. Custom machine types, other families (N4, GPUs) and other regions ask until the owner runs `go run ./tools/fetchprices -rates`, which adds them from the free Cloud Billing Catalog API.

**Running resources and your budget.** A create holds `GCOST_RUNNING_HORIZON` of its cost (default 24h) against the budget. If it's still running after that, gcost keeps counting it by the hour: in each budget window it counts the larger of that hold and its rate over the hours it ran in the window, so a VM left on for a week counts a full day in every daily window and the week in a monthly one. A create that failed counts too (it may exist). Only a delete through gcost that succeeds, naming the same kind, project, location and name, ends it; the delete says how much a day it saves. `gcost spend` lists what's running and what it costs a day. If you deleted something another way (the console), `gcost gone <name>` (the person, in a terminal) stops it counting. Stopping a VM doesn't end the count (its disks and address are still billed), so it over-counts until the delete.

A create gcost can't price, run after you approve it, counts once as `GCOST_UNKNOWN_COST` (default $0.10) and isn't listed as running, so the ledger under-counts it. Watch those yourself.

### For AI agents

- **MCP:** add `gcost mcp` as a stdio server. Its tool `gcost_estimate` prices any command gcost knows, not only storage. It never runs anything. It places a hold for the command's cost and returns its `hold_id`; the agent runs the command, then calls `gcost_confirm` with the hold id and exit code, or `gcost_cancel` if it doesn't run it (see [Spending limits](#spending-limits)). `no_hold: true` gives a pure estimate.
- **MCP spend check:** `gcost_spend_status` shows what's been spent in each budget window, live holds, unconfirmed ones, your limits and what's left. Given an `expected_cost`, it says whether a command or batch of that cost would fit, so an agent can check before planning many commands. It's read-only: it records nothing and approves nothing.
- **Claude Code:** add the hooks in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json). Before any command estimated above $1 (set `GCOST_MAX`), Claude Code asks you first, and over your budget it refuses (see [Spending limits](#spending-limits)). Cheaper commands run as usual. With the wrapper scripts and the SessionStart hook, each `gcloud` call is also priced at the moment it runs ([the PATH wrapper](#the-path-wrapper-gcost-before-and-after-each-gcloud-call)).
- **Any agent:** paste [`integrations/agent-instructions.md`](integrations/agent-instructions.md) into its instructions.
- `--json` gives `confidence`, `min`, `expected`, `max`, every line with its SKU and source, `assumptions`, `unknowns` and `missingPermissions`.

For price questions about other services or clouds, try [OpenCloudCosts](https://pypi.org/project/opencloudcosts/), a multi-cloud pricing MCP server.

## The PATH wrapper: gcost before and after each gcloud call

The Claude Code hook sees a whole Bash line before any of it runs. So it can't price a line that makes files and then uploads them (`make-10M-files && gcloud storage cp -r files gs://b/`). And if `files` already holds 3 files, the hook prices 3. The wrapper closes that gap. It puts gcost in front of every `gcloud`, `gsutil` and `bq` call, at the moment the call runs.

The wrapper is small sh scripts, `gcloud`, `gsutil` and (where it's installed) `bq`, in `wrapper/bin` inside gcost's folder (`~/Library/Application Support/gcost` on macOS, `~/.config/gcost` on Linux, or `$GCOST_HOME`). Each runs gcost before the real tool and after it, and runs the tool itself. Here is the `gcloud` one, as made on a Mac with Homebrew:

```sh
#!/bin/sh
real='/opt/homebrew/bin/gcloud'
id=$(gcost before "${0##*/}" "$@") || exit   # stopped: over budget, or waiting for the person
[ -n "$id" ] || exec "$real" "$@"           # not a storage command: straight to the real tool
trap : INT TERM                             # Ctrl-C stops the tool, not this: the end is still recorded
"$real" "$@"; code=$?
gcost after "$id" "$code"
exit "$code"
```

To make them, with the real tools' paths found now (macOS; on Linux, set `D="$HOME/.config/gcost/wrapper/bin"`). Run it before the folder is on `PATH`; it refuses a path that is itself a wrapper script:

```sh
D="$HOME/Library/Application Support/gcost/wrapper/bin"
mkdir -p "$D"
for t in gcloud gsutil bq; do
  real=$(command -v "$t") || { echo "no $t on PATH" >&2; continue; }
  if grep -qs 'gcost before' "$real"; then echo "$real is a gcost wrapper: take $D off PATH first" >&2; continue; fi
  { printf '#!/bin/sh\nreal=%s\n' "'$real'"; cat <<'EOF'; } > "$D/$t"
id=$(gcost before "${0##*/}" "$@") || exit   # stopped: over budget, or waiting for the person
[ -n "$id" ] || exec "$real" "$@"           # not a storage command: straight to the real tool
trap : INT TERM                             # Ctrl-C stops the tool, not this: the end is still recorded
"$real" "$@"; code=$?
gcost after "$id" "$code"
exit "$code"
EOF
  chmod +x "$D/$t"
done
```

`gcost` must be on `PATH`: if it's missing, or fails, the script stops and the tool never starts. Run the snippet again after moving the Cloud SDK. To remove the wrapper, delete the folder.

**Not a storage command** (`gcloud config list`, `gcloud auth login`, `gsutil version`): `gcost before` prints nothing, and the script `exec`s the real tool, which keeps the same arguments, environment, terminal, stdin, signals and exit code. Interactive commands work as usual. The wrapper adds a few milliseconds per call, the time sh and gcost take to start.

**A storage command:** `gcost before` prices it with the real arguments and the files on disk at that moment, after the shell has expanded variables, `$(...)` and globs and applied any `cd`. It checks `GCOST_MAX` (default $1, as in the hook) and the budget, and places a hold, in one locked step. It prints only the hold's id on stdout, never reads stdin (so `cat x | gcloud storage cp - gs://b/x` works), and never runs the tool. Then the script runs the tool, and `gcost after <id> <exit code>` records how it ended. The script exits with the tool's own code, whatever `gcost after` does.

In a loop, each call is checked against what has been spent so far, so the budget stops the loop part way. Common `gsutil` commands (`cp`, `mv`, `rm`, `ls`, `du`, `cat`, `rsync`) are priced as their `gcloud storage` equivalents; other `gsutil` commands count as not estimated. A storage command that goes ahead prints one line to stderr, `gcost: gcloud: expected $0.0100, worst $0.0110.` (`GCOST_QUIET=1` turns it off).

**Stopping it.**
- **Ctrl-C, or SIGTERM to the whole process group:** the tool gets the signal and stops; the script ignores it, records the tool's exit (130 or 143, counted as failed, since some files may have been written) and exits with it.
- **SIGTERM to the script alone:** the tool keeps running until it finishes; then the script records it and exits.
- **SIGKILL to the script** (it can't be caught): the tool keeps running and `gcost after` never runs. The hold stays open, and a wrapper's open hold keeps counting toward your spend (`gcost spend` lists it as unconfirmed), so nothing is dropped.

**When the person has to decide:** over budget, above `GCOST_MAX`, an input gcost can't see, a command it can't price, or a burst of commands.
- **At a terminal**, gcost shows the bill and asks.
- **Without a terminal** (an agent's shell, a script run by an agent), the tool never starts. `gcost before` exits with code **6**, so the script does too, and prints:
  - the command as the shell expanded it, and how gcost priced it
  - the expected and worst cost
  - the reason
  - a request id

**Approval, step by step:**

1. The agent runs `gcloud storage cp -r files gs://b/`. It's over budget, so nothing runs. gcost prints the costs, the reason and `gcost approve 3f9a1c`.
2. The agent tells you what it wants to run and why. It can't approve the request itself.
3. In your own terminal, you run `gcost approve 3f9a1c`. gcost shows the command, the expected and worst cost, the number of local files and the reason, and asks you on your terminal (`/dev/tty`). If you say yes, it places an approved hold for that exact command, which counts toward your spend at once. `gcost approve` with no id lists the waiting requests (requests last an hour).
4. The agent runs the same command again within 15 minutes. It runs once. A second run needs a new approval.
5. If the command has grown since you approved it (it would cost more or upload more files), the approval doesn't cover it, and gcost asks again.

No flag, environment variable or gcost command lets an agent approve its own request:
- `gcost approve` refuses without a terminal.
- It refuses in an agent's shell (it checks `CLAUDECODE`, `CLAUDE_CODE_ENTRYPOINT` and similar variables). So does every gcost prompt: in an agent's shell there is never a terminal to answer, even a pseudo-terminal.
- The Claude Code hook asks you about any Bash line that runs `gcost approve`.
- `--yes` and `gcost estimate` don't override the budget.

An approval given through the MCP server's elicitation question also counts, as before. If an agent ran `gcost estimate` first, the approved hold is the one used and the estimate's hold is released, so the command counts once.

**Flags gcost doesn't know.** A flag gcost doesn't know never swallows the next `-r` or other flag. Followed by a plain word, it may or may not take that word as its value, which changes what gets uploaded, so gcost treats the cost as unknown and asks.

**Counting local files has a limit.** gcost stops counting after 1,000,000 entries or 2 seconds (set a lower count with `GCOST_MAX_LOCAL_FILES`). Past either limit, the number of files is unknown. gcost never lets the command through at the partial count: it asks, or refuses without a terminal, and says the worst case it shows is not a bound.

**If gcost can't price a storage command, or can't record its hold,** the command doesn't run.

**No loops back into itself.** When gcost runs gcloud or bq itself (its bucket lookups, its access token, its dry runs, and the command under `gcost cp`), it uses `GCOST_GCLOUD` or `GCOST_BQ` if set, or else the first one on `PATH` that isn't one of the wrapper's scripts (they're recognised by `gcost before` in their first lines). One that names a script is refused.

**What gcost itself runs.** Only these, all free reads, from one allow-list (`internal/realbin/allow.go`) that refuses anything else: `gcloud storage buckets describe`, `gcloud storage objects describe`, `gcloud auth print-access-token`, and `bq query --dry_run` with only the flags that say how to read a query and where it runs. Never a listing, never a command that creates or changes anything.

### Turn it on for Claude Code only

Claude Code runs the file named by `CLAUDE_ENV_FILE` before each Bash command. A SessionStart hook can add a line to that file. `gcost hook --session-start` does exactly that, and nothing outside Claude Code's shell changes. Your own terminal keeps the real gcloud. Add it next to the other hooks in `~/.claude/settings.json` (the full block is in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json)):

```json
"SessionStart": [{ "hooks": [{ "type": "command", "command": "gcost hook --session-start", "timeout": 10 }] }]
```

Make the two scripts once, then start a new session. For each session, the hook adds one line to the env file. Each time Claude's shell runs that line, it:
- puts the wrapper's folder first on `PATH`, unless it's already first;
- checks that `command -v gcloud` and `command -v gsutil` are the scripts, not an alias, a function or another folder. Only then does it mark the session in gcost's `wrapper/sessions` folder; otherwise it removes the mark. The mark tells the PreToolUse hook the wrapper is really in front. Before the first Bash command has run it, the hook prices commands as before: at worst the first command is counted twice, never zero times.

Claude Code's own guards that sit first on `PATH`, such as its `rm` guard, are untouched: they take other names. If the scripts aren't there, the session hook does nothing.

**The hook and the wrapper together.** In a session the wrapper covers, the PreToolUse hook doesn't price or hold `gcloud` calls itself: the wrapper does, so nothing is counted twice. The hook asks you about ways around the wrapper, and prices the calls the wrapper won't see:
- `gcloud` or `gsutil` run by a full path
- `gcost` run with `--yes` or `--max-cost`
- a change to `PATH` in the line (`PATH=...`, `export PATH`)
- `env -i` or `env -u`
- `command -p`
- `sudo`, `doas` or `su`
- `hash -p`, or an alias or function named gcloud
- touching the wrapper's folder
- running the Cloud SDK's own files
- calling Cloud Storage without gcloud: `storage.googleapis.com`, or `google.cloud` in a Python one-liner

In every session, with or without the wrapper, it also asks about `gcost approve`, about `gcost before` or `gcost after` run by hand (they could hold a command that never runs, or settle one as if it had ended), about changes to `GCOST_*` settings in the line, and about anything that touches gcost's ledger. If the scripts are missing, the hook prices commands as before.

**What the wrapper can't see.**
- **Google's client libraries and direct API calls** (Python, Go, Node, `curl` to the JSON API) never run gcloud.
- **A script that calls gcloud by its full path, or sets its own `PATH`.** The hook sees only the line that starts the script, not what's inside it.
- **A program that clears its environment.**
- **Other machines:** CI runners, Cloud Shell, servers.
- **An agent that sets out to get around it.** gcost runs as your user, so a determined agent can edit gcost's files, use a pseudo-terminal with the agent variables unset to answer `gcost approve`, or write and run a script that does any of the above. The hook asks about the plain forms of these, and Claude Code's `Edit(...)` deny rules ([`docs/guardrails.md`](docs/guardrails.md)) block editing the folder through its file tools. A separate OS user, least-privilege credentials, and the [billing kill switch](killswitch/README.md) are what stop the rest.

## Spending limits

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

**Only you can approve or raise it.** gcost reads the budget only from its own environment (`GCOST_BUDGET`), never from the command line it's checking. Set it in your shell profile, or under `"env"` in your *user* Claude Code settings (`~/.claude/settings.json`). Don't let an agent edit that file, your shell profile or gcost's folder: add `Edit(...)` deny rules for them in Claude Code's permissions (they cover Write too; see [`docs/guardrails.md`](docs/guardrails.md)). The hook is the enforcement point for agents: it reads its environment from Claude Code, and it asks you about any line that sets a `GCOST_*` variable. With a wrapper alone (`gcost cp`, or the PATH wrapper), an agent controls its own environment and could change `GCOST_BUDGET` or `GCOST_HOME`, so the wrapper's budget stops runaway scripts and careless agents, not a determined one.

**Claude Code: the hooks.** They're in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json):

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

- `gcost hook --session-start` turns on the PATH wrapper for the session, if it's installed (see [the PATH wrapper](#the-path-wrapper-gcost-before-and-after-each-gcloud-call)). Without it, the other hooks work as described here.
- `gcost hook` (before a Bash command) estimates every `gcloud storage` command in it, unless the PATH wrapper covers the session. It asks you if it's over budget or expensive, and otherwise stays silent. Whatever it lets through or asks about gets a hold keyed to Claude Code's tool call id, because it may run. A live hold the MCP server placed for the same command is adopted instead.
- `gcost hook --post` (after the command, and after a failed one) confirms those holds, `ran` or `failed`. It matches by the tool call id, or by the session and the exact command. A hold that never gets a post (you said no at the prompt, or the post hook isn't installed) expires after 15 minutes. Old ledgers' `pending` entries are read as holds placed at their time.

**Repetition and loops.** The hook also asks you first:

- after more than 20 cloud commands in 10 minutes (`GCOST_BURST=20/10m`; `GCOST_BURST=off` turns it off), declined ones included. Once over, every command asks until the window rolls on.
- when `gcloud storage` (or `gsutil`) runs inside a `for`, `while` or `until` loop, `xargs`, `parallel` or `find -exec`, and gcost can't tell how many times. It suggests one recursive `gcloud storage cp -r` or `rsync -r`, or packing small files into one archive first. Over a literal list (`for f in a b c`), gcost multiplies the cost by the number of items instead.

## Guardrail every AI agent on your machine

[`docs/guardrails.md`](docs/guardrails.md) is a step-by-step guide to putting all AI work on one machine behind gcost and one budget:

- Claude Code for every project: user-level hooks, the budget, the MCP server, and permission rules so agents can't edit the controls
- Claude Desktop, VS Code Copilot, Gemini CLI, Cursor, Codex and any MCP client
- the PATH wrapper in front of `gcloud`, and what it can't stop
- least-privilege credentials, and Google Cloud budgets and alerts
- how to check it's working

## How late cloud billing is

Google's cost figures, and the budget alerts built on them, arrive hours after the usage. We measured it once.

**The test, 25 December 2026.** We uploaded 1,000 empty files to an Archive-class bucket in us-central1, about $0.05 at list price. The upload ran from 03:24:31 to 03:24:35 UTC. The files and the bucket were deleted afterwards.

| Signal | First saw it (UTC) | Delay |
| --- | --- | --- |
| Cloud Monitoring request counts (all 1,000 writes) | 03:29:15, on our first check, so possibly sooner | under 5 minutes |
| gcost's kill switch check (every 15 minutes) | 03:30:58 | 6.5 minutes |
| Google's budget messages | cost went from $0.19 to $0.20 at 11:11:20 | first movement after 7 h 47 min; the full $0.05 not there after 16 hours (still being measured) |

The limits of this test:
- **It's one test.** Delays vary by service and by day.
- **The full $0.05 still hadn't shown up** in the budget messages by 19:51 UTC, more than 16 hours after the upload.
- **The first cent may not be ours.** We can't tell whether it came from this test.
- **Fresh messages, stale figures.** Budget messages arrived about every 25 minutes, but the cost in them was old.

**What it means.** A budget alert reports late and is no brake: a runaway loop can spend for most of a working day before Google's figures move. That's why gcost counts on your machine before each command runs. It's also why the [kill switch](killswitch/README.md) reads Cloud Monitoring's request counts every 15 minutes rather than waiting for the budget.

## Billing kill switch

gcost prices commands before they run. [`killswitch/`](killswitch/README.md) is a backstop for everything else: a small Cloud Run service that unlinks billing from a Google Cloud project when it runs away. It acts on a monthly budget per project plus a total for the billing account. It also runs a usage check every 15 minutes that reads Cloud Monitoring, which is minutes behind where budgets are hours behind: the check alerts at 50% of a budget and switches off at 100%. It prices stored data, requests, egress, Cloud Run, BigQuery, VMs, disks and Cloud SQL by region, and shares the billing account's free tiers out once; in December 2026 its estimates came within $0.08 of each project's bill (0.3% on the $34.62 one). It starts in dry-run, never touches the project it runs in, and costs $0 within Google's free tiers. It's set up with OpenTofu through `sh killswitch/setup.sh`, which plans by default.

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

- **Prices** are Google's own list prices, in US dollars. BigQuery, machine and database prices come from its pricing pages, each with its source and date. Cloud Storage prices are every SKU from its Cloud Billing Catalog API. The storage ones are refreshed weekly and cross-checked with [google-cloud-pricing-cost-calculator](https://github.com/Cyclenerd/google-cloud-pricing-cost-calculator).
- **Storage rules** are in [`data/ops.yaml`](data/ops.yaml). They map each storage command to Google's billed operations (Class A, Class B, free), and each rule cites the Google page it comes from and the date it was checked. They cover:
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

- **Weekly:** a GitHub workflow fetches storage prices from Google (free) and opens a pull request when any changed.
- **Monthly:** another workflow checks whether the Google pages behind each rule have changed, and opens an issue if so.
- **Your copy:** `gcost update` fetches the newest prices yourself.

Details: [`docs/updating.md`](docs/updating.md). Design and plans: [`docs/plan.md`](docs/plan.md). Tests: [`docs/testing.md`](docs/testing.md).

## What it costs

Nothing to use or to run. It runs on your machine. The end-to-end tests cost under $0.001 a run. See [`docs/costs.md`](docs/costs.md).

### What gcost costs to run

gcost makes a small, fixed number of lookups per estimate, however many files or objects the command touches. It never lists a bucket.

- **The calls:** gcloud's settings are read from its own files (gcost doesn't start gcloud for them); at most 2 bucket reads (`buckets.get`, a Class B operation, $0.0000004 each in Standard); at most 2 reads of named objects (the same price; others are assumed the average size); one access token and 2 Cloud Monitoring queries per bucket counted (free up to 1 million a month). Each one is shown on the bill, and `--offline` skips them all.
- **The cache:** answers are kept for a day under `$GCOST_HOME/cache/` (`GCOST_CACHE_TTL` or `--cache-ttl`, `0` to turn it off). A repeat estimate makes no calls at all, and the bill says "from cache, 3h old". Use `--refresh` to look again, or `gcost cache clear`. A "permission denied" answer is kept for an hour at most. Access tokens are never written.
- **Bounds:** for a Bash line with no storage command, the Claude Code hook returns in microseconds without opening anything. The ledger is read back only 32 days, so a big one doesn't slow each command. Walking local files stops at 1 million entries or 2 seconds; past that the bill gives a lower bound at low confidence, and the count past it is unknown, so the command asks first. Pass `--local-files`/`--local-bytes` for a huge tree.
- **Speed** (an M-series Mac, SSD): an estimate with no lookups to make takes about 5 ms, and the hook about 3 ms for an ordinary command. Sizing local files reads 4 folders at a time: 10,000 files in about 10 ms, 100,000 in about 80 ms. Past 4 the disk, not gcost, is the limit.

## Licence

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE), which credits the projects gcost cross-checks with and learned from.

Part of the [Useful AI Lab](https://usefulailab.org): free, useful tools with no running cost, no tracking and open source code.
