# Fast spending alerts, and a kill switch

[Back to the README](../README.md)

Google's own budget alerts are built on billing figures, which arrive hours late. In our test the first movement came after 7 hours 47 minutes, and a budget alert only sends an email: it doesn't stop anything.

gcost's kill switch is a small service in your own Google Cloud account that watches **usage** instead. Every 15 minutes it asks Google how much each project has used, works out the cost, and emails you when a project passes a share of its budget. If you choose, it also turns billing off at 100%.

| | Google's budget alerts | gcost's usage check |
| --- | --- | --- |
| Looks at | billing figures | usage, priced by gcost |
| Saw our test upload after | 7 h 47 min (first movement) | 6.5 minutes |
| Tells you | that you passed a percentage | which project, how much, and what it was spent on |
| Can stop spending | no | yes, if you turn that on |
| Covers | everything on the bill | the services listed [here](../killswitch/README.md#what-the-usage-check-cant-see) |

That's [one test](billing-delay.md), and delays vary. The two work together: setup also creates Google budgets, which catch what the usage check can't see, only later.

**How close are its figures?** For December 2026 they came within 8 cents of each of our projects' bills, the largest being $34.62.

## Set it up

You need the Google Cloud CLI, [OpenTofu 1.13.1](https://opentofu.org/docs/intro/install/), and to be an administrator of your billing account and an owner of the projects.

**1. Get the code and sign in.**

```sh
git clone https://github.com/dcreey/gcost && cd gcost
gcloud auth login
gcloud auth application-default login
```

**2. Say what to watch.** Create `~/.config/gcost/killswitch.tfvars`. Keep it out of any repository, since it names your billing account.

```hcl
billing_account = "XXXXXX-XXXXXX-XXXXXX"
guard           = "my-killswitch-guard"        # a new project for the service; pick a unique name
create_guard    = true
projects        = ["my-project", "my-other-project"]
project_amount  = 10                           # monthly budget for each project
total_amount    = 25                           # monthly budget for all of them
alert_percents  = [50]                         # when to email you
alert_email     = "you@example.com"
```

**3. Create it.** It shows each plan and waits for you to type `yes`.

```sh
sh killswitch/setup.sh apply --fresh --build
```

**4. Turn on the emails.** Setup prints a link to a Google Cloud page. Open it and choose the email channel it made. Google only allows this step in the browser.

It now checks every 15 minutes and only sends alerts. It can't switch anything off yet. It fits in Google's free tiers for a handful of projects ([the numbers](../killswitch/README.md#running-cost)).

## Let it switch billing off (optional)

> **This is drastic.** Turning billing off stops every paid service in the project. Sites go down, and Google may delete some resources if billing stays off. If the total budget is reached, every project on your list is switched off.

Leave it alert-only for a few days and compare its figures with your bill. Check that no project is already over its budget this month, because it would be switched off at the next check. Then:

```sh
sh killswitch/setup.sh apply --arm       # may switch billing off
sh killswitch/setup.sh apply --disarm    # back to alerts only
```

It never touches the project it runs in, and never switches anything off because figures are missing.

## What it doesn't do

- **It isn't a hard cap.** Anything spent before it notices is still billed.
- **It doesn't see every service.** What it can't price is logged as a warning, and the Google budgets are the backup.
- **It doesn't check commands before they run.** That's gcost itself: see [budgets](budgets.md) and [the AI guide](guardrails.md).

More: [how it works, permissions, and turning billing back on](../killswitch/README.md).
