# How accurate gcost is

[Back to the README](../README.md)

gcost estimates; your Google Cloud bill is what counts. Every estimate shows an expected cost, a worst case and how sure gcost is.

## Where the numbers come from

- **Prices** are Google's own list prices, in US dollars. BigQuery, machine and database prices come from its pricing pages, each with its source and date. Cloud Storage prices are every SKU from its Cloud Billing Catalog API. The storage ones are refreshed weekly and cross-checked with [google-cloud-pricing-cost-calculator](https://github.com/Cyclenerd/google-cloud-pricing-cost-calculator).
- **Storage rules** are in [`data/ops.yaml`](../data/ops.yaml). They map each storage command to Google's billed operations (Class A, Class B, free), and each rule cites the Google page it comes from and the date it was checked. They cover:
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

## When gcost can't look something up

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

## How it stays up to date

- **Weekly:** a GitHub workflow fetches storage prices from Google (free) and opens a pull request when any changed.
- **Monthly:** another workflow checks whether the Google pages behind each rule have changed, and opens an issue if so.
- **Your copy:** `gcost update` fetches the newest prices yourself.

Details: [`updating.md`](updating.md). Design and plans: [`plan.md`](plan.md). Tests: [`testing.md`](testing.md).
