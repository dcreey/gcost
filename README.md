# gcost

**See what a Google Cloud command will cost before it runs.**

Copying a folder to the cloud can cost a fraction of a cent or $34, and nothing tells you which until the bill arrives. We found out the hard way: one backup of about 685,000 small photos cost us $34, when packing them into a single file first would have cost almost nothing.

gcost shows you the price first, and asks before spending real money. It's made for people, and especially for AI agents, which will happily run an expensive command without knowing it.

- **Prices a command before it runs**, for `gcloud`, `gsutil` and `bq`.
- **Keeps to a budget you set**, such as $5 a day, however many commands your AI agents run.
- **Warns you quickly if a project runs away**, with an optional kill switch.

It's free and open source, runs on your computer, and sends nothing to us.

## What it looks like

```
$ gcost cp -r ./photos gs://my-backup

  Uploads, 1 per file: 685,682 operations × $0.00005  =  $34.28
  Minimum storage: 365 days of archive                =  $0.8158
  Expected total:                                        $35.10

  ! 685,682 small files. Packed into one archive they would be
    1 write ($0.000050) instead of $34.28.

Run it? Expected $35.10, worst case $39.34. [y/N]
```

(Shortened. [See the full bill](docs/commands.md#a-full-bill).)

## Install

With [Go](https://go.dev/dl/) 1.27 or newer:

```sh
go install github.com/dcreey/gcost@latest
```

Or download it for Mac, Linux or Windows from the [releases page](https://github.com/dcreey/gcost/releases), and check the download with `sha256sum -c SHA256SUMS --ignore-missing`. You also need the [Google Cloud CLI](https://cloud.google.com/sdk/docs/install) to run the commands themselves.

## Use it yourself

```sh
gcost cp -r ./photos gs://my-bucket       # show the price, ask, then copy
gcost estimate bq query 'SELECT ...'      # only show the price, never run it
gcost spend                               # what your commands have cost so far
```

The examples use storage and BigQuery. gcost also prices creating machines (including GPUs), disks, clusters, databases (Cloud SQL, Memorystore for Redis, Cloud Spanner), and building images, from 2,867 list prices across 47 Google Cloud regions (VMs in 43 of them). If it doesn't know what something costs, it says so.

[Everything it can price →](docs/commands.md)

## Use it with AI

You set a budget, and your AI agent works as usual. Cheap commands just run. Anything expensive or over budget stops and waits for you, and so does creating something gcost has no price for.

**Claude Code** gets the strongest protection, because gcost checks commands automatically:

1. Copy the `hooks` from [this settings file](integrations/claude-code-settings.json) into `~/.claude/settings.json`.
2. Add your limits to the same file:
   ```json
   "env": { "GCOST_BUDGET": "5/day,20/week", "GCOST_MAX": "1" }
   ```
   That means at most $5 a day and $20 a week, and ask about any single command over $1.
3. Start a new session.
4. Recommended: [add the wrapper](docs/wrapper.md), which also checks commands hidden inside scripts.

**Other AI apps** can ask gcost for prices through MCP, the standard way to give an AI a tool. Add a server that runs `gcost mcp`. These apps have to choose to ask, so also paste in [these instructions](integrations/agent-instructions.md).

This stops accidents and runaway loops. It won't stop an agent that is determined to get around it, so give agents limited access to your account too.

[Set up every AI tool on your computer →](docs/guardrails.md) · [How budgets and approvals work →](docs/budgets.md)

## Get warned fast, and stop a runaway project

gcost checks the commands on your computer. For everything else, such as a busy website, a forgotten machine or a script on another server, there's the **kill switch**: a small service you run in your own Google Cloud account.

Google's budget emails wait for billing figures, which arrive hours late. The kill switch looks at usage every 15 minutes instead. When we tested both with the same upload, the kill switch saw it in **6.5 minutes**, and Google's billing figures first moved after **7 hours 47 minutes**.

It emails you when a project passes half its monthly budget, and says what the money went on. It starts with alerts only. If you turn it on, it can also switch off a project's billing at 100%, which stops everything paid in that project.

To set it up, list your projects and budgets in a small settings file, then run:

```sh
sh killswitch/setup.sh apply --fresh --build
```

It shows you the plan and asks before creating anything. For a handful of projects it fits in Google's free tiers.

[Set up fast alerts, step by step →](docs/alerts.md)

## Good to know

- **It's an estimate.** Your Google Cloud bill is what counts. gcost uses Google's list prices and doesn't know your discounts or how much of your free allowance is left. [How accurate it is →](docs/accuracy.md)
- **It costs almost nothing to use.** It makes a few tiny lookups and never lists your files in the cloud, because Google charges for that. [What it costs →](docs/costs.md)
- **It only covers Google Cloud.** For prices on other clouds, try [OpenCloudCosts](https://pypi.org/project/opencloudcosts/).

## All the docs

| | |
| --- | --- |
| [What it can price](docs/commands.md) | Every command, option and rule |
| [Budgets and approvals](docs/budgets.md) | Limits, the spending record, and who can say yes |
| [Guard every AI agent](docs/guardrails.md) | Claude Code, Claude Desktop, Copilot, Gemini and others |
| [The wrapper](docs/wrapper.md) | Checking each command at the moment it runs |
| [Fast alerts and the kill switch](docs/alerts.md) | Setup, step by step ([full details](killswitch/README.md)) |
| [How late billing is](docs/billing-delay.md) | Our test, and its limits |
| [Accuracy](docs/accuracy.md) | Where prices come from, and what gcost can't know |
| [Costs and speed](docs/costs.md) | What gcost itself uses |
| For contributors | [Design](docs/plan.md), [tests](docs/testing.md), [updating prices](docs/updating.md) |

Made by the [Useful AI Lab](https://usefulailab.org/projects/gcost). MIT licence: see [LICENSE](LICENSE) and [NOTICE](NOTICE).
