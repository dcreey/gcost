# gcost: design and plan

## The problem

Cloud Storage bills every request. A script that touches many files can cost more in an hour than a small project spends in a month, and nothing warns you first. The Useful AI Lab found this out with a surprise $34 bill after a backup of about 70,000 small photos into an Archive-class bucket. People get caught by this, and AI agents get caught more, because they run `gcloud storage` commands without seeing a price.

gcost puts the price in front of the command: `gcost <gcloud storage args>` prints a line-item bill, then runs the command only after a yes, `--yes`, or a `--max-cost` ceiling.

## Nothing like it existed (checked December 2026)

- **google-cloud-pricing-cost-calculator** (Cyclenerd, Apache-2.0) prices Terraform-described resources from a daily pricing file. It doesn't look at commands. gcost uses its file as a weekly cross-check (`tools/crosscheck`) and credits it in NOTICE. gcost doesn't ship it.
- **gcp-cost-mcp-server** (nozomi-koborinai, MIT, Go) answers price questions over MCP from the Catalog API, with free-tier logic. It doesn't price commands. gcost's catalog client is about 60 lines of its own code, so nothing is vendored. Credited in NOTICE.
- **OpenCloudCosts** (MIT): a multi-cloud pricing MCP server. `llms.txt` sends agents there for general price questions.

## Decisions

