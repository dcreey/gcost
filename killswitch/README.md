# Billing kill switch

A small Cloud Run service that **unlinks billing** from a Google Cloud project that runs away, so it stops costing money. It follows Google's documented pattern, [Disable billing usage with notifications](https://docs.cloud.google.com/billing/docs/how-to/disable-billing-with-notifications), and adds a usage check every 15 minutes.

**It's a backstop, not a cap.** Google's cost data runs hours behind real spend, sometimes more than a day. Anything spent before the switch fires is still billed, and so is anything spent while billing data catches up. Set the budgets below what you can afford to lose.

How late Google's cost figures are, measured: [How late cloud billing is](../README.md#how-late-cloud-billing-is) in gcost's README. In that test the usage check saw the upload after 6.5 minutes, and the budget messages first moved after 7 h 47 min.

## What it does

Two triggers, one action:

1. **Budgets.**
   - Each listed project gets a monthly budget (default $10).
   - The billing account gets one total budget (default $25).
   - Billing admins get an email at 50% (the lowest of `alert_percents`).
   - Every budget publishes to a Pub/Sub topic, which pushes to the service. When a notification says the cost has reached the budget (`costAmount ≥ budgetAmount`) for the current month, the service unlinks billing:
     - for a project's own budget, that project;
     - for the total budget, every listed project.
