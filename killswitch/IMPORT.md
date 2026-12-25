# Adopting the live kill switch into OpenTofu

The kill switch was first set up by the gcloud version of `setup.sh` (December 2026). These steps hand the same resources to OpenTofu **without changing them**, then roll out the new version.

Nothing in the repository names the account. Every value below goes in files under `~/.config/gcost/`.

## 0. Before you start

**Until the import is done, the new `setup.sh` can't change the live setup.** If you need to disarm or remove it meanwhile, use gcloud directly:

```sh
gcloud run services update killswitch --region=REGION --project=GUARD --update-env-vars=KILL_MODE=dry-run
```

Or use the gcloud version of the script, from commit `f5b71cc`: `git show f5b71cc:killswitch/setup.sh > /tmp/setup-gcloud.sh`.

- **OpenTofu 1.13.1:** `brew install opentofu` (or https://opentofu.org/docs/intro/install/), then check that `tofu version` prints `OpenTofu v1.13.1`.
- **Sign in for OpenTofu.** It uses Application Default Credentials, not gcloud's own login: `gcloud auth application-default login`.

## 1. Settings

Write `~/.config/gcost/killswitch.tfvars` from your `~/.config/gcost/killswitch.env`:

| `killswitch.env` | `killswitch.tfvars` |
| --- | --- |
| `KS_BILLING_ACCOUNT=X` | `billing_account = "X"` |
| `KS_GUARD=G` | `guard = "G"` |
| `KS_CREATE_GUARD=1` | `create_guard = true` |
| `KS_PROJECTS=a,b,c` | `projects = ["a", "b", "c"]`, **in the same order** (it's the service's `PROJECTS` setting) |
| `KS_PROJECT_AMOUNT=10` | `project_amount = 10` |
| `KS_TOTAL_AMOUNT=25` | `total_amount = 25` |
| `KS_CURRENCY=USD` | `currency = "USD"` |
| `KS_REGION`, `KS_CHECK_INTERVAL` | `region = "us-central1"`, `check_interval = "15m"` (if you set them) |

Leave `alert_email` and `alert_percents` out for now (step 6).

## 2. The budgets' IDs

Budget IDs are random, so OpenTofu can't work them out:

```sh
gcloud billing budgets list --billing-account=BILLING_ACCOUNT --billing-project=GUARD \
  --filter="displayName~'^gcost-killswitch'" --format='value(name,displayName)'
```

Add them to the tfvars file. Use the part of `name` after `budgets/`, keyed by project ID, plus `total` for "gcost-killswitch total":

```hcl
budget_ids = {
  "project-a" = "1a2b3c..."
  "project-b" = "4d5e6f..."
  total       = "7a8b9c..."
}
```

There must be exactly one budget per listed project, plus the total. If the list shows duplicates, stop and ask.

## 3. The live image

```sh
gcloud run services describe killswitch --region=REGION --project=GUARD \
  --format='value(spec.template.spec.containers[0].image)'
```

## 4. Plan the import

```sh
sh killswitch/setup.sh plan --adopt --image 'THE_IMAGE_FROM_STEP_3'
```

**Expect** `Plan: N to import, 0 to add, 0 to change, 0 to destroy.` With 8 projects N is 56, or 57 with `create_guard = true`:

| What | Count |
| --- | --- |
| guard billing link | 1 |
| APIs | 9 |
| service accounts | 2 |
| project grants | 3 per project = 24 |
| Billing Account Viewer | 1 |
| topics and subscriptions | 4 |
| their two grants | 2 |
| image repository | 1 |
| service and its Invoker grant | 2 |
| scheduler job | 1 |
| budgets | 8 + 1 |
| guard project | 1, only with `create_guard` |

While adopting, the service's settings and the budgets' thresholds (50%, 90%, 100%) are kept exactly as they are live.

**Changes that are acceptable.** These fields exist only in OpenTofu, and nothing in Google changes for them:
- `deletion_protection` on `google_cloud_run_v2_service.killswitch`
- `deletion_policy` on `google_project.guard` or `google_billing_project_info.guard`
- `disable_on_destroy` on `google_project_service.api[...]`

If `~ update in-place` lists only those fields, go on.

**Stop if you see anything else.** Don't apply on:
- any `+ create` or `- destroy`;
- any other `~` change, such as the service's env, image, CPU, startup probe or ports; a budget's amount, filter or thresholds; or the subscription's push endpoint or expiration. The container's name and its startup CPU boost are already ignored, because gcloud's source deploy chooses them;
- `Error: Cannot import non-existent remote object`.

Send the plan output instead. The configuration probably needs a field set to match what gcloud created.

## 5. Import

```sh
sh killswitch/setup.sh apply --adopt --image 'THE_IMAGE_FROM_STEP_3'
```

OpenTofu shows the same plan and asks. Type `yes`. Then check:

```sh
sh killswitch/setup.sh plan --adopt
```

It must say **`No changes. Your infrastructure matches the configuration.`** The wrapper now remembers the image, and the state is in `~/.config/gcost/killswitch/terraform.tfstate`.

## 6. Roll out the new version

Add to the tfvars file:

```hcl
alert_email    = "you@example.com"
alert_percents = [50]
```

**Expect alerts right away.** December's estimate for the project with the 23 Dec writes is about $69, over its $10 budget and the $25 total. So the first check after this rollout alerts `would switch off` for that project and, through the total, for all 8 listed projects: about 9 emails. That's dry-run working. **Don't arm in December:** arming would unlink all 8 at the next check. Arm in January, after comparing a few days of estimates with the bill.

Then:

```sh
sh killswitch/setup.sh apply --build
```

**Expect** (read the plan before typing `yes`):
- **The service:**
  - a new image;
  - two new settings, `TOTAL_BUDGET` and `ALERT_PERCENTS`;
  - still `KILL_MODE=dry-run`.
- **Every budget:** the 90% email threshold removed (50% email, 100% to the service).
- **Two new resources:** the Error Reporting API and the email notification channel.
- **Nothing destroyed.**

Last, do the console step printed as `alerts_console_step`: choose the channel on Error Reporting's notifications page.

## Afterwards

- Keep `killswitch.env` as a record, or delete it. The wrapper doesn't read it.
- Day to day: `sh killswitch/setup.sh` (plan), `apply --arm`, `apply --test THROWAWAY`, and so on ([README](README.md#set-it-up)).
- To undo the adoption without touching Google, delete `~/.config/gcost/killswitch/`. The resources stay as they are.
