// Command gcost estimates what a `gcloud storage` command will cost before it runs.
//
//	gcost [gcost flags] [gcloud] [storage] <command> [args]   estimate, confirm, then run
//	gcost estimate [gcost flags] <command> [args]             estimate only, never runs
//	gcost update                                              refresh prices
//	gcost mcp                                                 MCP server (stdio) for AI agents
//	gcost hook [--post]                                       Claude Code PreToolUse (PostToolUse) hook
//	gcost spend [--json] [--since DATE] [--clear-pending]     what the ledger says was spent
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

const usage = `gcost: estimate what a gcloud storage command costs before it runs.

Usage:
  gcost [flags] [gcloud] [storage] <command> [args]   estimate, confirm, then run it
  gcost estimate [flags] <command> [args]             estimate only (never runs anything)
  gcost update                                        refresh prices (Catalog API or the published copy)
  gcost mcp                                           MCP server on stdio for AI agents
  gcost hook                                          Claude Code PreToolUse hook (reads the hook's JSON)
  gcost hook --post                                   Claude Code PostToolUse hook: marks what ran
  gcost spend [--json] [--since 2026-12-01]           what gcost let run, against your budget
  gcost spend --clear-pending                         stop counting pending entries over a day old
  gcost version

Flags (before the command):
  --yes, -y                run without asking
  --max-cost USD           run only if the estimate is at most USD; otherwise exit 4 (also GCOST_MAX)
                           compares the expected total, or the worst case when confidence is low
  --json                   print the bill as JSON (to stdout with "estimate", stderr otherwise)
  --dry-run                estimate only, like "gcost estimate"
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

Every command gcost runs is recorded in a local ledger (GCOST_HOME, default the user config
folder's gcost/ledger.jsonl); estimates are not. See "Spending limits" in the README.

Exit codes: gcloud's own when it runs; 2 usage; 3 not confirmed; 4 over --max-cost or the budget;
5 not estimated with --max-cost; 127 gcloud missing.
`

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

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
		return hook.Run(stdin, stdout, stderr)
	case "spend":
		return spend(args[1:], stdout, stderr)
	case "estimate":
		f := app.DefaultFlags()
		rest, err := app.ParseFlags(args[1:], &f)
		if err != nil || len(rest) == 0 {
			fmt.Fprintln(stderr, "gcost estimate:", orUsage(err))
			return exitUsage
		}
		b, _, err := app.Estimate(rest, f, nil)
		if err != nil {
			fmt.Fprintln(stderr, "gcost:", err)
			return exitUsage
		}
		print(b, f.JSON, stdout)
		return 0
	}
	return wrap(args, stdin, stdout, stderr)
}

func orUsage(err error) string {
	if err != nil {
		return err.Error()
	}
	return "give a gcloud storage command, e.g. gcost estimate cp -r ./photos gs://my-bucket"
}

func print(b *estimate.Bill, asJSON bool, w io.Writer) {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", " ")
		_ = enc.Encode(b)
		return
	}
	fmt.Fprint(w, b.Text())
}

// wrap estimates, decides, then runs gcloud with the person's own arguments.
func wrap(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	f := app.DefaultFlags()
	rest, err := app.ParseFlags(args, &f)
	if err != nil || len(rest) == 0 {
		fmt.Fprintln(stderr, "gcost:", orUsage(err))
		return exitUsage
	}
	b, _, err := app.Estimate(rest, f, nil)
	if err != nil {
		fmt.Fprintln(stderr, "gcost:", err)
		return exitUsage
	}
	if f.DryRun {
		print(b, f.JSON, stdout)
		return 0
	}
	if b.Kind == "not-storage" {
		return gcloud(rest, false, stdin, stdout, stderr) // not a storage command: passed through quietly, not counted
	}
	print(b, f.JSON, stderr) // stderr: keep gcloud's stdout clean for pipes

	g := newGuard(b, rest, f, stderr)
	code, approvedOver := g.check(stdin)
	if code != 0 {
		return code // over budget and not approved: nobody is asked anything else
	}
	if approvedOver {
		f.Yes = true // the person just said yes to this command at the over-budget prompt
	}
	switch b.Kind {
	case "trivial":
		return g.run(stdin, stdout)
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
		if b.Confidence == estimate.Low {
			which = "worst case (confidence is low)"
		}
		if limit > f.MaxCost {
			fmt.Fprintf(stderr, "gcost: not run: the %s %s is above the limit of %s.\n", which, estimate.Money(limit), estimate.Money(f.MaxCost))
			return exitOverMax
		}
		return g.run(stdin, stdout)
	}
	if f.Yes {
		return g.run(stdin, stdout)
	}
	q := fmt.Sprintf("Run it? Expected %s, worst case %s.", estimate.Money(b.Expected), estimate.Money(b.Worst))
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
	note     string
	overOK   bool // the person approved going over the budget at the terminal
}

