# What gcost costs to run

| Item | Cost |
| --- | --- |
| Using gcost | $0. It runs on your machine. Its own lookups are one `buckets.get` per bucket (Class B: $0.0004 per 1,000 for Standard, $0.05 per 1,000 for Archive) and Cloud Monitoring reads (free up to 1 million time series a month). They're shown on every bill. `--offline` makes none. |
| Weekly price refresh | $0. GitHub Actions (free for public repos), and the Cloud Billing Catalog API, which is free to call. |
| Monthly doc check | $0. GitHub Actions, and fetching public pages. |
| End-to-end tests | Under $0.001 a run, usually inside the free tier (`docs/testing.md`). They run only with the owner's approval, before releases. |
| **Budget** | **$0 a month.** If a test project exists, it has a budget alert at $2 (lab rule 33). |

## Lookups, cache and speed

gcost makes a small, fixed number of lookups per estimate, however many files or objects the command touches. It never lists a bucket.

- **The calls:** gcloud's settings are read from its own files (gcost doesn't start gcloud for them); at most 2 bucket reads (`buckets.get`, a Class B operation, $0.0000004 each in Standard); at most 2 reads of named objects (the same price; others are assumed the average size); one access token and 2 Cloud Monitoring queries per bucket counted (free up to 1 million a month). Each one is shown on the bill, and `--offline` skips them all.
- **The cache:** answers are kept for a day under `$GCOST_HOME/cache/` (`GCOST_CACHE_TTL` or `--cache-ttl`, `0` to turn it off). A repeat estimate makes no calls at all, and the bill says "from cache, 3h old". Use `--refresh` to look again, or `gcost cache clear`. A "permission denied" answer is kept for an hour at most. Access tokens are never written.
- **Bounds:** for a Bash line with no storage command, the Claude Code hook returns in microseconds without opening anything. The ledger is read back only 32 days, so a big one doesn't slow each command. Walking local files stops at 1 million entries or 2 seconds; past that the bill gives a lower bound at low confidence, and the count past it is unknown, so the command asks first. Pass `--local-files`/`--local-bytes` for a huge tree.
- **Speed** (an M-series Mac, SSD): an estimate with no lookups to make takes about 5 ms, and the hook about 3 ms for an ordinary command. Sizing local files reads 4 folders at a time: 10,000 files in about 10 ms, 100,000 in about 80 ms. Past 4 the disk, not gcost, is the limit.
