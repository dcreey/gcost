# The wrapper: check every gcloud call as it runs

[Back to the README](../README.md)

Small scripts named `gcloud`, `gsutil` and `bq` that sit in front of the real tools. Each one asks gcost first, runs the real tool, then records how it ended. An AI agent uses `gcloud` as normal and gets checked each time, including in most scripts ([what it can't see](#turn-it-on-for-claude-code-only)).

**To set it up:** run the [snippet that makes the scripts](#make-the-scripts), then [turn it on for Claude Code](#turn-it-on-for-claude-code-only).

## Why it's needed, and how it works

The Claude Code hook sees a whole Bash line before any of it runs. So it can't price a line that makes files and then uploads them (`make-10M-files && gcloud storage cp -r files gs://b/`). And if `files` already holds 3 files, the hook prices 3. The wrapper closes that gap. It puts gcost in front of every `gcloud`, `gsutil` and `bq` call, at the moment the call runs.

The wrapper is small sh scripts, `gcloud`, `gsutil` and (where it's installed) `bq`, in `wrapper/bin` inside gcost's folder (`~/Library/Application Support/gcost` on macOS, `~/.config/gcost` on Linux, or `$GCOST_HOME`). Each runs gcost before the real tool and after it, and runs the tool itself. Here is the `gcloud` one, as made on a Mac with Homebrew:

```sh
#!/bin/sh
real='/opt/homebrew/bin/gcloud'
id=$(gcost before "${0##*/}" "$@") || exit   # stopped: over budget, or waiting for the person
[ -n "$id" ] || exec "$real" "$@"           # not a storage command: straight to the real tool
trap : INT TERM                             # Ctrl-C stops the tool, not this: the end is still recorded
"$real" "$@"; code=$?
gcost after "$id" "$code"
exit "$code"
```

## Make the scripts

This makes them with the real tools' paths found now (macOS; on Linux, set `D="$HOME/.config/gcost/wrapper/bin"`). Run it before the folder is on `PATH`; it refuses a path that is itself a wrapper script:

```sh
D="$HOME/Library/Application Support/gcost/wrapper/bin"
mkdir -p "$D"
for t in gcloud gsutil bq; do
  real=$(command -v "$t") || { echo "no $t on PATH" >&2; continue; }
  if grep -qs 'gcost before' "$real"; then echo "$real is a gcost wrapper: take $D off PATH first" >&2; continue; fi
  { printf '#!/bin/sh\nreal=%s\n' "'$real'"; cat <<'EOF'; } > "$D/$t"
id=$(gcost before "${0##*/}" "$@") || exit   # stopped: over budget, or waiting for the person
[ -n "$id" ] || exec "$real" "$@"           # not a storage command: straight to the real tool
trap : INT TERM                             # Ctrl-C stops the tool, not this: the end is still recorded
"$real" "$@"; code=$?
gcost after "$id" "$code"
exit "$code"
EOF
  chmod +x "$D/$t"
done
```

`gcost` must be on `PATH`: if it's missing, or fails, the script stops and the tool never starts. Run the snippet again after moving the Cloud SDK. To remove the wrapper, delete the folder.

## What happens on each call

**A free command** (`gcloud config list`, `gcloud auth login`, `gsutil version`): `gcost before` prints nothing, and the script `exec`s the real tool, which keeps the same arguments, environment, terminal, stdin, signals and exit code. Interactive commands work as usual. The wrapper adds a few milliseconds per call, the time sh and gcost take to start.

**A command that can cost money:** `gcost before` prices it with the real arguments and the files on disk at that moment, after the shell has expanded variables, `$(...)` and globs and applied any `cd`. It checks `GCOST_MAX` (default $1, as in the hook) and the budget, and places a hold, in one locked step. It prints only the hold's id on stdout, never reads stdin (so `cat x | gcloud storage cp - gs://b/x` works), and never runs the tool. Then the script runs the tool, and `gcost after <id> <exit code>` records how it ended. The script exits with the tool's own code, whatever `gcost after` does.

In a loop, each call is checked against what has been spent so far, so the budget stops the loop part way. Common `gsutil` commands (`cp`, `mv`, `rm`, `ls`, `du`, `cat`, `rsync`) are priced as their `gcloud storage` equivalents; other `gsutil` commands count as not estimated. A priced command that goes ahead prints one line to stderr, `gcost: gcloud: expected $0.0100, worst $0.0110.` (`GCOST_QUIET=1` turns it off).

**Stopping it.**
- **Ctrl-C, or SIGTERM to the whole process group:** the tool gets the signal and stops; the script ignores it, records the tool's exit (130 or 143, counted as failed, since some files may have been written) and exits with it.
- **SIGTERM to the script alone:** the tool keeps running until it finishes; then the script records it and exits.
- **SIGKILL to the script** (it can't be caught): the tool keeps running and `gcost after` never runs. The hold stays open, and a wrapper's open hold keeps counting toward your spend (`gcost spend` lists it as unconfirmed), so nothing is dropped.

## When you have to decide

gcost needs you when a command is over budget or above `GCOST_MAX`, when it can't see an input or can't price the command, and when there's a burst of commands.
- **At a terminal**, gcost shows the bill and asks.
- **Without a terminal** (an agent's shell, a script run by an agent), the tool never starts. `gcost before` exits with code **6**, so the script does too, and prints:
  - the command as the shell expanded it, and how gcost priced it
  - the expected and worst cost
  - the reason
  - a request id

**Approval, step by step:**

1. The agent runs `gcloud storage cp -r files gs://b/`. It's over budget, so nothing runs. gcost prints the costs, the reason and `gcost approve 3f9a1c`.
2. The agent tells you what it wants to run and why. It can't approve the request itself.
3. In your own terminal, you run `gcost approve 3f9a1c`. gcost shows the command, the expected and worst cost, the number of local files and the reason, and asks you on your terminal (`/dev/tty`). If you say yes, it places an approved hold for that exact command, which counts toward your spend at once. `gcost approve` with no id lists the waiting requests (requests last an hour).
4. The agent runs the same command again within 15 minutes. It runs once. A second run needs a new approval.
5. If the command has grown since you approved it (it would cost more or upload more files), the approval doesn't cover it, and gcost asks again.

No flag, environment variable or gcost command lets an agent approve its own request:
- `gcost approve` refuses without a terminal.
- It refuses in an agent's shell (it checks `CLAUDECODE`, `CLAUDE_CODE_ENTRYPOINT` and similar variables). So does every gcost prompt: in an agent's shell there is never a terminal to answer, even a pseudo-terminal.
- The Claude Code hook asks you about any Bash line that runs `gcost approve`.
- `--yes` and `gcost estimate` don't override the budget.

An approval given through the MCP server's elicitation question also counts, as before. If an agent ran `gcost estimate` first, the approved hold is the one used and the estimate's hold is released, so the command counts once.

## Details

**Flags gcost doesn't know.** A flag gcost doesn't know never swallows the next `-r` or other flag. Followed by a plain word, it may or may not take that word as its value, which changes what gets uploaded, so gcost treats the cost as unknown and asks.

**Counting local files has a limit.** gcost stops counting after 1,000,000 entries or 2 seconds (set a lower count with `GCOST_MAX_LOCAL_FILES`). Past either limit, the number of files is unknown. gcost never lets the command through at the partial count: it asks, or refuses without a terminal, and says the worst case it shows is not a bound.

**If gcost can't price a command that may cost money, or can't record its hold,** the command doesn't run.

**No loops back into itself.** When gcost runs gcloud or bq itself (its bucket lookups, its access token, its dry runs, and the command under `gcost cp`), it uses `GCOST_GCLOUD` or `GCOST_BQ` if set, or else the first one on `PATH` that isn't one of the wrapper's scripts (they're recognised by `gcost before` in their first lines). One that names a script is refused.

**What gcost itself runs.** Only these, all free reads, from one allow-list (`internal/realbin/allow.go`) that refuses anything else: `gcloud storage buckets describe`, `gcloud storage objects describe`, `gcloud auth print-access-token`, and `bq query --dry_run` with only the flags that say how to read a query and where it runs. Never a listing, never a command that creates or changes anything.

## Turn it on for Claude Code only

Claude Code runs the file named by `CLAUDE_ENV_FILE` before each Bash command. A SessionStart hook can add a line to that file. `gcost hook --session-start` does exactly that, and nothing outside Claude Code's shell changes. Your own terminal keeps the real gcloud. Add it next to the other hooks in `~/.claude/settings.json` (the full block is in [`integrations/claude-code-settings.json`](../integrations/claude-code-settings.json)):

```json
"SessionStart": [{ "hooks": [{ "type": "command", "command": "gcost hook --session-start", "timeout": 10 }] }]
```

Make the scripts once, then start a new session. For each session, the hook adds one line to the env file. Each time Claude's shell runs that line, it:
- puts the wrapper's folder first on `PATH`, unless it's already first;
- checks that `command -v gcloud` and `command -v gsutil` are the scripts, not an alias, a function or another folder. Only then does it mark the session in gcost's `wrapper/sessions` folder; otherwise it removes the mark. The mark tells the PreToolUse hook the wrapper is really in front. Before the first Bash command has run it, the hook prices commands as before: at worst the first command is counted twice, never zero times.

Claude Code's own guards that sit first on `PATH`, such as its `rm` guard, are untouched: they take other names. If the scripts aren't there, the session hook does nothing.

**The hook and the wrapper together.** In a session the wrapper covers, the PreToolUse hook doesn't price or hold `gcloud` calls itself: the wrapper does, so nothing is counted twice. The hook asks you about ways around the wrapper, and prices the calls the wrapper won't see:
- `gcloud` or `gsutil` run by a full path
- `gcost` run with `--yes` or `--max-cost`
- a change to `PATH` in the line (`PATH=...`, `export PATH`)
- `env -i` or `env -u`
- `command -p`
- `sudo`, `doas` or `su`
- `hash -p`, or an alias or function named gcloud
- touching the wrapper's folder
- running the Cloud SDK's own files
- calling Cloud Storage without gcloud: `storage.googleapis.com`, or `google.cloud` in a Python one-liner

In every session, with or without the wrapper, it also asks about `gcost approve`, about `gcost before` or `gcost after` run by hand (they could hold a command that never runs, or settle one as if it had ended), about changes to `GCOST_*` settings in the line, and about anything that touches gcost's ledger. If the scripts are missing, the hook prices commands as before.

**What the wrapper can't see.**
- **Google's client libraries and direct API calls** (Python, Go, Node, `curl` to the JSON API) never run gcloud.
- **A script that calls gcloud by its full path, or sets its own `PATH`.** The hook sees only the line that starts the script, not what's inside it.
- **A program that clears its environment.**
- **Other machines:** CI runners, Cloud Shell, servers.
- **An agent that sets out to get around it.** gcost runs as your user, so a determined agent can edit gcost's files, use a pseudo-terminal with the agent variables unset to answer `gcost approve`, or write and run a script that does any of the above. The hook asks about the plain forms of these, and Claude Code's `Edit(...)` deny rules ([`guardrails.md`](guardrails.md)) block editing the folder through its file tools. A separate OS user, least-privilege credentials, and the [billing kill switch](../killswitch/README.md) are what stop the rest.
