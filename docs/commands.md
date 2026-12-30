# What gcost can price

[Back to the README](../README.md)

The short version:

| | Examples |
| --- | --- |
| **Priced** | storage copies, syncs, listings and deletes; BigQuery queries; creating machines, disks, addresses, clusters and SQL databases; Cloud Build image builds |
| **Free, so gcost stays quiet** | listing or describing most things, settings, sign-in, permissions, stopping and deleting machines |
| **Asks you first** | anything that creates or changes something gcost has no price for |
| **Runs, with a note** | commands gcost doesn't recognise and that don't look like they create anything |

gcost never guesses a price it doesn't have.

## A full bill

This is the storage backup from the README, in full:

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

## Using it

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

These examples use Cloud Storage; `gcost estimate` takes [`bq`](#bigquery) and [other `gcloud` commands](#machines-databases-builds-and-other-gcloud-commands) the same way, and those run through the [PATH wrapper](wrapper.md). For storage you can write `gcost gcloud storage cp ...`, `gcost storage cp ...` or `gcost cp ...`. Without a terminal to ask in, gcost won't run anything unless you pass `--yes` or `--max-cost` (or set `GCOST_MAX`). The [PATH wrapper](wrapper.md) is different: called as plain `gcloud`, it runs what fits under `GCOST_MAX` and the budget without asking, and needs you only for the rest.

When gcost can't read something, tell it: `--class ARCHIVE`, `--location us-central1`, `--objects 685682`, `--bytes 60GB`. Pass `--egress gcp` if the machine runs in Google Cloud next to the bucket. Pass `--offline` to make no lookups at all.

**Storage commands it estimates.** `cp`, `mv`, `rsync`, `ls`, `du`, `rm`, `cat`, `objects update` (including class changes), `objects list`, `objects compose`, `buckets update`, `buckets relocate` ($0.04/GiB relocation fee, 1 Class A op per object moved, inter-region transfer, destination replication, plus dual-location storage and Storage Intelligence warnings) and `restore`.

**Storage commands it runs with a note.** Small ones such as `buckets describe`, IAM changes, `sign-url` and read-only `batch-operations` (`jobs list`/`describe`/`cancel`/`delete`), which cost well under a cent.

**Storage commands it doesn't estimate.** Anything else, such as `batch-operations jobs create` (which prints structured warnings covering Storage Intelligence, Class A listing pages even on `--dry-run`, and per-object Class A + Class B or early-delete caveats) and `diagnose`. It says "not estimated" and asks.

## BigQuery

gcost prices `bq` commands too: through the wrapper (a `bq` script beside the others), the Claude Code hook, `gcost estimate bq ...` and the MCP tool.

- **`bq query`:** gcost runs `bq query --dry_run` on the same query, project and location (free: "you are not charged for performing a dry run", [Google](https://docs.cloud.google.com/bigquery/docs/running-queries)) and prices the bytes it would read at the location's on-demand rate (for example $6.25 per TiB in `us` and `eu`, $7.50 in `europe-west1` and `asia-northeast1`), with BigQuery's 10 MB minimum per table. The dry run is cached like gcost's other lookups (`GCOST_CACHE_TTL`, a day by default), so if a table grows within that time the estimate for the same query can be too low; `GCOST_CACHE_TTL=0` always asks again. An approval covers that exact query text, project and location, once.
  - It doesn't subtract the 1 TiB a month free tier (gcost can't see how much of it is used). On reservations or editions you pay for slots instead, so the price is an upper bound. `LIMIT` doesn't lower it.
  - **Unknown, so it asks:** a query on stdin (gcost won't take stdin from bq), `$` or a backtick in the query when the hook or MCP sees it before the shell runs (the wrapper sees the final text), an unknown flag or a `--flagfile` that sets flags, a statement type the per-TiB rate doesn't settle (scripts, `CALL`, `EXPORT DATA`, models), a dry run that gives only a lower bound, a failed dry run, a dry run that says 0 bytes over tables (row-level security, some external tables), a location gcost has no price for, and a `--schedule`d query. With `--maximum_bytes_billed`, that's the worst case; add it to cap any query.
  - gcost adds `--dry_run` to its own command; it never edits yours. If bq's answer doesn't say it was a dry run, gcost doesn't trust it.
- **Free, passed silently:** `ls`, `show`, `head`, `rm`, `wait`, `cancel`, IAM commands, a plain `mk` (dataset, table or view), and your own `query --dry_run`.
- **Asks (it can't price them):** `load`, `cp`, `partition` (new data is stored monthly), `extract` (writes to Cloud Storage), `insert` (streaming), `update`, `shell`, `truncate`, and `mk` of a reservation, commitment, transfer, connection or materialized view.
- **Anything else** runs with a one-line note that its cost is unknown, and isn't counted.

Prices come from `data/rates.json`, which cites its source and date for every price. A price gcost doesn't have isn't guessed: the command asks.

## Machines, databases, builds and other gcloud commands

Every other `gcloud` command goes through gcost too (wrapper, hook, `gcost estimate`, MCP). gcost reads only the command's flags and gcloud's configured project, zone and region; it never looks a resource up.

- **Free, passed silently:** reads (`list`, `describe`, `get-*`, `logging read`, `ssh`), `config`, `auth`, IAM, `projects`, `services`, and stops and deletes.
- **Priced**, as "$X/hour, about $Y/month while it runs":
  - `compute instances create` (machine type incl. custom types, GPU accelerators via `--accelerator=type=...,count=...`, boot disk, local SSD, external IP, several names or `--count`; Spot at the on-demand rate) and `compute instance-templates create` (free to create, displays per-VM hourly/monthly rate when a region is known)
  - `compute disks create`, `compute addresses create`
  - `container clusters create` and `node-pools create` (the $0.10/hour cluster fee plus the nodes and attached GPUs; `--num-nodes` is per zone, so a regional cluster counts 3 zones; autoscaling's `--max-nodes` is the worst case)
  - `sql instances create` with a `db-custom-CPUS-MiB` tier or `--cpu`/`--memory` (zonal or high availability, SSD or HDD storage)
  - `redis instances create` (Memorystore for Redis: `basic` or `standard` tier, M1–M5 capacity tier from `--size` in GiB, by region; read replicas ask)
  - `spanner instances create` (Cloud Spanner: regional or multi-region `--config`, `--nodes` or `--processing-units`, autoscaling bounds, `standard`/`enterprise`/`enterprise-plus` editions, and free trial instances)
- **Priced once, as a build:** `builds submit` (and its alpha and beta) with `--tag` (a Dockerfile) or `--pack` (buildpacks), which only make an image. A build's length can't be known beforehand, so gcost counts its whole timeout on its machine as both the expected and the worst case, as if the free minutes were used up. The timeout is `--timeout` (a bare number is seconds; `10m`, `2h15m5s` and `PT1H` work too), else gcloud's `builds/timeout` setting, else Cloud Build's default of 60 minutes. The machine is `--machine-type`, else `e2-standard-2`. Disk beyond the free 100 GB (`--disk-size`) is priced for the same time. With the defaults that's 60 minutes × $0.006 = $0.36, so it runs under the default `GCOST_MAX` of $1. Every billing account gets 2,500 free build-minutes a month on `e2-standard-2` in the default pool, so the real charge may be $0; gcost doesn't assume any are left. Not priced: the uploaded source, the image in Artifact Registry and the logs, which are billed as storage. A build's hold lasts its timeout plus `GCOST_HOLD_TTL`, so it counts until the build can have ended, and an approval covers that build only: the same machine, timeout and disk, and for a config build the same file with the same contents.
- **Asks:** anything it can't price that creates, starts, resizes, deploys or updates something: a GPU or machine type in a region it has no price for, L4, A100 and H100 GPUs (Google sells them only built into G2, A2 and A3 machine types, which gcost doesn't price, so `--accelerator` with them asks, as does a G2, A2 or A3 machine type), a T4, P4, P100 or V100 on anything but an N1 machine type (Google attaches them only to N1), `instances start`/`set-machine-type`, managed instance groups, cluster and node-pool resizes, Autopilot (the fee is shown, the pods aren't), `sql instances patch`, Redis read replicas, `run deploy` (from source it also runs a build; the service isn't priced), `functions deploy`, a `builds submit` from a build config (`--config`, or `cloudbuild.yaml` in the current directory when there's no `--tag` or `--pack`: its steps can deploy or create anything, so gcost shows the minutes, using the config's timeout and machine type, and still asks; a remote config, a substitution in those fields, YAML it can't read or a private pool ask without a price), `builds submit --worker-pool`, a machine type it has no rate for, `builds triggers run`, `builds retry`, `builds approve`, Filestore, AlloyDB, Bigtable, Dataproc, Vertex AI endpoints, and a command with no zone or region given or configured. Also an unknown flag followed by a word, or `--flags-file`.
- **Anything else** runs with a one-line note that its cost is unknown.

**Prices.** `data/rates.json` holds 2,867 on-demand list prices from Google's Cloud Billing Catalog API, across 47 Google Cloud regions, plus the `us`/`eu` BigQuery multi-regions and the Spanner multi-region configurations `nam3`, `nam6`, `eur3`, `eur5`, `asia1` and `nam-eur-asia1`. Not every service has a price in every region: VMs are priced in 43 regions, T4 GPUs in 39, Cloud SQL, Memorystore for Redis and Spanner in 47. It covers VM vCPU and memory for E2, N1, N2, N2D, N4, T2D, C3, C3D and C4, custom E2, N1, N2 and N2D types, and the shared-core types; GPUs attached to N1 VMs (T4, P4, P100, V100); persistent disks and local SSD; Cloud SQL (Enterprise); Memorystore for Redis (Basic and Standard, M1–M5); Cloud Spanner (Standard, Enterprise, Enterprise Plus); BigQuery on-demand analysis and logical storage; IP addresses; the GKE fee; Cloud Run; and Cloud Build's default pool. Each row cites its source and the date it was read (the kill switch uses the same table). A region, machine family or GPU with no row asks; it's never priced as another one or as $0. The table is rebuilt with `go run ./tools/fetchprices -rates`; `TestDocsMatchRates` fails if these counts stop matching it.

**Running resources and your budget.** A create holds `GCOST_RUNNING_HORIZON` of its cost (default 24h) against the budget. If it's still running after that, gcost keeps counting it by the hour: in each budget window it counts the larger of that hold and its rate over the hours it ran in the window, so a VM left on for a week counts a full day in every daily window and the week in a monthly one. A create that failed counts too (it may exist). Only a delete through gcost that succeeds, naming the same kind, project, location and name, ends it; the delete says how much a day it saves. `gcost spend` lists what's running and what it costs a day. If you deleted something another way (the console), `gcost gone <name>` (the person, in a terminal) stops it counting. Stopping a VM doesn't end the count (its disks and address are still billed), so it over-counts until the delete.

A create gcost can't price, run after you approve it, counts once as `GCOST_UNKNOWN_COST` (default $0.10) and isn't listed as running, so the ledger under-counts it. Watch those yourself.

## For programs and agents

- **MCP:** add `gcost mcp` as a stdio server. Its tool `gcost_estimate` prices any command gcost knows, not only storage. It never runs anything. It places a hold for the command's cost and returns its `hold_id`; the agent runs the command, then calls `gcost_confirm` with the hold id and exit code, or `gcost_cancel` if it doesn't run it (see [Spending limits](budgets.md)). `no_hold: true` gives a pure estimate.
- **MCP spend check:** `gcost_spend_status` shows what's been spent in each budget window, live holds, unconfirmed ones, your limits and what's left. Given an `expected_cost`, it says whether a command or batch of that cost would fit, so an agent can check before planning many commands. It's read-only: it records nothing and approves nothing.
- **Claude Code:** add the hooks in [`integrations/claude-code-settings.json`](../integrations/claude-code-settings.json). Before any command estimated above $1 (set `GCOST_MAX`), Claude Code asks you first, and over your budget it refuses (see [Spending limits](budgets.md)). Cheaper commands run as usual. With the wrapper scripts and the SessionStart hook, each `gcloud` call is also priced at the moment it runs ([the PATH wrapper](wrapper.md)).
- **Any agent:** paste [`integrations/agent-instructions.md`](../integrations/agent-instructions.md) into its instructions.
- `--json` gives `confidence`, `min`, `expected`, `max`, every line with its SKU and source, `assumptions`, `unknowns` and `missingPermissions`.

For price questions about other services or clouds, try [OpenCloudCosts](https://pypi.org/project/opencloudcosts/), a multi-cloud pricing MCP server.
