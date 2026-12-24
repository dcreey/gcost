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
gcost estimate rsync -r ./site gs://my-bucket  # estimate only, never runs
gcost --max-cost 1 rm -r gs://my-bucket/old    # run only if it costs $1 or less (exit 4 if not)
gcost estimate --json du gs://my-bucket        # a bill for programs and agents
gcost update                                   # fetch the latest prices
```

You can write `gcost gcloud storage cp ...`, `gcost storage cp ...` or `gcost cp ...`. Without a terminal to ask in, gcost won't run anything unless you pass `--yes` or `--max-cost` (or set `GCOST_MAX`).

When gcost can't read something, tell it: `--class ARCHIVE`, `--location us-central1`, `--objects 685682`, `--bytes 60GB`. Pass `--egress gcp` if the machine runs in Google Cloud next to the bucket. Pass `--offline` to make no lookups at all.

**What it estimates.** `cp`, `mv`, `rsync`, `ls`, `du`, `rm`, `cat`, `objects update` (including class changes), `objects list`, `objects compose`, `buckets update` and `restore`.

**What it runs with a note.** Small commands such as `buckets describe`, IAM changes and `sign-url`, which cost well under a cent.

**What it doesn't estimate.** Anything else, such as `buckets relocate`. It says "not estimated" and asks.

### For AI agents

- **MCP:** add `gcost mcp` as a stdio server. It has one tool, `estimate_gcloud_storage_cost`, which never runs anything.
- **Claude Code:** add the hook in [`integrations/claude-code-settings.json`](integrations/claude-code-settings.json). Before any `gcloud storage` command estimated above $1 (set `GCOST_MAX`), Claude Code asks you first. Cheaper commands run as usual.
- **Any agent:** paste [`integrations/agent-instructions.md`](integrations/agent-instructions.md) into its instructions.
- `--json` gives `confidence`, `min`, `expected`, `max`, every line with its SKU and source, `assumptions`, `unknowns` and `missingPermissions`.

For price questions about other services or clouds, try [OpenCloudCosts](https://pypi.org/project/opencloudcosts/), a multi-cloud pricing MCP server.

## Works with limited permissions

gcost never stops you because it couldn't look something up, and it never lists your bucket to find out. Listing is billed. For each thing it can't read, it falls back, says what it assumed, and lowers its confidence:

- **Bucket settings.** It first tries reading them, which needs `storage.buckets.get`. If it can't, it uses your `--class`/`--location`, then the bucket in your Terraform files. Failing that, it shows a range across storage classes, for example "this could cost $3.43 (Standard) to $35.10 (Archive)".
- **How many objects a bucket holds.** This comes from Cloud Monitoring and needs `monitoring.timeSeries.list`. Without it, gcost uses `--objects`/`--bytes` or your local files. Failing that, it gives a range up to a stated ceiling, and tells you what listing would cost to find out.
- **Prices.** If prices are more than 45 days old, every bill says so.
- **gcloud.** Without gcloud, or without a login, gcost estimates from the command and your files alone.
- **Unknown flags** are listed as "not estimated", and the rest is priced.

Every bill says **high**, **medium** or **low** confidence. When the worst case is far above the expected total (more than 5×, or more than $1 above it and more than 1.5×), gcost warns loudly. With low confidence, `--max-cost` checks the worst case.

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

Nothing to use or to run. It runs on your machine. Its own lookups (one bucket read and some Cloud Monitoring reads, free up to 1 million a month) are shown on every bill, and `--offline` skips them. The end-to-end tests cost under $0.001 a run. See [`docs/costs.md`](docs/costs.md).

## Licence

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE), which credits the projects gcost cross-checks with and learned from.

Part of the [Useful AI Lab](https://usefulailab.org): free, useful tools with no running cost, no tracking and open source code.
