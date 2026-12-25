package main

// The PATH wrapper's parts of gcost: two sh scripts named gcloud and gsutil, first on PATH, run
// `gcost before`, the real tool, then `gcost after` (see wrap). gcost sees each call as it
// happens, with its real arguments and working directory.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/ledger"
)

// exitNeedsApproval: the command needs the person's approval and nobody could be asked (no
// terminal). Nothing ran. `gcost approve <id>` in the person's own terminal approves it once.
const exitNeedsApproval = 6

// request records that the command needs the person, and tells the caller (an agent) how to get
// approval. Nothing runs.
func (g *guard) request(reason string) int {
	fmt.Fprintf(g.stderr, "gcost: not run: this needs the person's approval, and there is no terminal here to ask.\n")
	fmt.Fprintf(g.stderr, "  command:   %s\n", g.asRun)
	if g.asRun != g.canonical() {
		fmt.Fprintf(g.stderr, "  priced as: %s\n", g.canonical())
	}
	if g.b.Kind == "not-estimated" {
		fmt.Fprintf(g.stderr, "  cost:      unknown (%s); counted as %s\n", g.b.Reason, estimate.Money(g.worst))
	} else {
		fmt.Fprintf(g.stderr, "  expected:  %s   worst case: %s\n", estimate.Money(g.b.Expected), estimate.Money(g.b.Worst))
	}
	fmt.Fprintf(g.stderr, "  why:       %s\n", reason)
	if g.ledErr != nil {
		fmt.Fprintln(g.stderr, "gcost can't record a request (", g.ledErr, "): run the command yourself in a terminal.")
		return exitNeedsApproval
	}
	var id string
	err := g.led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
		for _, e := range ledger.OpenRequests(entries, tx.Now()) {
			if e.Command == g.canonical() && e.Worst == g.worst && e.Expected == g.expected && e.Files == g.files {
				id = e.ID // the same request again: keep one
				return nil
			}
		}
		e := g.entry(ledger.Requested)
		e.Files, e.Reason = g.files, reason
		e.Note = "as run: " + ledger.Redact(g.asRun)
		id = tx.Add(e).ID
		return nil
	})
	if err != nil {
		fmt.Fprintln(g.stderr, "gcost can't record a request:", err)
		return exitNeedsApproval
	}
	fmt.Fprintf(g.stderr, "To approve it once, the person (not an agent) runs this in their own terminal:\n\n    gcost approve %s\n\n", id)
	fmt.Fprintf(g.stderr, "then the same command runs again, unchanged, within %s. The approval covers this exact command once, and lapses if it would cost more (more files). An agent must not approve it: tell the person what it costs and why.\n", ledger.HoldTTL())
	return exitNeedsApproval
}

// shimArgs turns the call into the words gcost prices, and reports whether it's a storage
// command at all. gsutil's common commands are priced as their gcloud storage equivalents.
func shimArgs(name string, args []string) ([]string, bool) {
	if name == "bq" {
		return append([]string{"bq"}, args...), true
	}
	if name == "gcloud" {
		return append([]string{"gcloud"}, args...), true // storage, or priced as a resource
	}
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch args[i] {
		case "-o", "-h", "-u", "-i", "-p":
			i += 2 // options with a value
		default:
			i++
		}
	}
	if i >= len(args) {
		return nil, false // gsutil -v, --version, or nothing
	}
	cmd, rest := args[i], args[i+1:]
	switch cmd {
	case "help", "version", "config", "update", "test":
		return nil, false // local only
	}
	out := []string{"gcloud", "storage", cmd}
	for _, r := range rest {
		switch {
		case r == "-R":
			r = "-r"
		case cmd == "rsync" && r == "-d":
			r = "--delete-unmatched-destination-objects"
		}
		out = append(out, r)
	}
	return out, true
}

