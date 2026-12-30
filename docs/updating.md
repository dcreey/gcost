# Keeping gcost up to date

## Prices (weekly, automatic)

`.github/workflows/prices.yml` runs every Monday. It:

1. Fetches Cloud Storage prices from the Cloud Billing Catalog API, which is free to call.
2. Cross-checks the prices with google-cloud-pricing-cost-calculator's daily file.
3. Runs the unit tests.
4. Opens a pull request if any price changed.

Merging the pull request and tagging a release ships the new prices. People can also run `gcost update` to fetch prices themselves. It uses their gcloud login, which is free, or this repo's published `data/prices.json` if they aren't signed in.

The workflow signs in with workload identity federation, so no key is stored. The owner sets this up once:

1. A service account, for example `gcost-prices`, with no roles. The Catalog API needs only a signed-in caller.
2. The Cloud Billing API (`cloudbilling.googleapis.com`) turned on in that account's project.
3. The workload identity pool and provider from `docs/testing.md`, allowed to impersonate `gcost-prices`.
4. These repository variables: `GCOST_WIF_PROVIDER` and `GCOST_PRICES_SA`.

Until then the workflow skips itself. To refresh by hand: `go run ./tools/fetchprices && go test ./...`, then commit `data/prices.json`.

## Rules (monthly check, a person decides)

`.github/workflows/docs.yml` hashes the main text of every page `data/ops.yaml` cites and opens an issue when one changes. Then:

1. Re-read the page.
2. Fix any rule it changes.
3. Update that rule's `checked` date.
4. Run `go run ./tools/dochash -update` and commit.

A changed page doesn't always mean a changed rule. Google's pages change for other reasons, and gcost hashes only their main text to cut down on false alarms.

## gcloud's behaviour

The `gcloud` block in `ops.yaml` comes from the gcloud SDK's source (version 588.0.0). It covers the resumable threshold, parallel composite uploads, sliced downloads and retries. When a new SDK changes `lib/googlecloudsdk/core/properties.py` or `command_lib/storage/`, re-read those defaults. gcost also follows each user's own `gcloud config` overrides.

## Releasing

`scripts/release.sh v1.2.3` checks that main is clean and matches GitHub, that the version is newer than the last tag, and that formatting, vet, the tests and the builds pass, and (with `gh` or `GH_TOKEN`) that CI passed on the commit. It then shows the release notes (the plain-words summary in the file named by `RELEASE_NOTES`, if given, then the commits since the last tag) and, once you say yes, pushes an annotated tag. The tag starts the Release workflow, which runs the unit and end-to-end tests (lab rule 26), builds the binaries and publishes the GitHub release with the tag's message as its notes. Only an admin can create the tag (the Releases ruleset).