- Go, standard library only, one binary. It needs `gcloud` only to run commands and read bucket settings. It estimates without it.
- MIT licence. No servers, no paid APIs, no AI in CI.
- Prices are data (`data/prices.json`) and rules are data (`data/ops.yaml`), both embedded with go:embed, so the binary works offline and every number can be traced.
- `ops.yaml` is written in JSON syntax. JSON is valid YAML, so people can read it as YAML, and gcost reads it with `encoding/json`. A YAML parser would be a dependency.
- **A running total (December 2026).** Judging each command alone let an agent spend $1,000 in 10,000 commands of 10¢, each under `--max-cost 1`. gcost now keeps a ledger and a budget:
  - The ledger is a local JSON-lines file, append-only. A change of state (`ran`, `failed`) is a new line with the same id, never a rewrite, so a crash loses at most a line, and the history can be audited.
  - Locking is a lock file created with `O_EXCL`, with a bounded wait and a stale-lock break after 30 seconds. `flock` would be more robust after a crash, but the standard library has none on Windows, and gcost ships for Windows.
  - **Holds replace pending** (December 2026, after the owner's live 2¢ test). The hook recorded `pending`, the person denied the command at Claude Code's prompt, no post hook fired, and 1¢ that never ran stayed counted forever. Now every command that may run gets a hold, like a card authorisation: it counts at once, is confirmed `ran` or `failed` (both count: a failed `cp` may have written 9,000 of 10,000 files), or expires unconfirmed after `GCOST_HOLD_TTL` (15 minutes, longer than Claude Code's 10-minute Bash limit) and stops counting. Under-counting a denied command for 15 minutes is the cost; the alternative was counting it forever. `--clear-pending` is gone. Old `pending` records read as holds placed at their time.
  - `gcost estimate` places a hold and prints its id; `gcost confirmed <id> --exit N` and `gcost cancel <id>` settle it, so an agent without hooks can be counted accurately. The id is 6 random hex characters (8 if 6 keep colliding), unique in the ledger: random, not a hash, so the same command twice gets two holds. `--no-hold` is a pure estimate that records nothing. Confirming twice is a no-op; an expired hold confirmed late is still recorded (the command did run) but exits 1, so the spend isn't lost and the agent learns to confirm sooner.
  - The budget check and the hold are one locked step (`Ledger.PlaceHold`), so parallel processes never both take the last cent.
  - Unconfirmed holds are a signal: after 3 in one Claude Code session (or from the MCP server) within 24 hours, the hook and the MCP server ask the person before placing more, and say why. The MCP server can't see Claude Code's session id, so it counts by source.
  - The hook and the wrapper adopt a live hold from gcost mcp or gcost estimate for the same command (matched by its canonical, redacted form) that no tool call has taken, instead of placing a second hold. If the person approved it, they don't ask about the budget again; the `GCOST_MAX` ask stays unless it was approved.
  - Spend is counted by expected cost, as the budget is stated; the worst case is shown beside it. With low confidence, `--max-cost` still compares the worst case per command.
  - Windows are rolling (24 hours, 7 days, 30 days), not calendar periods, so nothing resets at midnight and lets twice the limit through.
  - The budget comes only from gcost's own environment. `--budget` can only add limits, so it can tighten but never loosen. The Claude Code hook reads its environment from Claude Code, not from the command it's checking, which makes it the enforcement point for agents; the README says not to let an agent edit the settings that hold it. A budget that doesn't parse refuses (wrapper) or asks (hook) rather than running unchecked; a ledger that can't be read only blocks when a budget is set.
  - The hook's post step can't count on an exit code from Claude Code (Bash's `tool_response` has none), so a call with none is confirmed `ran`, which counts. `PostToolUseFailure` confirms it `failed`, with the exit code from its error text.
  - **Over budget asks; it doesn't stop the work** (the owner's call). The hook returns "ask", the wrapper asks at a terminal, and the MCP server asks through elicitation. Only the person can approve: an agent can't answer Claude Code's prompt or an elicitation, and `--yes` doesn't approve going over. `GCOST_OVER_BUDGET=deny` keeps the old refusal.
  - An MCP approval belongs to one hold: the elicitation names the hold id, and a yes places that hold marked approved (`overOK`). It no longer covers "one command up to an amount" for an hour (`GCOST_APPROVAL_TTL` is gone). `gcost_spend_status`'s planned-amount approval was dropped: an approval with no hold has nothing to tie to, and it would have to be matched to a later command by amount. The tool is read-only again; it still says whether a planned cost fits.
  - **Constant cost to run (December 2026).** gcost's own lookups are a fixed number per estimate, never a listing and never one per file or object: at most 2 bucket describes (`MaxBucketLookups`), 2 named-object describes (`MaxObjectLookups`, the rest assumed the average size), one access token and two Monitoring queries per bucket counted. The hook returns before any of that for a Bash line with no storage command (about 2 µs). The ledger is read from the end back 32 days (`LookBack`, longer than the longest budget window), so its size doesn't slow each command. The local walk stops at 1M entries or 2 s (or `GCOST_MAX_LOCAL_FILES`) and reports a lower bound at low confidence. The count past it is unresolved, so the command asks (or, under the wrapper with no terminal, waits for approval).
  - **Lookup cache (December 2026).** Bucket settings, Monitoring counts, object metadata and gcloud's storage settings are cached under `$GCOST_HOME/cache/` for `GCOST_CACHE_TTL` (24h default; `--cache-ttl`, `--refresh`, `gcost cache clear`). Keyed by gcloud's configuration (the active configuration file and its mtime, the credential stores, `CLOUDSDK_*`), so an account or project switch starts fresh without a gcloud call. Denials are kept an hour at most; not-found, not-signed-in and network errors never; tokens never. Counts a few hours old are fine for an estimate (Monitoring's are minutes old anyway); the bill names their age. Not done: widening the worst case of a sync with deletes for cached counts.
  - **Emulator tests (December 2026).** The release gate also runs the real gcloud against fake-gcs-server, so predicted requests are checked against what gcloud sends, not against gcost's own idea of gcloud. A counting proxy in the test does the counting (the emulator has no request metrics), only successful requests count, and gcost's own lookups are subtracted. Extras gcloud sends that gcost doesn't price (a destination-folder check, a listing to expand a source, name checks before a move, getStorageLayout) are documented tolerances, not silent: each is listed in docs/testing.md. A tripwire proxy and a guard make sure nothing reaches Google. It found one real gap, the metadata read before a named object, now priced.
  - `GCOST_GCLOUD` names the real gcloud. Without it, every place gcost runs gcloud itself (its lookups, its token, the command under `gcost cp`) takes the first one on `PATH` that isn't a wrapper script (`internal/realbin`, which looks for `gcost before` in a file's first bytes), and with none it fails as not installed rather than fall back to the wrapper.
  - **The PATH wrapper (December 2026).** The hook prices a whole Bash line before any of it runs, so `make-10M-files && gcloud storage cp -r files gs://b/` can't be priced, and a folder that holds 3 files and then grows is priced at 3. The owner wanted gcost to run exactly before and after each gcloud call. Each part has one job (the owner's call): two 7-line sh scripts named `gcloud` and `gsutil` in `$GCOST_HOME/wrapper/bin` run `gcost before`, then the real tool (its path written in when the script is made, by the README's snippet), then `gcost after <id> <code>`. A first version had gcost run the tool itself (`--shim`, with exec, a child process and signal forwarding in Go); the scripts replaced that, and the shell does the running and the signals. `gcost before` reuses gcost's own wrapper path (`wrap`, the guard, holds and adoption), but never runs anything:
    - The arguments are the tool's own (gcost reads no flags from them), and `GCOST_MAX` defaults to $1 as in the hook.
    - A non-storage command prints nothing, exit 0, and the script `exec`s the tool. A storage command is priced with the real arguments and directory at that moment, checked and held in one locked step, and only the hold id goes to stdout. It never exits 0 without an id, so a storage command can't run unpriced; if gcost is missing or fails, the script stops.
    - It asks on `/dev/tty` (only when stderr is a terminal), so stdin stays gcloud's. With nobody to ask, it exits 6 with a request id.
    - The script traps INT and TERM, so after Ctrl-C (which stops gcloud) it still runs `gcost after`. After SIGKILL nothing runs, so a wrapper hold that's never confirmed keeps counting past its 15 minutes (`Entry.Counts`): the wrapper holds only just before gcloud starts, so an open one means gcloud may have done work.
    - Approval is `gcost approve <id>` at a terminal, refused in an agent's shell. It places an approved hold for that canonical command, and that hold is used once. The existing hold/adoption design carries it.
    - Adoption now checks the price: a hold (from `gcost approve`, `gcost estimate` or MCP) priced more than 1% below what the command costs now doesn't cover it, so pricing a folder of 3 files and then uploading it with 500 isn't covered by the old hold.
    - A local count stopped at its limit is an unresolved input, so it never passes at the partial count.

    For Claude Code only, `gcost hook --session-start` adds the folder to `PATH` through `CLAUDE_ENV_FILE`, which Claude Code runs before each Bash command, and the same line marks the session each time Claude's shell runs it, so the hook trusts the wrapper only once it's really on PATH. Then the PreToolUse hook leaves `gcloud` calls to the wrapper (no double count) and asks about ways around it that it can see in the line. A separate OS user would be the only real boundary against a determined agent; that's documented, not built.
  - Two variables exist for the integration tests: `GCOST_NOW` fixes the clock, and `GCOST_MONITORING_URL` points Monitoring lookups at a server on 127.0.0.1 or localhost (nothing else is accepted, so the access token never leaves the machine).
- gcost never lists a bucket and never reads or writes an object to make an estimate. Its own lookups are one `buckets.get` (Class B) per bucket, one `objects.get` for a single named object, and Cloud Monitoring reads, which are free up to 1 million time series a month. They show on the bill as "gcost's lookup".

- **Billing kill switch (December 2026).** gcost prices commands; it can't see what runs elsewhere. `killswitch/` is the backstop, inside gcost and GCP-only (AWS and Azure have native budget actions to document, not code to write). It follows Google's documented pattern (budget → Pub/Sub → a private Cloud Run service that unlinks billing) and adds a 15-minute usage check from Cloud Monitoring, priced with gcost's price data, because budget data lags hours and usage metrics lag minutes. Dry-run first, armed by the owner; per-project grants only; the guard project is never switched off; budgets count cost before credits so they never fire late; every part sits in a free tier (killswitch/README.md, Running cost).
  - **The check acts on one number: the month-to-date estimate**, from one query per metric per project (month start to now, hourly points). Monitoring bills per time series returned, not per point, so the month costs the same as an hour, and nothing is cached or stored. It alerts at configurable percentages of each budget (default 50%, through Error Reporting, free) and switches off at 100%. Storage requests are priced per bucket, at the dearest class the bucket holds bytes in (`storage/v2/total_bytes`) and its location type, with Class A and B from gcost's rules. Unknown buckets, unmapped methods and buckets past `max_buckets` are priced at the dearest class. This made the incident's estimate $34.28, matching the bill, instead of $68.57. A $/hour burn limit and a month-end projection were tried and dropped (December 2026): they were hard to explain, and the projection would fire on a short ordinary burst early in the month. The 23 Dec incident (about 85k Archive writes an hour), replayed against a $10 budget, alerts at 50% after 73 minutes and switches off at 2 hours 28 minutes.
  - **Setup is OpenTofu** (pinned 1.13.1, google provider 8.12.0, lock file committed), because it has grown to about 50 resources that gcloud scripts can't diff, re-run or undo safely. State and settings stay on the owner's machine (`~/.config/gcost/`). The image is built outside Tofu (`gcloud builds submit`), so a plan never rebuilds. `setup.sh` is a thin wrapper: plan by default, refuses to apply without state unless told `--fresh` or `--adopt`, remembers mode, image and test projects only after a successful apply. The live gcloud-made setup is adopted with import blocks (killswitch/IMPORT.md). Tests use a fake tofu and gcloud, static checks on the HCL for the safety rules, and `tofu test` with mock providers; nothing in them reaches Google.

## How an estimate is made

1. **Parse** (`internal/parse`). Accepts `gcloud storage cp ...`, `storage cp ...` or `cp ...`, with gcloud's global flags and short-flag clusters (`-rn`). Unknown flags are kept and reported as "not estimated". The rest of the estimate still goes ahead.
2. **Facts** (`internal/facts`):
   - Local files: walked on disk, which is free. Each file's size matters, because of gcloud's thresholds.
   - Bucket: `gcloud storage buckets describe --raw` gives the class, location, location type, hierarchical namespace, Autoclass, turbo replication, soft delete, retention and project.
   - Object counts and bytes: Cloud Monitoring's `storage/v2/total_count` and `total_bytes`, split into live, noncurrent and soft-deleted.
   - gcloud's own settings, read from its property files (installation, active configuration, `CLOUDSDK_STORAGE_*`) instead of running `gcloud config list`, which costs about 200 ms of Python startup: resumable and composite thresholds, and whether composite uploads are on.
3. **Rules** (`data/ops.yaml`). Each command turns into methods, each method has a class (A, B or free), and the class is priced at the right SKU. That SKU depends on location type, storage class, hierarchical namespace and Autoclass.
4. **Bill** (`internal/estimate`). Each line is count × unit price, with the SKU id and the rule's source URL. The bill shows:
   - what's charged as the command runs
   - the committed minimum-duration storage
   - the lowest plausible, expected and worst-case totals
   - storage per month afterwards
   - confidence
   - warnings, missing permissions, assumptions and unknowns
5. **Decide** (`main.go`):
   - Asks interactively, or runs with `--yes`.
   - With `--max-cost`/`GCOST_MAX`, runs only under the ceiling and exits 4 otherwise. The ceiling is checked against the expected total, or the worst case when confidence is low.
   - Exit codes: 3 when nobody could be asked, 5 when a command can't be estimated and `--max-cost` is set.
   - A command that runs returns gcloud's own exit code.

## Which operations are worth estimating

These are worth it, because one command can cost dollars:

| Command | What it costs | Model |
| --- | --- | --- |
| `cp`/`mv` local → bucket | Class A per file at the destination class; replication into dual/multi-region; minimum duration (30/90/365 days) for Nearline/Coldline/Archive; early delete when replacing young cold objects | per file, by size: one-shot up to 8 MiB, resumable above (still 1 Class A), parallel composite from 150 MiB on Standard buckets (parts + compose + free deletes + soft-deleted parts) |
| `cp`/`mv` bucket → local | Class B per object (more for sliced downloads), retrieval fee per GiB for cold classes, internet egress per GiB | listing pages for wildcards and `-r` |
| `cp`/`mv` bucket → bucket | rewrite (Class A at the destination class), retrieval at the source class, transfer between locations, replication | `mv` adds free deletes, soft delete and early delete at the source |
| `rsync` | full listing of both ends on every run, then uploads/downloads of changes, deletes with `-d` | listing is shown as its own line |
| `ls -r`, `du`, `objects list` | Class A per 1,000 objects at the bucket's class | the cheap-looking command that isn't: listing an Archive bucket costs 10× Standard |
| `rm` (many objects) | deletes are free, but soft delete keeps billing storage, and early delete is charged for young cold objects | exact for a single object (its age is read), worst case for many |
| `objects update --storage-class` | rewrite at the new class, retrieval, early delete of the old copy, new minimum duration | a lifecycle rule avoids the early delete |
| `cat` | like a download | |
| `restore` | Class A Standard per object, plus 1 per 1,000 for bulk | |

| `buckets relocate` | $0.04/GiB relocation fee, 1 Class A op per object moved, inter-region transfer (waived on custom dual-region overlap), destination replication; temporary dual-location storage + Storage Intelligence noted | no cold retrieval or early-delete fees |

These aren't worth estimating, because they're a handful of operations and well under a cent. gcost runs them with a note: `buckets create/describe/delete`, IAM get/set/bindings, labels and settings, `objects describe`, `hmac`, `sign-url` (local), `service-agent`, `folders`, `managed-folders`, `hash`, read-only `batch-operations` (`jobs list/describe/cancel/delete`), `--help`. `buckets update` is priced (one patch) and notes what its settings do later.

gcost doesn't estimate these yet. It says so and asks:

- `batch-operations jobs create` (prints structured warnings covering Storage Intelligence, Class A listing pages even on `--dry-run`, and per-object Class A + Class B or early-delete caveats)
- `diagnose`, which writes test objects
- Storage Insights and Intelligence
- Anywhere Cache
- S3 or other non-Google URLs

## What it can't know

These are listed on every bill:

- free-tier use this month
- discounts, negotiated prices and taxes
- the age of objects when there are many of them
- whether destination names already exist
- how many objects match a prefix (Monitoring counts whole buckets)
- whether the machine runs inside Google Cloud (pass `--egress gcp`)

Failed requests are generally not billed. gcloud retries up to 23 times, though, and a request that succeeded but timed out is billed twice. So the worst case adds 10% to write counts, which is gcost's own assumption, stated in `ops.yaml`.

## Works with limited permissions

gcost never crashes or blocks because a lookup failed, never quietly assumes the cheapest case, and never lists a bucket to fill a gap. Each fact falls back step by step:

| Fact | Best source | Fallbacks, in order |
| --- | --- | --- |
| Storage class, location, soft delete | `buckets.get` (permission `storage.buckets.get`) | `--class`, `--location`, `--soft-delete-days` → the bucket in local Terraform (`google_storage_bucket` with a literal name) → a range across Standard, Nearline, Coldline and Archive, with Standard as the expected case (Google's default) and Archive as the worst; location assumed `us-central1` single region; soft delete assumed 7 days (Google's default) |
| Object count and bytes | Cloud Monitoring (permission `monitoring.timeSeries.list`, API on) | `--objects`, `--bytes`; for uploads, local files → otherwise a range from zero up to a stated ceiling (1 million objects, 1 TiB), with the price of listing to find out |
| One object's size and age | `objects.get` (permission `storage.objects.get`) | a range, with the age unknown |
| Prices | the embedded file, or a fresher one from `gcost update` | if the Catalog API fails, `update` uses the repo's published copy; if prices are more than 45 days old, every bill warns |
| gcloud | installed and signed in | estimates from the command and local files alone and says so; running needs gcloud |
| The command | known commands and flags | unknown flags are listed under "not estimated" and the rest is priced; unknown commands are "not estimated" |

**Confidence:**

- **High** means every fact came from Google.
- **Medium** means some came from flags or Terraform, a metric was more than a day old, or a flag was unknown.
- **Low** means the class or an object count needed for the estimate is unknown.

A **big gap** is a worst case more than 5× the expected total, or more than $1 above it while also more than 1.5× it, and it gets a loud warning. (A $1 gap alone was too eager: the README's backup, $35.10 expected and $39.34 worst, is only 12% apart.) With low confidence, `--max-cost` and the hook compare the worst case.

`--json` carries `confidence`, `min`, `expected`, `max`, `assumptions`, `unknowns`, `warnings`, `notEstimated` and `missingPermissions` (each with its exact IAM permission name).

## AI integration

- `gcost mcp`: a stdio MCP server, standard library JSON-RPC, with four tools: `gcost_estimate` (places a hold and returns `hold_id`), `gcost_confirm` and `gcost_cancel` (settle it), and `gcost_spend_status` (spend against the budget, and whether a planned cost fits; read-only). None runs anything. When a hold would go over the budget, it asks the person through elicitation (if the client declared it), naming the hold, and places it only on a yes. A run tool would hold, run and confirm like the wrapper.
- `gcost hook`: a Claude Code PreToolUse hook on Bash. It finds `gcloud storage` commands in compound shell lines, loops, `xargs`, `parallel` and `find -exec`. It asks the person first when one would go over the budget (or denies it, with `GCOST_OVER_BUDGET=deny`), when one is estimated above `GCOST_MAX` (default $1), can't be estimated, has inputs gcost can't see (a shell variable or command, stdin, a missing local source: counted and checked at the worst case), has low confidence with a big gap, runs in a loop it can't count, or comes after too many commands in a row (`GCOST_BURST`). Otherwise it stays silent, and it never approves anything itself. `gcost hook --post` (PostToolUse) records how each command ended. `gcost hook --session-start` turns on the PATH wrapper for the session; then `gcost hook` prices only what gets past the wrapper. In every session it asks about `gcost approve`, `GCOST_*` changes and gcost's ledger. See `integrations/claude-code-settings.json` and the README's "Spending limits".
- `integrations/agent-instructions.md`: rules to paste into an agent's instruction file.
- `llms.txt`.

## Keeping it right

- **Prices.** `.github/workflows/prices.yml` runs weekly:
  - It fetches the Catalog API (free) with workload identity federation, so no key is stored.
  - It cross-checks the prices with Cyclenerd's file and runs the tests.
  - If any price changed, it opens a pull request. Unchanged SKUs keep their dates, so the diff shows only real changes.
- **Rules.** `.github/workflows/docs.yml` runs monthly. It hashes the main text of every cited page and opens an issue when one changes. A person then re-reads the page and updates the rule and its `checked` date.
- **gcloud behaviour.** Thresholds come from gcloud SDK 588.0.0's source (`ops.yaml` names the files). A new gcloud release can change them, so re-check them when the SDK's storage code changes. gcost also reads the user's own overrides from `gcloud config`.
- **Accuracy.** The end-to-end tests compare predicted counts with Cloud Monitoring's `api/request_count` by method on a real bucket, before every release (`docs/testing.md`).

## Phases

1. **Done (v0.1):**
   - Cloud Storage prices and rules
   - the wrapper, `estimate`, `--json`, `--max-cost`
   - the fallbacks and confidence
   - the MCP server and hook
   - unit tests
   - the workflows
2. **Next:**
   - The owner creates the test bucket and the workload identity setup, then runs the end-to-end tests once. Any rule they prove wrong gets fixed.
   - First release.
   - Project page on usefulailab.org.
3. **Later:**
   - Count a prefix from a local manifest file (`--manifest`) instead of the whole bucket.
   - Estimate `gsutil` commands too.
   - Read the user's billing export (BigQuery is metered, so this would be opt-in only) to show free-tier use so far.
4. **BigQuery (done, v0.2):** `bq query` priced from a free dry run (on demand across `us`, `eu`, and major US/Europe/Asia regions), the other `bq` commands sorted into free, ask and unpriced; `data/rates.json` and `internal/rates` hold prices beyond Cloud Storage, with a generator (`go run ./tools/fetchprices -rates`) tested on saved multi-service fixtures. gcost's own cloud calls go through one allow-list (`internal/realbin/allow.go`).
5. **Billed resources & multi-region pricing (done):** every other gcloud command is classed free, priced, ask or unpriced (`internal/estimate/resources.go`, one table), with multi-region rates across 11 major US/Europe/Asia regions (+ Spanner multi-regions), Compute Engine / GKE GPU accelerators (`--accelerator`), instance templates, Memorystore for Redis, Cloud Spanner, and `buckets relocate` / structured `batch-operations` warnings; created resources are recorded as running in the ledger and counted by the hour until a successful delete (`internal/ledger/running.go`). Custom VM types, other families/GPUs (N4, L4, A100, H100) and additional regions wait for the owner's live `fetchprices -rates` run.
6. **Kill switch on gcost's rates (done):** the check prices from `data/rates.json`, adds attached persistent disks and Cloud SQL storage, groups VM uptime by machine type through its metadata label, and logs usage it has no rate for as unpriced (never $0, never a trigger). Not covered: GKE's fee, IPs, detached disks, GPUs and the services gcost only asks about (killswitch/README.md).
7. **Maybe:** Pub/Sub, Firestore exports.
