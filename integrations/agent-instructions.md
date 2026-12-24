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
