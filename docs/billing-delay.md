# How late Google's billing figures are

[Back to the README](../README.md)

Google's cost figures, and the budget alerts built on them, arrive hours after the usage. We measured it once.

**The test, 25 December 2026.** We uploaded 1,000 empty files to an Archive-class bucket in us-central1, about $0.05 at list price. The upload ran from 03:24:31 to 03:24:35 UTC. The files and the bucket were deleted afterwards.

| Signal | First saw it (UTC) | Delay |
| --- | --- | --- |
| Cloud Monitoring request counts (all 1,000 writes) | 03:29:15, on our first check, so possibly sooner | under 5 minutes |
| gcost's kill switch check (every 15 minutes) | 03:30:58 | 6.5 minutes |
| Google's budget messages | cost went from $0.19 to $0.20 at 11:11:20 | first movement after 7 h 47 min; the full $0.05 not there after 16 hours (still being measured) |

The limits of this test:
- **It's one test.** Delays vary by service and by day.
- **The full $0.05 still hadn't shown up** in the budget messages by 19:51 UTC, more than 16 hours after the upload.
- **The first cent may not be ours.** We can't tell whether it came from this test.
- **Fresh messages, stale figures.** Budget messages arrived about every 25 minutes, but the cost in them was old.

**What it means.** A budget alert reports late and is no brake: a runaway loop can spend for most of a working day before Google's figures move. That's why gcost counts on your machine before each command runs. It's also why the [kill switch](../killswitch/README.md) reads Cloud Monitoring's request counts every 15 minutes rather than waiting for the budget.

To get alerts that don't wait for billing, see [Fast spending alerts](alerts.md).
