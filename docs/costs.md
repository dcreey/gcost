# What gcost costs to run

| Item | Cost |
| --- | --- |
| Using gcost | $0. It runs on your machine. Its own lookups are one `buckets.get` per bucket (Class B: $0.0004 per 1,000 for Standard, $0.05 per 1,000 for Archive) and Cloud Monitoring reads (free up to 1 million time series a month). They're shown on every bill. `--offline` makes none. |
| Weekly price refresh | $0. GitHub Actions (free for public repos), and the Cloud Billing Catalog API, which is free to call. |
| Monthly doc check | $0. GitHub Actions, and fetching public pages. |
| End-to-end tests | Under $0.001 a run, usually inside the free tier (`docs/testing.md`). They run only with the owner's approval, before releases. |
| **Budget** | **$0 a month.** If a test project exists, it has a budget alert at $2 (lab rule 33). |
