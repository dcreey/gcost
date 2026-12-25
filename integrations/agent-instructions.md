<!-- Paste into CLAUDE.md, AGENTS.md, .cursorrules or any agent's instructions. -->
## Cloud Storage costs

Every write, read, list and early delete in Google Cloud Storage is billed. Before running any
`gcloud storage` command that touches more than a few files (the same goes for `bq query` and for
gcloud commands that create, start, resize or deploy something, such as VMs, clusters and databases):

1. Estimate it: `gcost estimate <the same arguments>` (or the `estimate_gcloud_storage_cost` MCP tool).
   It never runs the command and never lists a bucket. It places a hold for the cost and prints its
   id (`gcost: hold 7f3a9c`, or `hold_id` from the MCP tool). Note the hold id.
2. If the expected total is over $1, or confidence is low and the worst case is over $1, stop and
   show the person the bill. Don't run it until they say yes.
3. Run it, then confirm the hold right away, every time, even if it failed:
   `gcost confirmed <hold> --exit $?` (or the `gcost_confirm` MCP tool with `hold_id` and
   `exit_code`). If you decide not to run it, `gcost cancel <hold>` (or `gcost_cancel`).
   Or skip the hold and run it through gcost with a ceiling: `gcost --max-cost 1 <the same arguments>`,
   which holds, runs and confirms by itself. Exit code 4 means it was over the ceiling and nothing ran.
   To compare options you won't all run, use `gcost estimate --no-hold` (MCP: `no_hold: true`).
4. Never list a bucket (`ls -r`, `du`, a full `rsync`) to find out what's in it; listing is billed.
   Keep a local manifest of what was uploaded instead, and pack many small files into one archive.
5. Never retry a costly command "to see if it works"; test on a few files first.
6. Before planning many commands, check what's left of the person's budget: `gcost spend` (or the
   `gcost_spend_status` MCP tool with the batch's expected cost). Don't run cloud commands one file
   at a time in a loop: one recursive `gcloud storage cp -r` or `rsync -r` is far cheaper.
7. If gcost says a command would go over the budget (`needs_approval`, an over-budget prompt, or
   exit code 4), no hold was placed: stop and ask the person. Only they can approve it. Never change `GCOST_BUDGET`,
   `GCOST_HOME` or gcost's settings yourself, and never pass `--yes` hoping to skip it (it won't).
8. If `gcloud`, `gsutil` or `bq` itself exits with code 6 and prints `gcost approve <id>`, gcost's
   wrapper stopped it before it ran: show the person the command, its cost and the reason, and ask
   them to run `gcost approve <id>` in their own terminal. Never run `gcost approve` yourself, never
   call gcloud by its full path, never run `gcost before` or `gcost after` yourself, and never change
   PATH to get around the wrapper.
