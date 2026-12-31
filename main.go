// Command gcost estimates what a Google Cloud command will cost before it runs.
//
//	gcost [gcost flags] [gcloud] [storage] <command> [args]   estimate, confirm, then run
//	gcost estimate [gcost flags] <command> [args]             estimate and place a hold, never runs
//	gcost confirmed <hold> [--exit N] [--command "..."]       the held command ran
//	gcost cancel <hold>                                       release a hold
//	gcost update                                              refresh prices
//	gcost mcp                                                 MCP server (stdio) for AI agents
//	gcost hook [--post]                                       Claude Code PreToolUse (PostToolUse) hook
//	gcost spend [--json] [--since DATE]                       what the ledger says was spent
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/hook"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/mcp"
)

// Exit codes. A command that runs returns gcloud's own exit code.
const (
	exitUsage        = 2
	exitDeclined     = 3 // the person said no, or nobody could be asked and --yes/--max-cost wasn't given
	exitOverMax      = 4 // the estimate is above --max-cost / GCOST_MAX, or would break GCOST_BUDGET
	exitNotEstimated = 5 // gcost couldn't price it and --max-cost was set without --yes
	exitNoGcloud     = 127
)

const usage = `gcost: estimate what a Google Cloud command costs before it runs.

Usage:
  gcost [flags] [gcloud] [storage] <command> [args]   estimate, confirm, then run it
  gcost estimate [flags] <command> [args]             estimate it and place a hold (never runs anything)
  gcost estimate --no-hold <command> [args]           estimate only: records nothing
  gcost confirmed <hold> [--exit N] [--command "..."] the held command ran (exit N; default 0)
  gcost cancel <hold>                                 release a hold: the command won't run
  gcost update                                        refresh prices (Catalog API or the published copy)
  gcost mcp                                           MCP server on stdio for AI agents
  gcost hook                                          Claude Code PreToolUse hook (reads the hook's JSON)
  gcost hook --post                                   Claude Code PostToolUse hook: marks what ran
  gcost spend [--json] [--since 2026-12-01]           what gcost let run, against your budget
  gcost approve [<id>]                                approve a request the wrapper recorded (the person, at a terminal)
  gcost before gcloud|gsutil|bq ARGS                  the PATH wrapper's scripts: price, hold, print the hold id
  gcost after <hold> <exit code>                      the PATH wrapper's scripts: record how it ended
  gcost version

Flags (before the command):
  --yes, -y                run without asking
  --max-cost USD           run only if the estimate is at most USD; otherwise exit 4 (also GCOST_MAX)
                           compares the expected total, or the worst case when confidence is low
  --json                   print the bill as JSON (to stdout with "estimate", stderr otherwise)
  --dry-run, --no-hold     estimate only: runs nothing, records nothing
  --budget LIMITS          spending limits such as 5/day,20/week,50/month (also GCOST_BUDGET);
                           added to GCOST_BUDGET's, so it can only make them stricter
  --class CLASS            the bucket's storage class, if gcost can't read it
  --location LOC           the bucket's location (us-central1, us, nam4, ...)
  --location-type TYPE     region, dual-region or multi-region
  --objects N, --bytes N   the bucket's object count and total size, if gcost can't read them
  --local-files N, --local-bytes N   pretend the local source holds N files of this total size
  --soft-delete-days N     the bucket's soft-delete retention
  --egress DEST            where downloads go: worldwide (default), apac, china, australia, gcp
  --offline                make no lookups at all (no gcloud, no Cloud Monitoring)
  --cache-ttl TTL          reuse gcost's own lookups this long (24h default, also GCOST_CACHE_TTL; 0: off)
  --refresh                look up again now, ignoring the cache

Every command gcost runs is recorded in a local ledger (GCOST_HOME, default the user config
folder's gcost/ledger.jsonl). "gcost estimate" places a hold: it counts toward the budget at
once, until "gcost confirmed <hold> --exit $?" records how the command ended, "gcost cancel
<hold>" releases it, or it expires unconfirmed after 15 minutes (GCOST_HOLD_TTL). See
docs/budgets.md. "gcost cache clear" forgets the cached lookups.

Exit codes: gcloud's own when it runs; 2 usage; 3 not confirmed; 4 over --max-cost or the budget;
5 not estimated with --max-cost; 6 needs the person's approval (the wrapper, with no terminal);
127 gcloud missing.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "gcost", app.Version)
		return 0
	case "update":
		return update(stdout, stderr)
	case "mcp":
		if err := mcp.Serve(stdin, stdout); err != nil {
			fmt.Fprintln(stderr, "gcost mcp:", err)
			return 1
		}
		return 0
	case "hook":
		if len(args) > 1 && args[1] == "--post" {
			return hook.Post(stdin, stdout, stderr)
		}
		if len(args) > 1 && args[1] == "--session-start" {
			return hook.SessionStart(stdin, stdout, stderr)
		}
		return hook.Run(stdin, stdout, stderr)
	case "spend":
		return spend(args[1:], stdout, stderr)
	case "estimate":
		return estimateCmd(args[1:], stdin, stdout, stderr)
	case "confirmed", "confirm":
		return confirmed(args[1:], stdout, stderr)
	case "cancel":
		return cancel(args[1:], stdout, stderr)
	case "approve":
		return approve(args[1:], stdin, stdout, stderr)
	case "gone":
		return gone(args[1:], stdin, stdout, stderr)
	case "before":
		return wrap(args[1:], true, tty(stderr), stdout, stderr) // from a PATH wrapper script: the args are gcloud's or gsutil's own
	case "after":
		return after(args[1:], stderr)
	case "cache":
		if len(args) != 2 || args[1] != "clear" {
			fmt.Fprintln(stderr, "usage: gcost cache clear")
			return exitUsage
		}
		dir, err := app.CacheDir()
		if err == nil {
			var n int
			if n, err = facts.ClearCache(dir); err == nil {
				fmt.Fprintf(stdout, "Cleared %d cached lookups from %s.\n", n, dir)
				return 0
			}
		}
		fmt.Fprintln(stderr, "gcost cache clear:", err)
		return 1
	}
	return wrap(args, false, stdin, stdout, stderr)
}

func orUsage(err error) string {
	if err != nil {
		return err.Error()
	}
	return "give a command, e.g. gcost estimate cp -r ./photos gs://my-bucket"
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
}

func readYes(r io.Reader) bool {
	var ans string
	fmt.Fscanln(r, &ans)
	a := strings.ToLower(strings.TrimSpace(ans))
	return a == "y" || a == "yes"
}

func print(b *estimate.Bill, asJSON bool, w io.Writer) {
	if asJSON {
		writeJSON(w, b)
		return
	}
	fmt.Fprint(w, b.Text())
}

// wrap estimates, decides, then runs gcloud with the person's own arguments.
//
// With shim (`gcost before gcloud|gsutil ARGS`, from the PATH wrapper's scripts) the arguments
// are the tool's own, and gcost never runs it: it prints the hold's id on stdout for the script,
// which runs the tool and then `gcost after <id> <exit code>`. A command that isn't storage prints
// nothing. GCOST_MAX defaults to $1, as in the hook. Whatever needs the person is asked on the
// terminal (stdin is left for the tool); without one it exits 6 and records a request for
// `gcost approve`. A storage command never exits 0 without an id.
func wrap(args []string, shim bool, stdin io.Reader, stdout, stderr io.Writer) int {
	f := app.DefaultFlags()
	var rest []string
	var err error
	if shim {
		if len(args) == 0 || args[0] != "gcloud" && args[0] != "gsutil" && args[0] != "bq" {
			fmt.Fprintln(stderr, "usage: gcost before gcloud|gsutil|bq ARGS (from the PATH wrapper's scripts)")
			return exitUsage
		}
		var storage bool
		if rest, storage = shimArgs(args[0], args[1:]); !storage {
			return 0
		}
		if f.MaxCost < 0 {
			f.MaxCost = 1
		}
	} else if rest, err = app.ParseFlags(args, &f); err != nil || len(rest) == 0 {
		fmt.Fprintln(stderr, "gcost:", orUsage(err))
		return exitUsage
	}
	b, _, err := app.Estimate(rest, f, nil)
	if err != nil && shim {
		b = &estimate.Bill{Command: strings.Join(rest, " "), Kind: "not-estimated", Reason: err.Error(), Currency: "USD"}
	} else if err != nil {
		fmt.Fprintln(stderr, "gcost:", err)
		return exitUsage
	}
	if f.DryRun {
		print(b, f.JSON, stdout)
		return 0
	}
	switch {
	case shim && (b.Kind == "not-storage" || b.Kind == "free"):
		return 0
	case shim && b.Kind == "unpriced":
		fmt.Fprintf(stderr, "gcost: %s; it runs, and isn't counted.\n", b.Reason)
		return 0
	case b.Kind == "not-storage" || !shim && app.IsResource(rest) && (b.Kind == "free" || b.Kind == "unpriced"):
		return gcloud(rest, false, stdin, stdout, stderr) // passed through quietly, not counted
	case !shim && (app.IsBQ(rest) || app.IsResource(rest)):
		print(b, f.JSON, stderr)
		fmt.Fprintln(stderr, "gcost: gcost runs this only through the PATH wrapper (gcost before); use gcost estimate to price it.")
		return exitUsage
	}
	g := newGuard(b, rest, f, stderr)
	if shim {
		g.shim, g.out, g.asRun = true, stdout, args[0]+" "+shellJoin(args[1:])
		if b.Local != nil {
			g.files = b.Local.Files
		}
	} else {
		print(b, f.JSON, stderr) // stderr: keep gcloud's stdout clean for pipes
	}

	code, approvedOver := g.check(stdin)
	if code != 0 || g.approved {
		if g.approved {
			return g.run(stdin, stdout) // the person approved exactly this command (gcost approve)
		}
		return code // over budget and not approved: nobody is asked anything else
	}
	if approvedOver {
		f.Yes = true // the person just said yes to this command at the over-budget prompt
	}
	unbounded := len(b.Unresolved) > 0 && b.Local != nil && b.Local.Truncated // the count stopped: never pass at it
	switch {
	case b.Kind == "trivial":
		return g.run(stdin, stdout)
	case shim && b.Kind == "not-estimated":
		return g.ask("gcost can't estimate it ("+b.Reason+").", stdin, stdout)
	case shim && len(b.Unresolved) > 0:
		return g.ask(fmt.Sprintf("%s, so the cost is unknown: worst case %s.", b.UnresolvedText(), estimate.Money(b.Worst)), stdin, stdout)
	case shim && b.Limit() > f.MaxCost:
		return g.ask(fmt.Sprintf("it may cost more than %s (GCOST_MAX): expected %s, worst %s.", estimate.Money(f.MaxCost), estimate.Money(b.Expected), estimate.Money(b.Worst)), stdin, stdout)
	case shim:
		if os.Getenv("GCOST_QUIET") == "" {
			fmt.Fprintf(stderr, "gcost: %s: expected %s, worst %s.\n", args[0], estimate.Money(g.expected), estimate.Money(g.worst))
			if b.Running != "" {
				fmt.Fprintf(stderr, "gcost: it then runs at %s, counted until it's deleted through gcost.\n", b.Running)
			}
		}
		if g.led != nil {
			if es, err := g.led.Read(); err == nil {
				if n := savesNote(b, es, g.led.Now()); n != "" {
					fmt.Fprintln(stderr, n)
				}
			}
		}
		return g.run(stdin, stdout)
	}
	switch b.Kind {
	case "not-estimated":
		if f.Yes {
			return g.run(stdin, stdout)
		}
		if f.MaxCost >= 0 {
			fmt.Fprintln(stderr, "gcost: not run: gcost can't estimate this, and --max-cost needs an estimate. Add --yes to run it anyway.")
			return exitNotEstimated
		}
		return g.confirm("gcost can't estimate this command. Run it anyway?", stdin, stdout)
	}
	if f.MaxCost >= 0 {
		limit := b.Limit()
		which := "expected total"
		switch {
		case len(b.Unresolved) > 0:
			which = "worst case (" + b.UnresolvedText() + ")"
		case b.GateOnWorst():
			which = "worst case (confidence is low)"
			if b.Confidence != estimate.Low {
				which = "worst case (gcost couldn't count part of it)"
			}
		}
		if limit > f.MaxCost || unbounded {
			fmt.Fprintf(stderr, "gcost: not run: the %s %s is above the limit of %s, or not a bound.\n", which, estimate.Money(limit), estimate.Money(f.MaxCost))
			return exitOverMax
		}
		return g.run(stdin, stdout)
	}
	if f.Yes && !unbounded {
		return g.run(stdin, stdout)
	}
	q := fmt.Sprintf("Run it? Expected %s, worst case %s.", estimate.Money(b.Expected), estimate.Money(b.Worst))
	if len(b.Unresolved) > 0 {
		q = fmt.Sprintf("%s, so the cost is unknown. Run it? Worst case %s.", b.UnresolvedText(), estimate.Money(b.Worst))
	}
	return g.confirm(q, stdin, stdout)
}

// guard checks a command against the budget and records it in the ledger. Every path that runs a
// storage command goes through guard.run, and nothing else records, so estimates never count.
type guard struct {
	b        *estimate.Bill
	rest     []string
	stderr   io.Writer
	led      *ledger.Ledger
	ledErr   error
	limits   []ledger.Limit
	session  string
	expected float64
	worst    float64
	gate     float64 // what the budget is checked against: expected, or worst when it can't be trusted
	note     string
	overOK   bool   // the person approved going over the budget at the terminal
	src      string // ledger.Wrapper, or ledger.CLI for gcost estimate
	// The PATH wrapper's gcost before: the same checks, then the hold id, never a run.
	shim     bool      // gcost before: place the hold and print its id, don't run anything
	out      io.Writer // where gcost before prints the id
	asRun    string    // the command as run, for messages
	files    int64     // local files it was priced with
	approved bool      // adopting a hold the person approved with gcost approve
}

func newGuard(b *estimate.Bill, rest []string, f app.Flags, stderr io.Writer) *guard {
	g := &guard{b: b, rest: rest, stderr: stderr, session: os.Getenv("GCOST_SESSION"), src: ledger.Wrapper}
	g.expected, g.worst, g.note = app.Charge(b)
	g.gate = g.expected
	if b.Kind == "estimated" {
		g.gate = max(b.Limit(), g.expected)
	}
	limits, err := ledger.LimitsFromEnv()
	if err != nil {
		g.ledErr = err
	}
	g.limits = append(limits, f.Budget...)
	g.led, err = ledger.Open()
	if err != nil && g.ledErr == nil {
		g.ledErr = err
	}
	return g
}

func (g *guard) entry(s ledger.State) ledger.Entry {
	words := append([]string{"gcloud"}, gcloudArgs(g.rest, true)...)
	return ledger.Entry{Source: g.src, State: s, Command: g.canonical(),
		Bucket: app.BucketsIn(words), Expected: g.expected, Worst: g.worst, Gate: g.gate, Session: g.session, Note: g.note, Files: g.files, Running: app.Running(g.b)}
}

// broken reports a ledger that can't be used. Without a budget gcost runs anyway (it never blocks
// a person because of its own bookkeeping); with one it refuses, because it can't check it.
func (g *guard) broken(err error) int {
	if len(g.limits) == 0 && !strings.HasPrefix(err.Error(), "GCOST_BUDGET") {
		fmt.Fprintln(g.stderr, "gcost: warning: not recorded in the ledger:", err)
		return 0
	}
	fmt.Fprintln(g.stderr, "gcost: not run: gcost can't check your budget:", err)
	return exitOverMax
}

func (g *guard) over(entries []ledger.Entry) []ledger.Over {
	return ledger.Check(entries, g.limits, g.led.Now(), g.session, g.gate)
}

// check runs before anyone is asked about the command. Within budget it passes. Over budget it
// passes on an approval the person gave through gcost mcp; otherwise it asks the person at the
// terminal (GCOST_OVER_BUDGET=deny refuses instead). Without a terminal it refuses, --yes or not:
// only a person can approve going over. It returns an exit code (0 to go on), and whether the
// person approved the command at the over-budget prompt.
func (g *guard) check(stdin io.Reader) (int, bool) {
	if g.ledErr != nil {
		return g.broken(g.ledErr), false
	}
	entries, err := g.led.Read()
	if err != nil {
		return g.broken(err), false
	}
	if h, ok := ledger.FindAdoptable(entries, g.canonical(), g.expected, g.worst, g.led.Now()); ok {
		g.approved = h.OverOK
		fmt.Fprintf(g.stderr, "gcost: using hold %s, placed by gcost %s (already counted).\n", h.ID, map[string]string{ledger.MCP: "mcp", ledger.CLI: "estimate or approve"}[h.Source])
		return 0, false // run() takes the hold over
	}
	if g.shim && !isTerminal(stdin) {
		if bu := ledger.BurstFromEnv(); bu.N > 0 {
			if n, _ := ledger.BurstCount(entries, bu, g.led.Now()); n+1 > bu.N {
				return g.request(fmt.Sprintf("%d cloud storage commands in the last %s, more than GCOST_BURST=%s: an agent may be running them one at a time.", n, bu.Window, bu)), false
			}
		}
	}
	if len(g.limits) == 0 {
		return 0, false
	}
	o := g.over(entries)
	if len(o) == 0 {
		return 0, false
	}
	if g.shim && ledger.OverBudgetMode() != "deny" && !isTerminal(stdin) {
		var lines []string
		for _, x := range o {
			lines = append(lines, x.String())
		}
		return g.request("it goes over your budget: " + strings.Join(lines, "; ") + "."), false
	}
	if ledger.OverBudgetMode() == "deny" || !isTerminal(stdin) {
		return g.refuse(o), false
	}
	if code := g.askOver(o, stdin, "run it"); code != 0 {
		return code, false
	}
	return 0, true
}

func (g *guard) canonical() string { return app.Key(g.rest, g.b) }

func (g *guard) refuse(o []ledger.Over) int {
	fmt.Fprintln(g.stderr, "gcost: not run: over budget:")
	for _, x := range o {
		fmt.Fprintln(g.stderr, "  "+x.String())
	}
	if ledger.OverBudgetMode() == "deny" {
		fmt.Fprintln(g.stderr, "GCOST_OVER_BUDGET=deny: going over isn't offered.")
	} else {
		fmt.Fprintln(g.stderr, "Only a person can approve going over: run it in a terminal, or approve it when an agent asks through gcost mcp. --yes doesn't approve it.")
	}
	fmt.Fprintln(g.stderr, ledger.RaiseHint)
	return exitOverMax
}

// run places a hold (checking the budget again in the same locked step), runs the command, then
// confirms the hold with its exit code: hold, run, confirm in one process. A live hold the MCP
// server or gcost estimate placed for the same command is taken over instead, so it isn't counted
// twice.
func (g *guard) run(stdin io.Reader, stdout io.Writer) int {
	if g.shim && g.ledErr != nil {
		fmt.Fprintln(g.stderr, "gcost: not run: gcost can't record it:", g.ledErr)
		return 1 // a storage command never goes on without a hold
	}
	if g.ledErr != nil {
		if code := g.broken(g.ledErr); code != 0 {
			return code
		}
		return g.exec(stdin, stdout, func(int) {})
	}
	var id string
	var o []ledger.Over
	err := g.led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
		if h, ok := ledger.FindAdoptable(entries, g.canonical(), g.expected, g.worst, tx.Now()); ok {
			tx.Adopt(h.ID, "wrapper", g.session, "")
			id = h.ID
			return nil
		}
		if o = g.over(entries); len(o) > 0 && !g.overOK {
			return nil
		}
		o = nil
		e := g.entry(ledger.Held)
		e.OverOK = g.overOK
		id = tx.Add(e).ID
		return nil
	})
	if err != nil {
		if code := g.broken(err); code != 0 {
			return code
		}
	}
	if len(o) > 0 {
		return g.refuse(o)
	}
	if g.note != "" {
		fmt.Fprintln(g.stderr, "gcost: "+g.note+".")
	}
	if g.shim {
		if err != nil || id == "" {
			fmt.Fprintln(g.stderr, "gcost: not run: no hold was placed.")
			return 1
		}
		fmt.Fprintln(g.out, id)
		return 0
	}
	return g.exec(stdin, stdout, func(code int) {
		if id != "" {
			if err := g.led.Finish(id, code); err != nil {
				fmt.Fprintln(g.stderr, "gcost: warning: couldn't record how the command ended:", err)
			}
		}
	})
}

// exec runs the command and settles it with its exit code: the real tool with the call's own
// arguments for the PATH wrapper, else gcloud with the person's words.
func (g *guard) exec(stdin io.Reader, stdout io.Writer, settle func(int)) int {
	code := gcloud(g.rest, true, stdin, stdout, g.stderr)
	settle(code)
	return code
}

// gcloud runs the person's command.
func gcloud(rest []string, storage bool, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := exec.Command(facts.GcloudBin(), gcloudArgs(rest, storage)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	case errors.Is(err, exec.ErrNotFound):
		fmt.Fprintln(stderr, "gcost: gcloud is not installed or not on PATH (https://cloud.google.com/sdk/docs/install).")
		return exitNoGcloud
	}
	fmt.Fprintln(stderr, "gcost:", err)
	return 1
}

// tty is where gcost before asks the person: the terminal, opened directly, since stdin belongs
// to gcloud and stdout to the script. Only when stderr is a terminal (a person is watching).
func tty(stderr io.Writer) io.Reader {
	if f, ok := stderr.(*os.File); ok && isTerminal(f) {
		if t, err := os.Open("/dev/tty"); err == nil {
			return t
		}
	}
	return strings.NewReader("")
}

// after is `gcost after <id> <exit code>`, from the PATH wrapper's scripts: it settles the hold
// gcost before placed. Quiet when it works.
func after(args []string, stderr io.Writer) int {
	code, err := 0, error(nil)
	if len(args) == 2 {
		code, err = strconv.Atoi(args[1])
	}
	if len(args) != 2 || err != nil {
		fmt.Fprintln(stderr, "usage: gcost after <hold> <exit code>")
		return exitUsage
	}
	led, err := ledger.Open()
	if err == nil {
		_, _, _, err = led.Confirm(args[0], &code, "")
	}
	if err != nil && !errors.Is(err, ledger.ErrExpiredHold) {
		fmt.Fprintln(stderr, "gcost after:", err)
		return 1
	}
	return 0
}

// ask puts a reason to the person: at a terminal with the bill, else as a request (PATH wrapper).
func (g *guard) ask(why string, stdin io.Reader, stdout io.Writer) int {
	if !isTerminal(stdin) {
		return g.request(why)
	}
	print(g.b, false, g.stderr)
	fmt.Fprintln(g.stderr, "gcost: "+why)
	g.overOK = true // a yes at this prompt approves the command, over budget too
	return g.confirm(fmt.Sprintf("Run `%s`?", g.asRun), stdin, stdout)
}

// confirm asks the person. A no is recorded as declined: it counts toward repetition, never spend.
func (g *guard) confirm(q string, stdin io.Reader, stdout io.Writer) int {
	if !isTerminal(stdin) {
		fmt.Fprintln(g.stderr, "gcost: not run: nobody to ask. Pass --yes, or --max-cost USD (or set GCOST_MAX).")
		return exitDeclined
	}
	fmt.Fprintf(g.stderr, "%s [y/N] ", q)
	if !readYes(stdin) {
		fmt.Fprintln(g.stderr, "gcost: not run.")
		if g.ledErr == nil {
			_, _ = g.led.Add(g.entry(ledger.Declined))
		}
		return exitDeclined
	}
	return g.run(stdin, stdout)
}

// isTerminal reports whether there's a person to ask: stdin is a terminal, not merely a
// character device (/dev/null is one too), and the controlling terminal /dev/tty opens. Tests
// replace it.
var isTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || agentEnv() != "" {
		return false
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(st, null) {
		return false
	}
	if runtime.GOOS == "windows" {
		return true // no /dev/tty; a console stdin is a character device
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	tty.Close()
	return true
}

// spend prints what the ledger says was spent.
func spend(args []string, stdout, stderr io.Writer) int {
	asJSON := false
	var since *time.Time
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, v, hasV := strings.Cut(a, "=")
		switch name {
		case "--json":
			asJSON = true
		case "--since":
			if !hasV {
				if i+1 >= len(args) {
					fmt.Fprintln(stderr, "gcost spend: --since needs a date, e.g. 2026-12-01")
					return exitUsage
				}
				i++
				v = args[i]
			}
			t, err := time.ParseInLocation("2006-01-02", v, time.Local)
			if err != nil {
				fmt.Fprintln(stderr, "gcost spend: --since: write the date as 2026-12-01")
				return exitUsage
			}
			since = &t
		default:
			fmt.Fprintf(stderr, "gcost spend: unknown flag %q\n", a)
			return exitUsage
		}
	}
	led, err := ledger.Open()
	if err != nil {
		fmt.Fprintln(stderr, "gcost spend:", err)
		return 1
	}
	entries, err := led.ReadAll()
	if err != nil {
		fmt.Fprintln(stderr, "gcost spend:", err)
		return 1
	}
	limits, err := ledger.LimitsFromEnv()
	if err != nil {
		fmt.Fprintln(stderr, "gcost spend:", err)
	}
	now := led.Now()
	s := ledger.Summarize(led.Path, entries, limits, now, since)
	if asJSON {
		writeJSON(stdout, s)
		return 0
	}
	fmt.Fprint(stdout, s.Text(now))
	return 0
}

// gcloudArgs is what gcost passes to gcloud (see app.GcloudArgs).
func gcloudArgs(rest []string, storage bool) []string { return app.GcloudArgs(rest, storage) }

// update refreshes prices: the Catalog API with a gcloud token (free), else the repo's published copy.
func update(stdout, stderr io.Writer) int {
	client := &http.Client{Timeout: 60 * time.Second}
	var f *catalog.File
	tok, err := catalog.Token()
	if err == nil {
		f, err = catalog.FetchAPI(client, "", tok)
	}
	src := "Cloud Billing Catalog API"
	if err != nil {
		fmt.Fprintln(stderr, "gcost update: Catalog API unavailable ("+firstLine(err.Error())+"); trying the published copy")
		f, err = catalog.FetchPublished(client, catalog.PublishedURL)
		src = catalog.PublishedURL
	}
	if err != nil {
		fmt.Fprintln(stderr, "gcost update: failed:", err, "\ngcost keeps using the prices built into it.")
		return 1
	}
	path := app.UserPricesPath()
	if path == "" {
		fmt.Fprintln(stderr, "gcost update: no config directory to write to")
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintln(stderr, "gcost update:", err)
		return 1
	}
	if err := catalog.WriteFile(path, f); err != nil {
		fmt.Fprintln(stderr, "gcost update:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Updated %d Cloud Storage prices from %s (fetched %s) into %s\n", len(f.SKUs), src, f.Fetched, path)
	return 0
}

func firstLine(s string) string { s, _, _ = strings.Cut(s, "\n"); return s }