2. **The usage check.** Cloud Scheduler calls the service at `/check` every 15 minutes (`check_interval`). It reads Cloud Monitoring usage metrics for each listed project. These lag minutes, not hours. It prices them with gcost's own price data into one number per project, the **month-to-date estimate**, and also adds them up for the total budget. That number is the only thing it acts on:
   - **Alerts:** the first time an estimate crosses one of `alert_percents` (default `[50]`; `ALERT_PERCENTS` on the service), it sends an Error Reporting alert, e.g. `budget alert for project-a: 52% of its $10.00 budget ($5.20 this month: storage requests $5.10, …)`. This happens once a month per project and percentage, and likewise for the total budget.
   - **At 100%:** it switches billing off, the same as the budget handler. For a project's budget it switches off that project; for the total, every listed project. In dry-run it alerts `would switch off …` instead.

   **One query per metric per project.** Each check asks for the month so far, from the start of the month (Pacific time) to now, in hourly points. The points are summed across resources and kept apart only where prices differ, such as machine type. Month to date is the sum of those points.

   **Storage requests are priced by bucket**, at each bucket's own storage class and location type, the way the bill prices them. That's four queries per project:
   - **Class A methods**, grouped by bucket and location. The method lists come from gcost's rules (`data/ops.yaml`), through a map from Monitoring's names (`WriteObject`, `ReadObject`, …) to JSON API methods ([`storage.go`](storage.go)).
   - **Class B methods**, likewise.
   - **Every other method**, not grouped, priced as Class A at the dearest class. A method name missing from the map is over-priced, never under-priced. Deletes are free and aren't read.
   - **Each bucket's classes**, from `storage/v2/total_bytes`, grouped by bucket and class, over the last 2 hours. It's measured daily and repeated every 5 minutes.

   **How a bucket is priced:**
   - **Class and location:** at the dearest class it holds bytes in, at its location type (region, dual-region or multi-region, from the location).
   - **Unknown class:** a bucket with no bytes in the metric yet, such as a new one, is priced at the dearest class and location type.
   - **The cap:** the busiest `max_buckets` buckets in a project (default 25, `MAX_BUCKETS`) are priced this way, and the rest at the dearest class. The cap sorts what the queries returned, so it needs no extra query. It bounds the work and the log detail; it doesn't reduce the series Monitoring bills (Running cost below).
   - **In messages:** the dearest buckets are named, e.g. `wine-labels (ARCHIVE, us-central1): 685,682 Class A = $34.28`.
   - Monitoring bills by time series returned, not by points: "charged by the number of time series that are returned or for one time series, which ever is larger" ([pricing](https://cloud.google.com/monitoring/pricing)). So the whole month costs the same as an hour.
   - Nothing is cached or stored between checks. A stored running total would add writes and state that can go wrong, and would save nothing.
   - A page holds up to 100,000 points and a month is at most 744 hourly points a series, so one page is the norm. The check follows `nextPageToken` anyway, up to 10 pages.

   Each check logs its estimate and the figures behind it, so you can tune false positives before arming.

   **Why the check exists: billing data lags, usage metrics don't.** In December 2026 a project wrote about 85,000 objects an hour to an Archive bucket: 685,682 writes on 23 Dec, $34 on the bill.
   - A day later Monitoring showed every write, but no budget message had arrived.
   - Budgets alone would have let it run for many hours.
   - **The replay.** `incident_test.go` replays it into a project with a $10 budget, on the 15-minute checks (add Monitoring's few minutes of lag). Each alert fires once, on the first check after the estimate crosses it:
     - the 50% alert at 1 hour 13 minutes ($5.17);
     - `would switch off` at 2 hours 28 minutes ($10.48);
     - the total budget's 50% at 2 hours 58 minutes ($12.61).
   - **The estimate now matches the bill.** The bucket is priced at its own class, Regional Archive Class A at $0.05 per 1,000, so 685,682 writes are $34.28, as billed. Before bucket pricing, the check used the dearest Class A price ($0.10 per 1,000, multi-region Archive) for every write and estimated $68.57.

**The action: unlink billing.** The service calls `PUT https://cloudbilling.googleapis.com/v1/projects/{id}/billingInfo` with `{"billingAccountName": ""}`, using its service account's token from the metadata server.
- It skips a project that is already unlinked, so duplicate Pub/Sub deliveries are harmless.
- It never touches the guard project it runs in.
- It writes one structured log line for every decision.

**`KILL_MODE`.** `dry-run` (the default, and the first deploy) only logs and alerts `would switch off`. Run `setup.sh apply --arm` to make it act, and `apply --disarm` to go back.

**Before arming, check the month so far.** Month to date never falls within a month, and the check acts on it.
- **Already over a budget:** a project's estimate at or past 100% when you arm is unlinked at the next check. A total at or past 100% unlinks every listed project.
- **Re-linking mid-month:** a project you re-link is unlinked again within 15 minutes, unless you disarm or raise its budget first.
- **The estimate runs high:** it leaves out free tiers and uses the dearest prices. Compare a few days of dry-run estimates with the actual bill before arming.
- **December 2026:** the 23 Dec writes alone estimate at about $69 (685,682 × $0.0001). That's over the project's $10 and the $25 total. So in December, the first check after rollout alerts `would switch off` for that project and, through the total, for all 8 (about 9 emails). Arming in December would unlink all 8.

**Errors.**
- A malformed message, a budget that isn't the kill switch's, a notification for another month, or a 403 is logged and acknowledged, because retrying can't fix any of them.
- A 429 or 5xx from the Billing API returns 503, so Pub/Sub retries. After 5 tries the message goes to a dead-letter topic, kept 7 days.
- A failed Monitoring query is logged and counts as nothing. The check never triggers on missing data.

## Alerts (Error Reporting)

When a month-to-date estimate first crosses one of `alert_percents`, or the service **would** switch a project off (dry-run), **does** switch one off (armed), or **fails** to switch one off while armed, it writes an alert to stderr that Error Reporting picks up. The alert is a structured log entry at severity `ERROR`, typed as a [`ReportedErrorEvent`](https://docs.cloud.google.com/error-reporting/docs/formatting-error-messages) with `serviceContext.service: killswitch`. Messages look like:

- `budget alert for P: 52% of its $10.00 budget ($5.20 this month: storage requests $5.10, Cloud Run requests $0.10)`
- `would switch off P: budget alert for P: 103% of its $10.00 budget ($10.34 this month: storage requests $10.34)`
- `would switch off P: budget alert for the total: 101% of the $25.00 total budget ($25.20 this month: P $14.00, Q $11.20)`

Every message starts with three words that don't change ("budget alert for", "would switch off", "switched off P:"), because Error Reporting groups by the first three tokens as well as the function name.
- `switched off P: budget "gcost-killswitch: P" at $10.20 of 10.00`
- `couldn't switch off P: HTTP 403 …`

**Groups.** Error Reporting groups an event without a stack trace by the first three words of its message and its function name ([grouping](https://docs.cloud.google.com/error-reporting/docs/grouping-errors)). Each reason, project and month gets its own function name in `context.reportLocation`, e.g. `killswitch.at-50pct.P.2026-12`, `killswitch.usage.P.2026-12`, `killswitch.usage-total.P.2026-12`, `killswitch.budget.P.2026-12` or `killswitch.unlink-failed.P.2026-12`. So each one alerts on its own, and a new month is a new group that emails again. Switching from dry-run to armed starts new groups, because "switched off" isn't "would switch off".

**When you're told.** Error Reporting [notifies](https://docs.cloud.google.com/error-reporting/docs/notifications) only when a group is **new**, or when a group you marked **Resolved** gets another event. Another event in an open group adds to its count, but nobody is told.
- **Don't resolve the check's alerts:** leave the group open, or mute it. A month-to-date estimate stays over its threshold for the rest of the month, so a resolved group reopens at the next instance's first check and emails again. The month in the group's name re-arms it next month.
- **Do resolve** a budget-handler or unlink-failed group once you've dealt with it, if you want the next one in that month to email.
- **Muted groups** never notify.
- **Rate limit:** at most 20 notifications per project an hour; after that they're silenced for 6 hours.

**No repeats.** A percentage alert is logged once a month. While a project stays at 100% or over, the service logs that alert at most once an hour per project and reason. A fresh instance (it scales to zero) may log one more. That doesn't notify anyone either.

**Not alerts.** Ordinary failures are `WARNING` log lines and page no one: a failed Monitoring query, a Billing API error in dry-run, a malformed message.

**What it needs.** Set `alert_email` in the settings; OpenTofu then adds:
- **The Error Reporting API** (`clouderrorreporting.googleapis.com`). Its docs don't say the API must be on for log-based reporting, but it's harmless and free.
- **An email notification channel** in the guard project (`google_monitoring_notification_channel`).
- **One console step**, printed as the `alerts_console_step` output: choose that channel on the Error Reporting notifications page, https://console.cloud.google.com/errors/notifications?project=GUARD_PROJECT. Google documents only the console for this setting. The Google Cloud mobile app can also push.

**Cost: $0.**
- Error Reporting: "There are no charges for using Error Reporting" ([Monitoring and Error Reporting pricing](https://cloud.google.com/monitoring/pricing)). The log entries count toward Cloud Logging's free 50 GiB a month; these are a few KB.
- Notification channels aren't a priced item on that page. Only alerting policies are, and none is used.

## What stops when billing is unlinked

**Everything in that project.**
- Running services stop.
- Cloud Run and App Engine sites go offline.
- Buckets become unreadable.
- VMs are shut down.
- Free-tier use stops too.

**Data can be deleted.** Google warns that resources "might be irretrievably deleted" if billing stays off. Re-link soon, or move the data first.

### Re-enabling billing

```sh
gcloud billing projects link PROJECT_ID --billing-account=BILLING_ACCOUNT
```

If the service is armed and the month's estimate is still over the budget, disarm it (or raise the budget) first, or the next check unlinks the project again.

Services don't always come back by themselves. Google says recovery "requires manual configuration". Check each one: redeploy Cloud Run, start VMs, re-enable scheduled jobs.

## Set it up

It's set up with **OpenTofu** ([`tofu/`](tofu/)), through a thin wrapper, `setup.sh`.

**Install OpenTofu 1.13.1**, the pinned version: https://opentofu.org/docs/intro/install/ (e.g. `brew install opentofu`, then check `tofu version`). `setup.sh` refuses any other version. The google provider is pinned to 8.12.0, and `tofu/.terraform.lock.hcl` holds its checksums.

**Settings** go in `~/.config/gcost/killswitch.tfvars`, outside the repository. Never commit it; it names the billing account:

```hcl
billing_account = "XXXXXX-XXXXXX-XXXXXX"
guard           = "gcost-killswitch-guard"
create_guard    = true                    # create the guard project (else it must exist)
projects        = ["project-a", "project-b"]
project_amount  = 10
total_amount    = 25
currency        = "USD"
region          = "us-central1"
check_interval  = "15m"
alert_percents  = [50]
max_buckets     = 25                      # buckets per project priced at their own class
alert_email     = "you@example.com"       # optional: Error Reporting emails
```

**State** stays on your machine in `~/.config/gcost/killswitch/`: `terraform.tfstate`, OpenTofu's working files, and `wrapper.tfvars.json`. The wrapper remembers mode, image and test projects there after each successful apply.

```sh
sh killswitch/setup.sh apply --fresh --build        # first setup, in dry-run: the guard project, APIs and image
                                                    # repository first, then the build, then the rest (OpenTofu asks each time)
sh killswitch/setup.sh                              # later: read the plan (the default action)
gcloud run services logs read killswitch --region=us-central1 --project=gcost-killswitch-guard
sh killswitch/setup.sh apply --arm                  # when the logs look right
sh killswitch/setup.sh apply --test THROWAWAY       # a $0.01 budget on a throwaway project, to watch it fire
sh killswitch/setup.sh apply --remove-test THROWAWAY
sh killswitch/setup.sh destroy                      # undo everything (the guard project and its billing link stay)
```

- **Plan first.** `plan` is the default action. `apply` and `destroy` show OpenTofu's plan and wait for `yes`.
- **No state:** `apply` refuses with no state unless you pass `--fresh` (nothing is set up yet) or `--adopt` (it is: [IMPORT.md](IMPORT.md)), so it can't create a second set of budgets.
- **The image** is built outside OpenTofu, with `gcloud builds submit` and Google's buildpacks, tagged with the commit. A plan never rebuilds anything.

You'll need: permission to create a project, Billing Account Administrator to link it and create budgets, and Owner on each listed project to grant the roles below. OpenTofu signs in with Application Default Credentials (`gcloud auth application-default login`).

## Permissions (least privilege)

| Who | Role | Where | Why |
| --- | --- | --- | --- |
| `killswitch-run` (the service) | Project Billing Manager (`roles/billing.projectManager`) | each listed project, not account-wide | It holds `resourcemanager.projects.deleteBillingAssignment`, which unlinks billing. It also holds `createBillingAssignment`, but linking needs a role on the billing account the service doesn't have, so it can only unlink. |
| | Browser (`roles/browser`) | each listed project | Google lists "Project Billing Manager + Project Browser" for disabling billing, to read the project's billing info (`resourcemanager.projects.get`). |
| | Monitoring Viewer (`roles/monitoring.viewer`) | each listed project | Reads usage metrics for the check. Read-only. |
| | Billing Account Viewer (`roles/billing.viewer`) | the billing account | Google's [page on disabling billing](https://docs.cloud.google.com/billing/docs/how-to/modify-project) lists Viewer or Administrator on the billing account as well. Viewer is read-only, but it can see the account's costs. If `--test` shows unlinking works without it, remove it. |
| | nothing | the guard project | It can't unlink the guard project, and the code leaves it out too. |
| `killswitch-invoker` | Cloud Run Invoker (`roles/run.invoker`) | the service only | Pub/Sub and Scheduler sign their calls with an OIDC token for this account. No one else holds Invoker (no `allUsers`), so Cloud Run checks the token before a request reaches the code ([Cloud Run: Pub/Sub push](https://docs.cloud.google.com/run/docs/triggering/pubsub-push)). The code doesn't verify JWTs itself. |
| Pub/Sub service agent | Publisher on the dead-letter topic, Subscriber on the push subscription | the guard project | Needed to move undeliverable messages to the dead-letter topic. Token Creator isn't needed for projects created after 8 April 2021. |

## Credits

The budgets use `credit_types_treatment = "EXCLUDE_ALL_CREDITS"`: they count the cost **before** credits (free trial, promotions, sustained-use discounts). That figure is always at least what you pay, so the switch fires no later than your real spend reaches the budget. With credits it may fire early. If you'd rather count net cost, change it to `INCLUDE_ALL_CREDITS` in `tofu/main.tf` (and in setup_test.go's check). That fires later, never earlier.

The usage check leaves every discount and free tier out, and prices on the high side:
- Cloud Storage requests at the dearest class present in each bucket, at its location type. New buckets, buckets past `max_buckets` and unmapped methods are priced at the dearest class and location type.
- Cloud SQL as highly available, with SSD storage, 40% above us-central1 prices.
- Compute Engine, persistent disks, Cloud Run and BigQuery 40% above us-central1 / US prices.
- Prices come from gcost's own table, `data/rates.json`, the same one gcost prices commands with. Each rate cites its page and date.
- **Usage with no rate** (GPU and other machine types not in the table, hyperdisks, a VM whose machine type Monitoring didn't return) is never counted as $0 and never switches anything off. It's listed under `unpriced` in a WARNING log line each check. The budgets still see it.

## What the usage check can't see

It reads these metrics, each checked on Google's public metrics list on 25 December 2026 ([a–b](https://docs.cloud.google.com/monitoring/api/metrics_gcp_a_b), [c](https://docs.cloud.google.com/monitoring/api/metrics_gcp_c), [p–z](https://docs.cloud.google.com/monitoring/api/metrics_gcp_p_z)):

| Metric | Kind, unit, labels | Priced as | How far over it can be |
| --- | --- | --- | --- |
| `storage.googleapis.com/api/request_count` (4 queries, see above) | DELTA, 1; `method`, `response_code` | Class A/B at the dearest class present | up to the Archive-vs-Standard gap for new buckets |
| `storage.googleapis.com/network/sent_bytes_count` | DELTA, By; `method`, `response_code` | worldwide internet egress | all of it, if the bytes stayed inside Google |
| `run.googleapis.com/container/billable_instance_time` | DELTA, s; no labels | configured vCPU and GiB × tier-1 rates × 1.4 | 40%, more if the free tier applies |
| `run.googleapis.com/request_count` | DELTA, 1; `response_code`, `response_code_class`, `route` | per request × 1.4 | 40% plus the free 2 million |
| `bigquery.googleapis.com/query/scanned_bytes_billed` | DELTA, By; `priority`; visible up to 6 hours late | $6.25/TiB × 1.4 | 40% plus the free TiB; nothing on reservations (slots aren't priced) |
| `compute.googleapis.com/instance/uptime` | DELTA, s; `instance_name` only | grouped by `metadata.system_labels.machine_type`, vCPU and memory × 1.4 | 40% (region margin) plus sustained-use discounts; custom types use predefined rates (the margin covers their premium) |
| `compute.googleapis.com/instance/disk/provisioning/size` | GAUGE, By; `device_name`, `storage_type` | per GiB-hour by storage type × 1.4 | 40% plus pd-standard's free 30 GiB |
| `cloudsql.googleapis.com/database/cpu/reserved_cores` | GAUGE, 1; no labels | Enterprise, high availability, × 1.4 | 2.8× for a zonal instance in us-central1 |
| `cloudsql.googleapis.com/database/memory/quota` | GAUGE, By; no labels | Enterprise, high availability, × 1.4 | 2.8× for a zonal instance |
| `cloudsql.googleapis.com/database/disk/quota` | GAUGE, By; no labels | SSD, high availability, × 1.4 | 2.8× zonal, ~5× zonal HDD |

**Machine type:** the [TimeSeries reference](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/TimeSeries) says the `metadata` field "will include metadata labels that are explicitly named in the reduction", and the [filters page](https://docs.cloud.google.com/monitoring/api/v3/filters) shows `metadata.system_labels."machine_type"`. Not yet seen in a real answer: if Monitoring refuses the grouping, that query fails and is logged (a failed query never switches anything off), and VM spend is then counted by nothing but the budgets. Check the first dry-run log for `Compute Engine` before arming. The check before this change grouped uptime by `metric.label.machine_type`, a label that metric doesn't have, so every VM-hour was priced as an unknown type at $4/hour.

No double counting: GKE and Dataproc nodes are VMs, counted through uptime and disks only. The check reads no GKE or Dataproc metric. Cloud SQL instances aren't VMs.

**Not covered** (no usable metric, or no rate), and what still catches each:
- GKE's cluster fee ($0.10/hour per cluster) and Autopilot pods: no metric gives cluster count or pod billing. gcost's hook and wrapper price `container clusters create` ahead of time; the budgets catch it hours later.
- External and static IP addresses: no metric. gcost prices `addresses create` and VMs' external IPs. Budgets.
- Detached persistent disks and snapshots: the disk metric is per VM. gcost prices `disks create`. Budgets.
- GPUs, hyperdisks, local SSD, and machine families not in the table: seen, but unpriced (WARNING). Budgets.
- Vertex AI, Spanner, Bigtable, Dataproc's fee, Filestore, Memorystore, AlloyDB, load balancers, Cloud NAT, network inside Google, logging volume, storage at rest, support and marketplace: not read. gcost asks before commands that create them. Budgets.

**The budgets stay the backstop for all of it.**

The rates are gcost's [`data/rates.json`](../data/rates.json), each with its page and date. They are not fetched at run time. `refresh.yml` asks for a yearly re-check.

## Running cost

The guard project's own cost counts toward the total budget. Prices are from Google's pricing pages, checked December 2026.

| Part | Use | Free allowance | Cost |
| --- | --- | --- | --- |
| Budgets (Cloud Billing) | 9 budgets | free | $0 |
| Cloud Billing API (read, unlink) | a few calls when it fires | free | $0 |
| Pub/Sub | 9 budgets × several notifications a day ≈ 15,000 small messages a month | 10 GiB a month | $0 |
| Cloud Run | ≈ 2,900 checks + ≈ 15,000 pushes a month; at 0.08 vCPU and 128 MiB, ≈ 5,000 vCPU-seconds | 2 million requests, 180,000 vCPU-s, 360,000 GiB-s a month | $0 |
| Cloud Scheduler | 1 job | 3 jobs per billing account | $0 |
| Cloud Monitoring reads | Billed per time series returned (at least 1 per call), not per point. Each check makes 13 queries per project: 9 metrics, plus 4 for storage (Class A, Class B, other methods, bucket classes), about 104 for 8 projects, well inside the 120-second request timeout. **Per check, series** = 10 per project (9 metrics + other methods) + 3 per bucket with traffic (Class A, Class B, its class), + 1 for each extra class in a bucket, each extra machine type and each extra disk type. Machine and disk types are grouped by that one label only, so they add a handful at most. **Example**, 8 projects with 20 buckets: 80 + 60 = 140 series a check × 2,920 checks a month ≈ 409,000 a month (it was 362,000 before the disk and Cloud SQL storage metrics). **Headroom:** about 87 buckets fit under the free million, or 53 with 30% to spare. The series grow with the number of buckets with requests this month, and `max_buckets` doesn't change that, because Monitoring returns every bucket. Past about 50 buckets, use `check_interval = "30m"`, which halves the reads. | 1 million series per billing account a month ([pricing](https://cloud.google.com/stackdriver/pricing)) | $0 (gcost's own estimates use the same allowance, a few series each) |
| Cloud Build | about 3 minutes per `--build` | 2,500 build-minutes a month | $0 |
| Artifact Registry | 2 images of about 20 MB (cleanup policy keeps 2) | 0.5 GB | $0 |
| Cloud Storage | uploaded source (`.gcloudignore` keeps it to a few hundred KB per build), in Cloud Build's regional bucket in the service's region (`--default-buckets-behavior=regional-user-owned-bucket`) | 5 GB-months in US regions | $0 |
| Cloud Logging | about 10 lines per check, ≈ 30 MB a month | 50 GiB a month | $0 |

**Total: $0** at a 15-minute interval for 8 projects and up to about 60 buckets with traffic. With more buckets, Monitoring reads come close to the free million first. At 30 minutes they halve: `check_interval = "30m"`.

## Prior art

- Google's guide, [Disable billing usage with notifications](https://docs.cloud.google.com/billing/docs/how-to/disable-billing-with-notifications), and [budget notification format](https://docs.cloud.google.com/billing/docs/how-to/budgets-programmatic-notifications).
- [Cyclenerd/poweroff-google-cloud-cap-billing](https://github.com/Cyclenerd/poweroff-google-cloud-cap-billing).
- deploystack-cost-sentry (Google Cloud's DeployStack).
- [saiko-tech/pulumi-gcp-billing-cap](https://github.com/saiko-tech/pulumi-gcp-billing-cap).

The kill switch's code is its own (Go standard library). Nothing is vendored.

## Tests

`go test ./killswitch` runs the handler and the check against a fake Cloud Billing API, a fake metadata server and a fake Monitoring API, including the incident replay. It also:
- runs `setup.sh` against a fake `tofu` and a fake `gcloud`, recording every call;
- checks the safety rules in the OpenTofu files:
  - the guard is never on the service's list;
  - the service isn't public;
  - at most 1 instance, CPU only during requests;
  - every budget excludes credits;
  - every grant is additive and project-scoped, except Billing Account Viewer;
  - every live resource has an import block;
- checks the upload allow-list;
- runs `tofu fmt -check`, if OpenTofu 1.13.1 is installed.

With `GCOST_TOFU_MIRROR` set to a provider mirror, it also runs `tofu init`, `validate` and `test`. Make the mirror with `tofu -chdir=killswitch/tofu providers mirror DIR`; CI does this before the tests. `init` installs only from the mirror and checks it against the lock file, and the tests themselves never use the network. The tests in `tofu/tests/` plan with mock providers only, so nothing reaches Google. `tofu test` can't run import blocks, so adoption is checked statically and by IMPORT.md's first plan.
