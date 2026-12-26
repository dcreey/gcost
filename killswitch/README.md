# Billing kill switch: full details

New here? Start with [Fast spending alerts, and a kill switch](../docs/alerts.md), the short setup guide.

A small Cloud Run service that **unlinks billing** from a Google Cloud project that runs away, so it stops costing money. It follows Google's documented pattern, [Disable billing usage with notifications](https://docs.cloud.google.com/billing/docs/how-to/disable-billing-with-notifications), and adds a usage check every 15 minutes.

**It's a backstop, not a cap.** Google's cost data runs hours behind real spend, sometimes more than a day. Anything spent before the switch fires is still billed, and so is anything spent while billing data catches up. Set the budgets below what you can afford to lose.

How late Google's cost figures are, measured: [How late Google's billing figures are](../docs/billing-delay.md). In that test the usage check saw the upload after 6.5 minutes, and the budget messages first moved after 7 h 47 min.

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

   **One query per metric per project.** Each check asks for the month so far, from the start of the month (Pacific time) to now, in hourly points (daily for stored data). The points are summed across resources and kept apart only where prices differ: region, machine type, disk type, bucket and class. Month to date is the sum of those points. Three projects are read at a time: a full check of the 8 live projects took 15 seconds on 25 December.

   **Cloud Storage, by bucket**, the way the bill prices it. Seven queries per project:
   - **Data stored**, from `storage/v2/total_bytes`, daily means since the start of the month, by bucket, location and class. Live, noncurrent, soft-deleted and multipart data are all billed at the class's rate, so they're added together. Priced per GiB-hour at the monthly price / 730, as Google does. A missing day between days with data, or a latest day not yet measured, counts as the day before (up to 2 days); a bucket gone for longer stops counting. The same query gives each bucket's classes, including buckets deleted this month.
   - **Class A methods**, grouped by bucket and location. The method lists come from gcost's rules (`data/ops.yaml`), through a map from Monitoring's names (`WriteObject`, `ReadObject`, `GetBucketStorageLayout`, …) to JSON API methods ([`storage.go`](storage.go)). A rewrite shows as `RewriteObject.From` and `.To`; it's counted once.
   - **Class B methods**, likewise.
   - **Every other method**, by location, priced as Class A at the dearest class there. A method name missing from the map is over-priced, never under-priced. Deletes are free and aren't read.
   - **Egress:** bytes the buckets sent, Cloud Run's bytes received from Google, and Cloud Run's bytes sent to the internet, by location (see the metrics table).

   **How a bucket's requests are priced:**
   - **Class and location:** at the dearest class it held data in this month, at its location.
   - **Unknown class:** a bucket never measured (younger than a day, or deleted before its first daily measurement) is priced at the dearest class among the project's other buckets in the same location, which is the evidence there is; with none there, at the dearest class at that location type. It's marked `class unknown, priced as …` in the log and takes no free tier. The risk: a project whose buckets are Standard creates an Archive bucket and floods it the same day; for up to a day those requests are priced 10× low (the budgets still catch it). Pricing every unknown bucket as Archive overstated a December project by 25%.
   - **The cap:** the busiest `max_buckets` buckets in a project (default 25, `MAX_BUCKETS`) are priced this way, and the rest at the dearest class. The cap sorts what the queries returned, so it needs no extra query. It bounds the work and the log detail; it doesn't reduce the series Monitoring bills (Running cost below).
   - **In messages:** the dearest buckets are named, e.g. `wine-labels (ARCHIVE, us-central1): 685,682 Class A = $34.28`.
   - Monitoring bills by time series returned, not by points: "charged by the number of time series that are returned or for one time series, which ever is larger" ([pricing](https://cloud.google.com/monitoring/pricing)). So the whole month costs the same as an hour.
   - Nothing is cached or stored between checks. A stored running total would add writes and state that can go wrong, and would save nothing.
   - A page holds up to 100,000 points and a month is at most 744 hourly points a series, so one page is the norm. The check follows `nextPageToken` anyway, up to 10 pages.

   **Free tiers** are the billing account's ([Google](https://docs.cloud.google.com/free/docs/free-cloud-features)): the check deducts each once across the listed projects, shared by usage, and logs each project's figure before (`beforeFree`) and after (`total`). It deducts only the ones Google bills as a free first tier of the price: Cloud Storage's 5 GiB-months of Standard storage, 5,000 Class A and 50,000 Class B Standard operations and 100 GiB of egress, in us-central1, us-east1 and us-west1 only (amounts from gcost's price file), and BigQuery's 1 TiB of queries and 10 GiB of storage (`data/rates.json`). Cloud Run's free tier is "applied as a spending based discount", a credit, and the budgets count cost before credits, so it isn't deducted. Neither is Compute Engine's free e2-micro.

   **Uncertain:** usage whose price the metrics can't settle is logged apart, under `uncertain`, with its range, and isn't in the estimate. Two kinds count at their high end for the alerts and switching off, so they can't make the check later than before: storage reads that may have gone to Cloud Run in the same region (free) or out (egress), and requests to a bucket with no measured class (up to the dearest class there). Cloud Run's internet egress is logged only and never switches anything off: its rate can't be settled (CDN Interconnect), and at $0.12/GiB about 83 GiB of ordinary site traffic would unlink a $10 project.

   **A failed query never raises the figure.** Its usage is left out; if the data-stored query fails, requests are priced as Standard (the lowest) for that check; if Cloud Run's bytes-received query fails, storage egress is logged as uncertain and not counted. `bills_test.go` fails each query alone and checks that no project's figure rises.

   **Accuracy, December 2026.** Replayed through `bills_test.go` (made-up names) and run against live Monitoring on 25 December (read-only, a few times), against each project's billed cost so far (before credits):

   | Project | Billed | Old check | This check |
   | --- | --- | --- | --- |
   | Archive writes (the incident) | $34.62 | $34.70 | $34.54 |
   | Site on Cloud Run with a Standard bucket | $0.20 | $0.41 | $0.23 |
   | Smaller site on Cloud Run | $0.14 | $0.30 | $0.12 |
   | Data in the US multi-region and BigQuery | $0.03 | $0.00 | $0.03 |
   | Four others | $0 | up to $0.016 | up to $0.004 |

   The test requires each within the larger of $0.05 and 5%, and checks the stored-data figure on its own (the US multi-region project would pass the tolerance at $0). The two sites together estimate $0.345 against $0.34 billed; their separate misses (+$0.03, −$0.02) look like how Google shares the free tier between projects, which the metrics can't show. The incident project's 8 cents is unexplained. The sites also log $0.32 and $0.27 of Cloud Run internet egress as `uncertain`, not counted (the bills don't show it at $0.12/GiB), and count up to $0.19 and $0.16 of storage reads that may have been in-region.

   Each check logs its estimate, the figures behind it and, if a budget message reached this instance this month, the cost it gave (`budgetReported`), so you can see how close the estimate runs before arming.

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
- **The estimate is close, and the switch counts its uncertain part high** (above). Compare a few days of dry-run estimates with the budget figures before arming.
- **December 2026:** the 23 Dec writes alone estimate at about $34.28. That's over the project's $10 and the $25 total. So in December, the first check after rollout alerts `would switch off` for that project and, through the total, for all 8 (about 9 emails). Arming in December would unlink all 8.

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

The usage check applies no discount or credit, and deducts only free tiers billed as a free first tier (above). Where the metrics don't say, it prices high:
- Cloud Storage requests at the dearest class a bucket held this month, at its location. Buckets past `max_buckets` and unmapped methods at the dearest class.
- Cloud SQL as Enterprise, highly available, with SSD storage: the metrics don't give the edition, availability or disk type (no label or system label for them is documented).
- Each regional metric at its region's rate where `data/rates.json` has one (Cloud Run: any Tier 1 region); elsewhere 40% above us-central1. BigQuery's metrics have no location: 40% above US.
- Prices come from gcost's own table, `data/rates.json`, and price file, the same ones gcost prices commands with. Each rate cites its page and date.
- **Usage with no rate** (GPU and other machine types not in the table, hyperdisks, a VM whose machine type Monitoring didn't return, calls to paid Google APIs such as Maps) is never counted as $0 and never switches anything off. It's listed under `unpriced` in a WARNING log line each check. The budgets still see it.

## What the usage check can't see

It reads these metrics. Each one's kind, unit and labels are from its descriptor (`projects.metricDescriptors.get`, read 25 December 2026; also on Google's lists: [a–b](https://docs.cloud.google.com/monitoring/api/metrics_gcp_a_b), [c](https://docs.cloud.google.com/monitoring/api/metrics_gcp_c), [p–z](https://docs.cloud.google.com/monitoring/api/metrics_gcp_p_z)):

| Metric | Kind, unit, labels | Priced as | How far off it can be |
| --- | --- | --- | --- |
| `storage.googleapis.com/storage/v2/total_bytes` | GAUGE, By; `storage_class`, `type`; measured daily | per GiB-hour at the bucket's class and location; free tier above | a day at the start or end of a bucket's life |
| `storage.googleapis.com/api/request_count` (3 queries) | DELTA, 1; `method`, `response_code` | Class A/B at the dearest class the bucket held | up to the gap between its classes; unknown buckets above |
| `storage.googleapis.com/network/sent_bytes_count` | DELTA, By; `method`, `response_code`: no destination | internet egress ($0.12/GiB, 100 GiB free from the free regions), less what Cloud Run in the same region received from Google, which is `uncertain` ($0 to $0.12/GiB) | over, if bytes went elsewhere inside Google |
| `run.googleapis.com/container/network/received_bytes_count`, `kind = "google"` | DELTA, By; `kind` | not priced: bounds the storage reads above (in December it matched the bucket reads within 2%) | — |
| `run.googleapis.com/container/network/sent_bytes_count`, `kind = "internet"` | DELTA, By; `kind` | `uncertain`: $0 to $0.12/GiB ([network pricing](https://cloud.google.com/vpc/network-pricing), Premium Tier to North America). CDN Interconnect traffic has its own rate, not verified, and the December bills don't show this at $0.12 | its whole range |
| `run.googleapis.com/container/cpu/allocation_time` | DELTA, s{CPU}; no labels | per vCPU-second, request-based Tier 1 rate, by region | over for instance-based billing (its rate is lower) and idle minimum instances |
| `run.googleapis.com/container/memory/allocation_time` | DELTA, GiBy.s; no labels | per GiB-second, likewise | likewise |
| `run.googleapis.com/request_count` | DELTA, 1; `response_code`, `response_code_class`, `route` | $0.40 per million | over for instance-based billing (no request charge) |
| `bigquery.googleapis.com/query/scanned_bytes_billed` | DELTA, By; `priority`; up to 6 hours late | $6.25/TiB × 1.4 (no location), 1 TiB free | 40%; nothing on reservations (slots aren't priced) |
| `bigquery.googleapis.com/storage/stored_bytes` | GAUGE, By; `table`; logical bytes, up to 3 hours late | active logical storage × 1.4, 10 GiB free | over for long-term storage; physical billing differs |
| `compute.googleapis.com/instance/uptime` | DELTA, s{uptime}; `instance_name` only | by `metadata.system_labels.machine_type` and zone: vCPU and memory at the region's rate | sustained-use discounts; custom types use predefined rates × 1.4 |
| `compute.googleapis.com/instance/disk/provisioning/size` | GAUGE, By; `device_name`, `storage_type` | per GiB-hour by storage type and region | pd-standard's free 30 GiB |
| `cloudsql.googleapis.com/database/cpu/reserved_cores` | GAUGE, 1; no labels | Enterprise, highly available, by region | 2× for a zonal instance |
| `cloudsql.googleapis.com/database/memory/quota` | GAUGE, By; no labels | likewise | 2× zonal |
| `cloudsql.googleapis.com/database/disk/quota` | GAUGE, By; no labels | SSD, highly available | 2× zonal, ~4× zonal HDD |
| `serviceruntime.googleapis.com/api/request_count`, `consumed_api` | DELTA, 1; `protocol`, `response_code`, ... | calls to APIs other than free control-plane ones and those priced above: `unpriced`, by service | not counted |

Cloud Run bills the CPU and memory allocated while an instance starts, shuts down or serves a request (request-based billing), or for its whole life (instance-based) ([pricing](https://cloud.google.com/run/pricing)); the allocation times measure that, so the check no longer assumes an instance size (the `RUN_VCPU` and `RUN_GIB` settings are gone). On the December sites memory came to about the configured 0.5 GiB × billable time, and CPU to 2.3 and 2.8 vCPU-seconds per billable second, which billable time at an assumed 1 vCPU missed. Why CPU runs above billable time (startup CPU boost, or 2 vCPUs) isn't on the pricing page; the allocation is what the bills matched. The metrics don't say which billing a service uses, so it's priced at request-based rates, the higher.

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
| Cloud Monitoring reads | Billed per time series returned (at least 1 per call), not per point. Each check makes 18 queries per project: 11 metrics, 4 for storage (data stored, Class A, Class B, other methods) and 3 for egress, 144 for 8 projects, read 3 projects at a time (15 seconds measured, well inside the 120-second request timeout). **Per check, series** ≈ 18 per project + 3 per bucket with requests this month (Class A, Class B, its class) + 1 per bucket that only holds data, + 1 for each extra class, region, machine type, disk type or paid API. **Measured** on the live account on 25 December: 180 series a check × 2,976 checks in a 31-day month ≈ 536,000 a month. **Example**, 8 projects with 20 busy buckets: 144 + 60 = 204 a check ≈ 607,000 a month. **Headroom:** about 64 busy buckets fit under the free million, or 30 with 30% to spare. `max_buckets` doesn't change this, because Monitoring returns every bucket. Past about 30 busy buckets, use `check_interval = "30m"`, which halves the reads. Monitoring also limits queries per minute (the number is on the project's Quotas page; Google's docs don't give it). Manual runs of about 480 queries within two minutes, with the owner's credentials, got HTTP 429. The check retries a 429 once after 3 seconds, then treats it as a failed query (its usage left out, never a reason to switch off). The deployed service account's quota, in the guard project, wasn't measured. | 1 million series per billing account a month ([pricing](https://cloud.google.com/stackdriver/pricing)) | $0 (gcost's own estimates use the same allowance, a few series each) |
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
