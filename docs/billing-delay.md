# How late Google's billing figures are

[Back to the README](../README.md)

Google's cost figures, and the budget alerts built on them, arrive hours after the usage. We measured it once.

**The test, 25 December 2026.** We uploaded 1,000 empty files to an Archive-class bucket in us-central1, about $0.05 at list price. The upload ran from 03:24:31 to 03:24:35 UTC. The files and the bucket were deleted afterwards.

| Signal | First saw it (UTC) | Delay |
| --- | --- | --- |
| Cloud Monitoring request counts (all 1,000 writes) | 03:29:15, on our first check, so possibly sooner | under 5 minutes |
| gcost's kill switch check (every 15 minutes) | 03:30:58 | 6.5 minutes |
| Google's budget messages | $0.19 before the test; $0.20 at 11:11:20, $0.22 at 23:20:45, then $0.28 at 06:15:47 on 26 December | first movement after 7 h 47 min; the full $0.05 after 26 h 51 min |

The limits of this test:
- **It's one test.** Delays vary by service and by day.
- **Other charges are in the same figure.** The project's cost rose $0.09 in all, so some of it wasn't this test. We can't tell whose the first cents were. The $0.06 jump at the end is the first rise big enough to hold the test's $0.05.
- **Fresh messages, stale figures.** Budget messages arrived about every 25 minutes, but the cost in them was old.

**What it means.** A budget alert reports late and is no brake: a runaway loop can spend for most of a working day before Google's figures move, and for more than a day before they catch up. That's why gcost counts on your machine before each command runs. It's also why the [kill switch](../killswitch/README.md) reads Cloud Monitoring's request counts every 15 minutes rather than waiting for the budget.

To get alerts that don't wait for billing, see [Fast spending alerts](alerts.md).
