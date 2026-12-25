package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
)

// held is the bill as JSON, with the hold.
type held struct {
	*estimate.Bill
	HoldID      string     `json:"hold_id,omitempty"`
	HoldExpires *time.Time `json:"hold_expires,omitempty"`
}

// estimateCmd is `gcost estimate`: it prints the bill and places a hold for the command, which
// counts toward the budget until it's confirmed, cancelled or expires. Over the budget it asks the
// person at the terminal, or refuses (exit 4) without one or with GCOST_OVER_BUDGET=deny; then no
// hold is placed. --no-hold (or --dry-run) only estimates and records nothing.
func estimateCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	f := app.DefaultFlags()
	rest, err := app.ParseFlags(args, &f)
	if err != nil || len(rest) == 0 {
		fmt.Fprintln(stderr, "gcost estimate:", orUsage(err))
		return exitUsage
	}
	b, _, err := app.Estimate(rest, f, nil)
	if err != nil {
		fmt.Fprintln(stderr, "gcost:", err)
		return exitUsage
	}
	if f.DryRun || b.Kind == "not-storage" || b.Kind == "free" || b.Kind == "unpriced" {
		print(b, f.JSON, stdout)
		return 0
	}
	g := newGuard(b, rest, f, stderr)
	g.src = ledger.CLI
	if g.ledErr != nil {
		if code := g.broken(g.ledErr); code != 0 {
			return code
		}
		print(b, f.JSON, stdout)
		return 0
	}
	entries, err := g.led.Read()
	if err != nil {
		if code := g.broken(err); code != 0 {
			return code
		}
		print(b, f.JSON, stdout)
		return 0
	}
	if !f.JSON {
		print(b, false, stdout)
	}
	if n := ledger.UnconfirmedCount(entries, g.led.Now(), g.session, ledger.CLI); n >= ledger.UnconfirmedLimit {
		fmt.Fprintf(stderr, "gcost: warning: %d holds expired unconfirmed in the last 24 hours. After running a command, run `gcost confirmed <hold> --exit $?`; if you don't run it, `gcost cancel <hold>`.\n", n)
	}
	refused := func(code int) int {
		if f.JSON {
			print(b, true, stdout) // the bill, with no hold_id
		}
		return code
	}
	if o := g.over(entries); len(o) > 0 {
		if ledger.OverBudgetMode() == "deny" || !isTerminal(stdin) {
			return refused(g.refuse(o))
		}
		if code := g.askOver(o, stdin, "place a hold for it"); code != 0 {
			return refused(code)
		}
	}
	e := g.entry(ledger.Held)
	h, o, err := g.led.PlaceHold(e, g.limits, g.overOK)
	if err != nil {
		if code := g.broken(err); code != 0 {
			return code
		}
	}
	if len(o) > 0 {
		return refused(g.refuse(o)) // another process took what was left in the meantime
	}
	if f.JSON {
		out := held{Bill: b}
		if h.ID != "" {
			out.HoldID, out.HoldExpires = h.ID, h.Expires
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", " ")
		_ = enc.Encode(out)
		return 0
	}
	if h.ID != "" {
		fmt.Fprintf(stdout, "\ngcost: hold %s (%s counts toward your budget until it's confirmed, cancelled, or expires at %s)\n",
			h.ID, estimate.Money(h.Expected), h.Expires.Local().Format("15:04"))
		fmt.Fprintf(stdout, "After running it:   gcost confirmed %s --exit $?\nIf you don't run it: gcost cancel %s\n", h.ID, h.ID)
	}
	return 0
}

// askOver asks the person at the terminal to go over the budget. A no is recorded as declined.
func (g *guard) askOver(o []ledger.Over, stdin io.Reader, what string) int {
	fmt.Fprintln(g.stderr, "gcost: OVER BUDGET:")
	for _, x := range o {
		fmt.Fprintln(g.stderr, "  "+x.String())
	}
	fmt.Fprintf(g.stderr, "Go over the budget and %s? Expected %s, worst case %s. [y/N] ", what, estimate.Money(g.expected), estimate.Money(g.worst))
	var ans string
	fmt.Fscanln(stdin, &ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintln(g.stderr, "gcost: not run.")
		_, _ = g.led.Add(g.entry(ledger.Declined))
		return exitDeclined
	}
	g.overOK = true
	g.note = strings.TrimPrefix(g.note+"; over budget, approved by the person at the terminal", "; ")
	return 0
}

