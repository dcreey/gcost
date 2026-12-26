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

- `integration/fakegcloud`, a fake `gcloud` built when the tests start and put alone on `PATH` (also linked as `gsutil` and `bq`). It answers bucket and object describes, `config list` and `bq query --dry_run` from per-test files, logs every call, and exits with a scripted code for the person's own commands. For the wrapper tests it can also save stdin, sleep and record the signal that stops it.
- A fake Cloud Monitoring server on 127.0.0.1 (`GCOST_MONITORING_URL`).
- A temporary `GCOST_HOME` and a fixed clock (`GCOST_NOW`).
- A tripwire, so nothing can reach Google: `HTTPS_PROXY`/`HTTP_PROXY` point at a closed local port, `CLOUDSDK_CONFIG` is an empty folder, and `GCOST_GCLOUD`/`GCOST_BQ` name the fakes. No BigQuery emulator answers dry runs, so the fake is the only stand-in.

They cover:

- every op gcost prices, with totals worked out by hand from `data/prices.json`: uploads in every storage class and location type; downloads, bucket-to-bucket copies, rsync with and without `-d`, mv, rm with early delete in Nearline, Coldline and Archive, ls, du, cat with egress to the internet and APAC, class changes, compose, and a trivial `buckets create`
- many 10¢ commands adding up past a $1 budget, in the wrapper and the hook
- billed resources (`integration/resources_test.go`): reads pass silently, an unknown command runs with a note, a Cloud SQL create is priced ($13.42 for 24 hours of HA db-custom-4-16384), asks above `GCOST_MAX`, is listed as running by `gcost spend`, holds the budget so a second one asks, and its delete says what it saves and ends it; a VM asks for want of VM rates; gcost makes no lookup at all. Cloud Build (`integration/builds_test.go`): the owner's `--pack` build runs under the default limits and is recorded at $0.36, a failed build still counts, `e2-highcpu-32` ($3.74) is stopped by `GCOST_MAX`, the budget stops it, and a `cloudbuild.yaml` build, `triggers run`, `retry`, `approve` and `run deploy --source` ask, through the wrapper, the hook and MCP. Unit tests cover the ledger's running windows (a week-long VM, failed deletes, half a pair deleted)
- BigQuery (`integration/bq_test.go`) through the wrapper, the hook (with the wrapper and without) and MCP: free commands pass with no lookup, a query makes exactly one dry run and counts, a 2 TB query asks and an approval runs it once, stdin, `load`, `shell` and reservations ask, a failed dry run and an answer that wasn't a dry run ask, and every call gcost made was its allowed dry run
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
- inputs gcost can't see (`integration/unknown_test.go`): the live `$B` upload after a `cd`, `$(...)`, backticks, missing paths, stdin, a `cd` gcost can't follow, prefix copies gated on the worst case, MCP elicitation and the wrapper's ask
- the PATH wrapper (`integration/wrapper_test.go`), through real `/bin/sh` lines with the two wrapper scripts first on `PATH`, made by running the README's snippet (and checked to match the script the README shows, so the docs can't drift), and the fake gcloud (also linked as `gsutil`) behind them:
  - files made earlier in the same line, and a folder that holds 3 files and then grows
  - variables, `$(...)` and `cd`
  - a `gcost estimate` hold for 3 files not covering the upload once the folder holds 500, and gcloud's own flags (`--location`, `--json`, `--yes`, `--quiet`) reaching it unchanged
  - a loop the budget stops part way (3 runs, then exit 6, gcloud never started)
  - a script file calling gcloud and `gsutil -m cp -R`
  - over budget with no terminal: gcloud never starts; the request is approved at a pseudo-terminal (`script`); the command runs once and a second run is refused; an approval lapsing when the folder grows; stdin reaching gcloud after approval
  - an agent trying to approve itself: no terminal, `CLAUDECODE` set (also on a pseudo-terminal), `--yes`, `GCOST_*` variables and `gcost estimate`; the hook asking about `gcost approve`
  - the local counting limit (`GCOST_MAX_LOCAL_FILES`) never passing at the partial count
  - estimate first, then over `GCOST_MAX`, then approved: the approved hold is used once and the estimate's hold released (counted once); a flag gcost doesn't know before a plain word asks; the wrapper's own prompt refusing a yes on a pseudo-terminal in an agent's shell
  - the session mark written only when `gcloud` and `gsutil` really are the scripts (not with the folder behind another gcloud, or a `gcloud` function)
  - exit codes; Ctrl-C and SIGTERM to the process group (gcloud stops, the hold is settled failed with 130 or 143), SIGTERM to the script alone (gcloud finishes and is recorded), SIGKILL (the open hold keeps counting an hour later); a signal reaching a passed-through command directly; the prompt at a terminal
  - two uploads at once; gcost missing (exit 127, gcloud never starts, storage or not); `gcost before` failing (nothing runs); `gcost after` failing (gcloud's exit code stands)
  - `gcost before` printing only the hold id, nothing for other commands, never reading stdin; the hook asking about `gcost after` by hand
  - pass-through: output, stdin, exit code, nothing recorded, and the time added per call
  - no recursion: lookups go to the real gcloud and aren't recorded; with no real gcloud on `PATH`, or `GCOST_GCLOUD` naming a script, no lookup goes through the wrapper
  - the SessionStart hook's PATH line, the hook leaving wrapped calls alone (counted once), the bypasses it asks about, and the hook pricing as before before Claude's shell has run the env file, when the scripts were never made, or after they're deleted

Large file counts use `--local-files`/`--local-bytes` or small sparse files, never real data. They run in the `Unit tests` job (`go test ./...`), which takes a few seconds in all, well under the 5-minute limit. They're skipped on Windows.

## End-to-end tests (block every release)

The `End-to-end tests` workflow, which the release workflow runs first, is the mocked suite in `integration/`: the built binary through every user workflow against a fake gcloud and a local fake Cloud Monitoring. It needs no cloud account and costs nothing. This is the lab's exception to rule 26 for a standalone tool: its end-to-end tests may mock the cloud.

## Emulator tests (block every release)

`emulator/` (build tag `emulator`) runs the **real gcloud** (588.0.0, the version `data/ops.yaml` was checked against) against [fake-gcs-server](https://github.com/fsouza/fake-gcs-server), through gcost's own entry points: `gcost estimate --json --no-hold` for the prediction, then `gcost --yes` to run it. A counting reverse proxy in the test sits between gcloud and the emulator and records every request's method, path and status, mapped to the JSON API method gcost's bill names (objects.insert, objects.get, objects.list, objects.rewrite, objects.delete, objects.move, ...). Only requests that succeed count, as in billing. The wrapper makes the same lookups as the estimate, so those are subtracted, leaving the command's own requests.

```sh
docker run -d -p 127.0.0.1:4443:4443 fsouza/fake-gcs-server -scheme http -port 4443 -backend memory
GCOST_EMULATOR_URL=http://127.0.0.1:4443 go test -tags emulator -count=1 -v ./emulator
```

Without `GCOST_EMULATOR_URL` the package skips. The `End-to-end tests` workflow runs it in its own job (10-minute cap), with the image pinned by digest and gcloud by version.

**Nothing reaches Google.** gcloud runs from a temporary `CLOUDSDK_CONFIG` with `auth/disable_credentials`, `api_endpoint_overrides/storage` pointing at the proxy, and update checks, usage reporting and the GCE metadata check off (as environment variables too, so they hold from gcloud's first call). Every proxy variable points at a tripwire server in the test: any request for anywhere but 127.0.0.1 is refused and fails the run. Before anything runs, a guard reads the override and the credentials setting back from gcloud and stops if either isn't in effect. (The tripwire caught gcloud's first-run update check to dl.google.com while this was being written.)

**What's compared.** For each command, every op: gcloud must send at least what gcost expected, and at most that plus a documented extra. Where gcost can't count the objects (a prefix), anything up to the bill's worst case is right. Only listings ever get an extra, each with its reason in the test.

**Where the numbers come from.** The table below was measured with gcloud 588.0.0 against a small GCS fake written while building this suite (not committed), because Docker isn't available on the machine it was written on. fake-gcs-server itself first runs in CI. Its source at 1.56.1 has `maxResults`/`pageToken` paging (gcloud asks for 1,000), keeps custom metadata on multipart uploads, gives `mediaLink`, and answers `storageLayout`. It has no `objects.move` route and no managed folders, so the rename and `rm -r` cases skip if gcloud's request fails or the object didn't move. Update this table from the first CI run.

| Command | gcost expected (worst) = gcloud sent | Documented extra |
| --- | --- | --- |
| cp one file up | insert 1 | — |
| cp three named files into `gs://b/three/` | insert 3, list 1 (the destination-folder check, priced) | — |
| cp -r a 25-file folder up | insert 25 | — |
| cp a named object down; cat it | get 2 (the metadata read, then the media read) | — |
| cp -r a 25-object bucket down | list 1, get 25 | — |
| cp -r a prefix down (2 of 3 objects) | list 2 (1 + the prefix expansion), get 0 (worst 4): sent 2 | — |
| cp -r bucket to bucket (25) | list 2 (gcloud lists the source twice, priced), rewrite 25 | — |
| cp -r a prefix bucket to bucket (25 of 26) | list 3, rewrite 0 (worst 29): sent list 6, rewrite 25 | up to 3 listings |
| rsync into an empty bucket (25) | insert 25, list 1: sent list 2 | 1 listing (the folder check) |
| rsync again, one new file, a deletion | not yet run: the test fake didn't keep file times | — |
| ls one level, ls -r, du of 1,200 flat objects | list 1 (worst 2), 2, 2: sent 2, 2, 2 | — |
| rm a named object | get 1, delete 1 | — |
| rm every object (25) | list 1, delete 25 | — |
| rm -r a prefix (2 of 3) | list 2, delete 0 (worst 3): sent list 4, delete 2 | up to 2 listings (versions) |
| mv to another bucket; mv within a bucket | get 3, list 4 (gcloud's name checks, priced), rewrite 1, delete 1 | within a bucket gcloud uses objects.move (one Class A, the same cost as rewrite + delete) |

`buckets.getStorageLayout` (gcloud's zonal-bucket check, cached per process, so 1 to 11 per command here) and managed-folder listings are logged as overhead, not compared. Whether Cloud Storage bills getStorageLayout is for the Cloud check to show.

**Skipped, kept in the fake-gcloud suite:** parallel composite uploads (turned off here), storage classes, retrieval and early delete (the emulator ignores classes), soft delete (not in the emulator), sliced downloads (they need objects above 10 MiB).

**What it found, now priced:** gcloud reads a named object's metadata before downloading, reading, copying or deleting it (rule `named-objects`); a listing is at least one page, even of a prefix gcost can't count; gcloud expands a prefix with one more listing, lists the source twice for a cloud-to-cloud copy, checks a folder destination for several sources, and checks names before a move (rule `gcloud-checks`).

**Cache off.** The emulator, integration and end-to-end harnesses set `GCOST_CACHE_TTL=0`, so every run makes its real lookups (the emulator subtracts the estimate's lookups from the wrapper's). The cache's own tests turn it on.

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
