# Testing

## Unit tests (every push and pull request)

`go test ./...` takes a few seconds, integration tests included. It uses fixtures and fakes only: `testdata/` has a fixed subset of prices, bucket and Monitoring responses, and Terraform. There's no network, no gcloud and no cloud project. The CI job `Unit tests` runs them with `go vet` and `gofmt` in under 5 minutes, and it's a required check (lab rule 25).

There's a test for every fallback path in `internal/estimate/estimate_test.go`:

- bucket settings denied (a class range at low confidence)
- flags filling the gap
- Terraform
- no gcloud
- Monitoring denied
- stale metrics and prices
- unknown flags

`internal/facts/facts_test.go` turns fake gcloud failures into the right kind: permission denied with the exact permission, not signed in, gcloud missing, the Monitoring API turned off, and no data.

## Integration tests (every push and pull request)

`integration/` runs the built `gcost` binary through its own entry points: the wrapper, `gcost hook` and `gcost hook --post` with Claude Code's hook JSON, `gcost mcp` over stdio, `gcost spend` and `--json`. They use:

- `integration/fakegcloud`, a fake `gcloud` built when the tests start and put alone on `PATH`. It answers bucket and object describes and `config list` from per-test files, logs every call, and exits with a scripted code for the person's own commands.
- A fake Cloud Monitoring server on 127.0.0.1 (`GCOST_MONITORING_URL`).
- A temporary `GCOST_HOME` and a fixed clock (`GCOST_NOW`).

They cover:

- every op gcost prices, with totals worked out by hand from `data/prices.json`: uploads in every storage class and location type; downloads, bucket-to-bucket copies, rsync with and without `-d`, mv, rm with early delete in Nearline, Coldline and Archive, ls, du, cat with egress to the internet and APAC, class changes, compose, and a trivial `buckets create`
- many 10¢ commands adding up past a $1 budget, in the wrapper and the hook
- holds: a hold counts at once; `gcost estimate`, `gcost confirmed` and `gcost cancel`; a denied command's hold (pre hook, no post) expiring after 15 minutes; 3 unconfirmed holds making the hook ask; failed runs counting; pure estimates (`--no-hold`) never counting; old `pending` records migrating
- parallel `gcost estimate` processes near the limit: only as many holds as fit
- windows rolling over and session limits
- parallel processes writing the ledger
- going over the budget: the hook asks (or denies with `GCOST_OVER_BUDGET=deny`), the wrapper refuses without a terminal even with `--yes`, and a hold the person approved through MCP elicitation is adopted once by the hook and the wrapper (counted once), and lapses; MCP estimate, `gcost_confirm` and `gcost_cancel`
- the 2¢ case: two 1¢ holds confirmed, the third refused (and the hook asks)
- the burst rule and loops, including gsutil
- `gcost_spend_status` matching `gcost spend --json`
- limited permissions
- the README's $34 backup, refused under a $5 budget

Large file counts use `--local-files`/`--local-bytes` or small sparse files, never real data. They run in the `Unit tests` job (`go test ./...`), which takes a few seconds in all, well under the 5-minute limit. They're skipped on Windows.

## End-to-end tests (block every release)

The `End-to-end tests` workflow, which the release workflow runs first, is the mocked suite in `integration/`: the built binary through every user workflow against a fake gcloud and a local fake Cloud Monitoring. It needs no cloud account and costs nothing. This is the lab's exception to rule 26 for a standalone tool: its end-to-end tests may mock the cloud.

## Cloud check (optional, by hand, with the owner's approval)

`e2e/e2e_test.go` (build tag `e2e`) runs real gcloud on a real bucket. Each test is one thing a person does, and checks gcost's predicted operation counts against what Cloud Storage counted itself: Cloud Monitoring's `storage.googleapis.com/api/request_count`, by method.

1. Back up a folder of 20 small photos, and compare predicted writes with Google's count. Then estimate a one-level `ls` (1 page) and delete the photos.
2. Restore 5 photos and compare reads.
3. A no-permission account still gets an estimate, with low confidence and `storage.buckets.get` named as missing.
4. A read-only account (bucket settings only) gets `monitoring.timeSeries.list` named as missing.

### What a run costs

All of these are in a Standard bucket in us-central1, at prices of 2026-12-24.

| Item | Count | Cost |
| --- | --- | --- |
| Writes (Class A, $0.005 per 1,000) | about 30 | $0.00015 |
| Listing and bucket gets | about 10 | under $0.0001 |
| Reads (Class B, $0.0004 per 1,000) | about 10 | under $0.00001 |
| Storage (a few KB for minutes, plus 7 days of soft delete) | | under $0.00001 |
| Cloud Monitoring reads (free up to 1 million time series a month) | a few dozen series | $0 |
| **Total per run** | | **under $0.001**, usually covered by the free tier |

### Setting it up (the owner, once)

Creating a project, bucket or service account is the owner's decision. Nothing here has been created.

1. Pick or create a project with billing, a budget alert at a few dollars (lab rule 33), and the Cloud Monitoring API on.
2. Create a bucket for these tests only: `gcloud storage buckets create gs://<name> --location=us-central1 --default-storage-class=STANDARD --soft-delete-duration=0` (soft delete off keeps deleted test files from being billed).
3. Create these service accounts:
   - `gcost-e2e`, with `roles/storage.objectAdmin` and `roles/storage.legacyBucketReader` on that bucket, and `roles/monitoring.viewer` on the project.
   - Optionally, `gcost-noperm`, with no roles.
   - Optionally, `gcost-readonly`, with only `roles/storage.legacyBucketReader`.
   - Let `gcost-e2e` impersonate the other two (`roles/iam.serviceAccountTokenCreator` on each).
4. Set up workload identity federation for GitHub Actions: a pool and an OIDC provider for `token.actions.githubusercontent.com`, restricted to `assertion.repository == "dcreey/gcost"`. Allow it to impersonate `gcost-e2e`.
5. In the repo's settings, create the environment `cloud-e2e` with the owner as required reviewer. Then set these repository variables (they aren't secrets):
   - `GCOST_WIF_PROVIDER` (`projects/<number>/locations/global/workloadIdentityPools/<pool>/providers/<provider>`)
   - `GCOST_E2E_SA`
   - `GCOST_E2E_BUCKET`
   - `GCOST_E2E_PROJECT`
   - `GCOST_E2E_NOPERM_SA`
   - `GCOST_E2E_READONLY_SA`

### Running them

- **From GitHub:** run "End-to-end tests" from the Actions tab (it waits for the owner's approval), or push a `v*` tag, which runs them before the release.
- **Locally**, signed in as an account with the roles above:

  ```sh
  GCOST_E2E_BUCKET=<name> GCOST_E2E_PROJECT=<project> go test -tags e2e -count=1 -v -timeout 30m ./e2e
  ```

  Without the variables, the tests skip and spend nothing.

The first run logs the exact method names in `request_count`. If Google names a method differently from what the tests look for (`WriteObject`, `ReadObject`), fix the test, not the numbers.