// confirmed is `gcost confirmed <hold> [--exit N] [--command "..."]`.
func confirmed(args []string, stdout, stderr io.Writer) int {
	var id, command string
	var exit *int
	for i := 0; i < len(args); i++ {
		name, v, hasV := strings.Cut(args[i], "=")
		switch {
		case name == "--exit" || name == "--command":
			if !hasV {
				if i+1 >= len(args) {
					fmt.Fprintf(stderr, "gcost confirmed: %s needs a value\n", name)
					return exitUsage
				}
				i++
				v = args[i]
			}
			if name == "--command" {
				command = v
				break
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				fmt.Fprintln(stderr, "gcost confirmed: --exit needs the command's exit code, e.g. --exit $?")
				return exitUsage
			}
			exit = &n
		case strings.HasPrefix(name, "-") || id != "":
			fmt.Fprintf(stderr, "gcost confirmed: unexpected %q\n", args[i])
			return exitUsage
		default:
			id = args[i]
		}
	}
	if id == "" {
		fmt.Fprintln(stderr, "gcost confirmed: give the hold id that gcost estimate printed: gcost confirmed <hold> --exit $?")
		return exitUsage
	}
	led, err := ledger.Open()
	if err != nil {
		fmt.Fprintln(stderr, "gcost confirmed:", err)
		return 1
	}
	if command != "" {
		command = canonicalCommand(command)
	}
	e, done, warning, err := led.Confirm(id, exit, command)
	if warning != "" {
		fmt.Fprintln(stderr, "gcost: warning: "+warning+".")
	}
	switch {
	case errors.Is(err, ledger.ErrUnknownHold):
		fmt.Fprintf(stderr, "gcost confirmed: no hold %q in the ledger (%s). Check the id gcost estimate printed.\n", id, led.Path)
		return 1
	case errors.Is(err, ledger.ErrExpiredHold):
		fmt.Fprintf(stderr, "gcost confirmed: hold %s had expired (holds last %s; GCOST_HOLD_TTL). Recorded as %s anyway, so what ran is counted. Confirm right after the command ends.\n", id, ledger.HoldTTL(), e.State)
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "gcost confirmed:", err)
		return 1
	case !done && e.State == ledger.Cancelled:
		fmt.Fprintf(stderr, "gcost confirmed: hold %s was cancelled; nothing recorded. If the command did run, estimate it again and confirm the new hold.\n", id)
		return 1
	case !done:
		fmt.Fprintf(stdout, "gcost: hold %s was already confirmed (%s); nothing changed.\n", id, e.State)
		return 0
	}
	fmt.Fprintf(stdout, "gcost: hold %s confirmed: %s, %s counted.\n", id, e.State, estimate.Money(e.Expected))
	return 0
}

// canonicalCommand names a command the way the ledger does, whether it's written as gcloud
// storage ..., gcost ... or gcost estimate ....
func canonicalCommand(s string) string {
	w := strings.Fields(s)
	if c := parse.Commands(s); len(c) == 1 {
		w = c[0] // unquoted, as the shell would pass it
	}
	if len(w) > 0 && (w[0] == "gcost" || strings.HasSuffix(w[0], "/gcost")) {
		w = w[1:]
		if len(w) > 0 && w[0] == "estimate" {
			w = w[1:]
		}
		f := app.DefaultFlags()
		if rest, err := app.ParseFlags(w, &f); err == nil {
			w = rest // gcost's own flags (--yes, --max-cost ...) aren't part of the command
		}
	}
	return app.Canonical(w)
}

// cancel is `gcost cancel <hold>`.
func cancel(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "gcost cancel: give one hold id: gcost cancel <hold>")
		return exitUsage
	}
	led, err := ledger.Open()
	if err != nil {
		fmt.Fprintln(stderr, "gcost cancel:", err)
		return 1
	}
	e, err := led.Cancel(args[0])
	switch {
	case errors.Is(err, ledger.ErrUnknownHold):
		fmt.Fprintf(stderr, "gcost cancel: no hold %q in the ledger (%s).\n", args[0], led.Path)
		return 1
	case errors.Is(err, ledger.ErrConfirmed):
		fmt.Fprintf(stderr, "gcost cancel: hold %s was already confirmed (%s): the command ran, so it stays counted.\n", args[0], e.State)
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "gcost cancel:", err)
		return 1
	}
	fmt.Fprintf(stdout, "gcost: hold %s released; it no longer counts.\n", args[0])
	return 0
}
