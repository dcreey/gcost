<!-- Paste into CLAUDE.md, AGENTS.md, .cursorrules or any agent's instructions. -->
## Cloud Storage costs

Every write, read, list and early delete in Google Cloud Storage is billed. Before running any
`gcloud storage` command that touches more than a few files:

1. Estimate it: `gcost estimate <the same arguments>` (or the `estimate_gcloud_storage_cost` MCP tool).
   It never runs the command and never lists a bucket.
2. If the expected total is over $1, or confidence is low and the worst case is over $1, stop and
   show the person the bill. Don't run it until they say yes.
3. Run it through gcost with a ceiling: `gcost --max-cost 1 <the same arguments>`. Exit code 4
   means it was over the ceiling and nothing ran.
4. Never list a bucket (`ls -r`, `du`, a full `rsync`) to find out what's in it; listing is billed.
   Keep a local manifest of what was uploaded instead, and pack many small files into one archive.
5. Never retry a costly command "to see if it works"; test on a few files first.
6. Before planning many commands, check what's left of the person's budget: `gcost spend` (or the
   `gcost_spend_status` MCP tool with the batch's expected cost). Don't run cloud commands one file
   at a time in a loop: one recursive `gcloud storage cp -r` or `rsync -r` is far cheaper.
7. If gcost says a command would go over the budget (`needs_approval`, an over-budget prompt, or
   exit code 4), stop and ask the person. Only they can approve it. Never change `GCOST_BUDGET`,
   `GCOST_HOME` or gcost's settings yourself, and never pass `--yes` hoping to skip it (it won't).