// shellJoin writes arguments as a shell would need them, for showing the command.
func shellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`*?[]{}()<>|&;#~!") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// agentEnv names an environment variable that shows gcost runs inside an AI agent's shell.
func agentEnv() string {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_SANDBOX", "CURSOR_AGENT", "GEMINI_CLI"} {
		if os.Getenv(k) != "" {
			return k
		}
	}
	return ""
}

// approve is `gcost approve [<id>]`: the person approves a request the wrapper recorded, once.
// It needs a terminal, reads the answer from /dev/tty, and refuses in an agent's shell.
func approve(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	led, err := ledger.Open()
	if err != nil {
		fmt.Fprintln(stderr, "gcost approve:", err)
		return 1
	}
	entries, err := led.Read()
	if err != nil {
		fmt.Fprintln(stderr, "gcost approve:", err)
		return 1
	}
	now := led.Now()
	if len(args) == 0 {
		open := ledger.OpenRequests(entries, now)
		if len(open) == 0 {
			fmt.Fprintln(stdout, "No requests waiting.")
		}
		for _, e := range open {
			fmt.Fprintf(stdout, "%s  %s  expected %s, worst %s\n    %s\n    why: %s\n", e.ID, e.Time.Local().Format("15:04"), estimate.Money(e.Expected), estimate.Money(e.Worst), e.Command, e.Reason)
		}
		return 0
	}
	if k := agentEnv(); k != "" {
		fmt.Fprintf(stderr, "gcost approve: refused: this is an agent's shell (%s is set). Only the person approves, in their own terminal.\n", k)
		return exitDeclined
	}
	if !isTerminal(stdin) {
		fmt.Fprintln(stderr, "gcost approve: refused: no terminal. Only the person approves, in their own terminal.")
		return exitDeclined
	}
	id := args[0]
	req, ok := ledger.FindRequest(entries, id, now)
	if !ok {
		fmt.Fprintf(stderr, "gcost approve: no request %q is waiting (requests last %s; `gcost approve` lists them).\n", id, ledger.RequestTTL)
		return exitUsage
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintln(stderr, "gcost approve: refused: no terminal to ask on.")
		return exitDeclined
	}
	defer tty.Close()
	fmt.Fprintf(tty, "gcost: request %s, %s\n  %s\n  %s\n  expected %s, worst case %s, %d local files\n  why: %s\nApprove it to run once in the next %s? [y/N] ",
		req.ID, req.Time.Local().Format("15:04"), req.Note, req.Command, estimate.Money(req.Expected), estimate.Money(req.Worst), req.Files, req.Reason, ledger.HoldTTL())
	var ans string
	fmt.Fscanln(tty, &ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintln(stderr, "gcost: not approved.")
		return exitDeclined
	}
	var hold string
	err = led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
		if _, ok := ledger.FindRequest(entries, id, tx.Now()); !ok {
			return fmt.Errorf("request %s is no longer waiting", id)
		}
		h := tx.Add(ledger.Entry{Source: ledger.CLI, State: ledger.Held, Command: req.Command, Bucket: req.Bucket,
			Expected: req.Expected, Worst: req.Worst, Files: req.Files, OverOK: true, Running: req.Running,
			Note: "approved by the person at a terminal (request " + id + ")"})
		hold = h.ID
		tx.Set(id, ledger.Approved, nil, "approved as hold "+h.ID)
		for _, e := range entries { // an unapproved hold for the same command (gcost estimate) would count twice
			if e.State == ledger.Held && !e.OverOK && e.ToolUse == "" && e.Call == "" && e.Command == req.Command && e.Live(tx.Now()) {
				tx.Set(e.ID, ledger.Cancelled, nil, "replaced by approved hold "+h.ID)
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "gcost approve:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Approved: hold %s counts toward your spend now. The command can run once, unchanged, in the next %s.\n", hold, ledger.HoldTTL())
	return 0
}

// gone is `gcost gone <name>`: the person says a resource gcost recorded as running was deleted
// another way (the console), so it stops counting. Like approve, only the person, at a terminal.
func gone(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	led, err := ledger.Open()
	if err != nil {
		fmt.Fprintln(stderr, "gcost gone:", err)
		return 1
	}
	entries, err := led.Read()
	if err != nil {
		fmt.Fprintln(stderr, "gcost gone:", err)
		return 1
	}
	up := ledger.RunningNow(entries, led.Now())
	if len(args) != 1 {
		fmt.Fprintln(stderr, "gcost gone: give one name from `gcost spend`'s Running list:")
		for _, r := range up {
			fmt.Fprintln(stderr, "  "+r.Name)
		}
		return exitUsage
	}
	var found *ledger.Up
	for i := range up {
		if up[i].Name == args[0] {
			found = &up[i]
		}
	}
	if found == nil {
		fmt.Fprintf(stderr, "gcost gone: %q isn't running in gcost's ledger (`gcost spend` lists what is).\n", args[0])
		return exitUsage
	}
	if k := agentEnv(); k != "" {
		fmt.Fprintf(stderr, "gcost gone: refused: this is an agent's shell (%s is set). Only the person says a resource is gone, in their own terminal.\n", k)
		return exitDeclined
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil || !isTerminal(stdin) {
		fmt.Fprintln(stderr, "gcost gone: refused: no terminal. Only the person says a resource is gone, in their own terminal.")
		return exitDeclined
	}
	defer tty.Close()
	fmt.Fprintf(tty, "gcost: %s, %s/hour since %s.\nIs it deleted (so it stops counting toward your budget)? [y/N] ", found.Name, estimate.Money(found.PerHour), found.Since.Local().Format("2006-01-02 15:04"))
	var ans string
	fmt.Fscanln(tty, &ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintln(stderr, "gcost: unchanged.")
		return exitDeclined
	}
	if _, err := led.Add(ledger.Entry{Source: ledger.CLI, State: ledger.Ran, Command: "gcost gone " + found.Name,
		Running: &ledger.Running{Ends: []string{found.Name}}}); err != nil {
		fmt.Fprintln(stderr, "gcost gone:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Recorded: %s no longer counts from now (saves %s a day).\n", found.Name, estimate.Money(found.PerHour*24))
	return 0
}

// savesNote says what a delete ends, from the ledger.
func savesNote(b *estimate.Bill, entries []ledger.Entry, now time.Time) string {
	if b.Resource == nil || len(b.Resource.Ends) == 0 {
		return ""
	}
	var day float64
	var names []string
	for _, r := range ledger.RunningNow(entries, now) {
		for _, n := range b.Resource.Ends {
			if r.Name == n {
				day += r.PerHour * 24
				names = append(names, n)
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("gcost: this ends %s, which saves %s a day once it succeeds.", strings.Join(names, ", "), estimate.Money(day))
}