func newGuard(b *estimate.Bill, rest []string, f app.Flags, stderr io.Writer) *guard {
	g := &guard{b: b, rest: rest, stderr: stderr, session: os.Getenv("GCOST_SESSION")}
	g.expected, g.worst, g.note = app.Charge(b)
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
	return ledger.Entry{Source: ledger.Wrapper, State: s, Command: g.canonical(),
		Bucket: app.BucketsIn(words), Expected: g.expected, Worst: g.worst, Session: g.session, Note: g.note}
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
	return ledger.Check(entries, g.limits, g.led.Now(), g.session, g.expected)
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
	if len(g.limits) == 0 {
		return 0, false
	}
	entries, err := g.led.Read()
	if err != nil {
		return g.broken(err), false
	}
	o := g.over(entries)
	if len(o) == 0 {
		return 0, false
	}
	if a, ok := ledger.FindApproval(entries, g.canonical(), g.expected, g.led.Now()); ok {
		fmt.Fprintf(g.stderr, "gcost: over budget, but the person approved this command through gcost mcp (approval %s, until %s).\n", a.ID, a.Expires.Local().Format("15:04"))
		return 0, false // run() uses the approval up
	}
	if ledger.OverBudgetMode() == "deny" || !isTerminal(stdin) {
		return g.refuse(o), false
	}
	fmt.Fprintln(g.stderr, "gcost: OVER BUDGET:")
	for _, x := range o {
		fmt.Fprintln(g.stderr, "  "+x.String())
	}
	fmt.Fprintf(g.stderr, "Go over the budget and run it? Expected %s, worst case %s. [y/N] ", estimate.Money(g.expected), estimate.Money(g.worst))
	var ans string
	fmt.Fscanln(stdin, &ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintln(g.stderr, "gcost: not run.")
		_, _ = g.led.Add(g.entry(ledger.Declined))
		return exitDeclined, false
	}
	g.overOK = true
	g.note = strings.TrimPrefix(g.note+"; over budget, approved by the person at the terminal", "; ")
	return 0, true
}

func (g *guard) canonical() string { return app.Canonical(g.rest) }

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

// run checks the budget again and records the command as pending in one locked step (using up an
// approval if it needs one), runs it, then records how it ended.
func (g *guard) run(stdin io.Reader, stdout io.Writer) int {
	if g.ledErr != nil {
		if code := g.broken(g.ledErr); code != 0 {
			return code
		}
		return gcloud(g.rest, true, stdin, stdout, g.stderr)
	}
	var id string
	var o []ledger.Over
	err := g.led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
		if o = g.over(entries); len(o) > 0 && !g.overOK {
			a, ok := ledger.FindApproval(entries, g.canonical(), g.expected, tx.Now())
			if !ok {
				return nil
			}
			tx.Set(a.ID, ledger.Used, nil, "used by: "+g.canonical())
			g.note = strings.TrimPrefix(g.note+"; over budget, approved by the person (gcost mcp, approval "+a.ID+")", "; ")
		}
		o = nil
		id = tx.Add(g.entry(ledger.Pending)).ID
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
	code := gcloud(g.rest, true, stdin, stdout, g.stderr)
	if id != "" {
		if err := g.led.Finish(id, code); err != nil {
			fmt.Fprintln(g.stderr, "gcost: warning: couldn't record how the command ended:", err)
		}
	}
	return code
}

// confirm asks the person. A no is recorded as declined: it counts toward repetition, never spend.
func (g *guard) confirm(q string, stdin io.Reader, stdout io.Writer) int {
	if !isTerminal(stdin) {
		fmt.Fprintln(g.stderr, "gcost: not run: nobody to ask. Pass --yes, or --max-cost USD (or set GCOST_MAX).")
		return exitDeclined
	}
	fmt.Fprintf(g.stderr, "%s [y/N] ", q)
	var ans string
	fmt.Fscanln(stdin, &ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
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
	if !ok {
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
	asJSON, clear := false, false
	var since *time.Time
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, v, hasV := strings.Cut(a, "=")
		switch name {
		case "--json":
			asJSON = true
		case "--clear-pending":
			clear = true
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
	if clear {
		n, err := led.ClearPending(24 * time.Hour)
		if err != nil {
			fmt.Fprintln(stderr, "gcost spend:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Marked %d pending entries older than a day as unknown; they no longer count.\n", n)
		return 0
	}
	entries, err := led.Read()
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
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", " ")
		_ = enc.Encode(s)
		return 0
	}
	fmt.Fprint(stdout, s.Text(now))
	return 0
}

// gcloudArgs is what gcost passes to gcloud (see app.GcloudArgs).
func gcloudArgs(rest []string, storage bool) []string { return app.GcloudArgs(rest, storage) }

// gcloud runs the person's command.
func gcloud(rest []string, storage bool, stdin io.Reader, stdout, stderr io.Writer) int {
	argv := gcloudArgs(rest, storage)
	cmd := exec.Command(facts.GcloudBin(), argv...)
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
