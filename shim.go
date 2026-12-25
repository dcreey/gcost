package main

// gcost running as gcloud or gsutil: a link in the wrapper folder (gcost wrapper install), first
// on PATH. It sees each call as it happens, with its real arguments and working directory.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/realbin"
	"github.com/dcreey/gcost/internal/wrapper"
)

// exitNeedsApproval: the command needs the person's approval and nobody could be asked (no
// terminal). Nothing ran. `gcost approve <id>` in the person's own terminal approves it once.
const exitNeedsApproval = 6

// shimName is "gcloud" or "gsutil" when gcost was started through a link of that name.
func shimName(argv0 string) string {
	b := strings.TrimSuffix(filepath.Base(argv0), ".exe")
	if b == "gcloud" || b == "gsutil" {
		return b
	}
	return ""
}

func shim(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	real, err := realbin.Find(name)
	if err != nil {
		fmt.Fprintf(stderr, "gcost wrapper: can't find the real %s (%v). Install it, or set %s to its path.\n", name, err, realbin.Override(name))
		return exitNoGcloud
	}
	price, storage := shimPriceArgs(name, args)
	if !storage {
		return passThrough(real, args, stdin, stdout, stderr)
	}
	if g, err := realbin.Find("gcloud"); err == nil {
		os.Setenv("GCOST_GCLOUD", g) // gcost's own lookups: the real gcloud, never this wrapper
	}
	f := app.DefaultFlags()
	limit := f.MaxCost
	if limit < 0 {
		limit = 1 // GCOST_MAX's default, as in the hook
	}
	b, _, err := app.Estimate(price, f, nil)
	if err != nil {
		b = &estimate.Bill{Command: strings.Join(price, " "), Kind: "not-estimated", Reason: err.Error(), Currency: "USD"}
	}
	if b.Kind == "not-storage" || b.Kind == "trivial" {
		return passThrough(real, args, stdin, stdout, stderr)
	}
	g := newGuard(b, price, f, stderr)
	g.bin, g.argv, g.asRun = real, args, name+" "+shellJoin(args)
	if b.Local != nil {
		g.files = b.Local.Files
	}

	var asks []string
	switch {
	case b.Kind == "not-estimated":
		asks = append(asks, "gcost can't estimate it ("+b.Reason+").")
	case len(b.Unresolved) > 0:
		asks = append(asks, fmt.Sprintf("%s, so the cost is unknown: worst case %s.", b.UnresolvedText(), estimate.Money(b.Worst)))
	case b.Limit() > limit:
		asks = append(asks, fmt.Sprintf("it may cost more than %s (GCOST_MAX): expected %s, worst %s.", estimate.Money(limit), estimate.Money(b.Expected), estimate.Money(b.Worst)))
	case b.Confidence == estimate.Low && b.BigGap:
		asks = append(asks, fmt.Sprintf("gcost isn't sure of the cost: expected %s, worst %s.", estimate.Money(b.Expected), estimate.Money(b.Worst)))
	}

	if g.ledErr != nil {
		if len(g.limits) > 0 || strings.HasPrefix(g.ledErr.Error(), "GCOST_BUDGET") {
			return g.broken(g.ledErr) // under a budget gcost can't check: not run
		}
		fmt.Fprintln(stderr, "gcost: warning: not recorded in the ledger:", g.ledErr)
	} else {
		entries, err := g.led.Read()
		if err != nil {
			return g.broken(err)
		}
		now := g.led.Now()
		h, held := ledger.FindAdoptable(entries, g.canonical(), now)
		switch {
		case held && h.OverOK:
			if why := grown(h, g); why != "" {
				asks = append(asks, why)
				g.noAdopt, held = true, false
			} else {
				asks, g.overOK = nil, true // the person approved exactly this
			}
		case held:
			// A hold gcost estimate or gcost mcp placed: already counted against the budget.
		}
		if !held && len(g.limits) > 0 {
			if o := g.over(entries); len(o) > 0 {
				if ledger.OverBudgetMode() == "deny" {
					return g.refuse(o)
				}
				var lines []string
				for _, x := range o {
					lines = append(lines, x.String())
				}
				asks = append([]string{"it goes over your budget: " + strings.Join(lines, "; ") + "."}, asks...)
			}
		}
		if !g.overOK {
			if bu := ledger.BurstFromEnv(); bu.N > 0 {
				if n, _ := ledger.BurstCount(entries, bu, now); n+1 > bu.N {
					asks = append(asks, fmt.Sprintf("%d cloud storage commands in the last %s, more than GCOST_BURST=%s: an agent may be running them one at a time.", n, bu.Window, bu))
				}
			}
		}
	}

	if len(asks) == 0 {
		if os.Getenv("GCOST_QUIET") == "" {
			fmt.Fprintf(stderr, "gcost: %s: expected %s, worst %s.\n", name, estimate.Money(g.expected), estimate.Money(g.worst))
		}
		return g.run(stdin, stdout)
	}
	if isTerminal(stdin) {
		print(b, false, stderr)
		for _, a := range asks {
			fmt.Fprintln(stderr, "gcost: "+a)
		}
		fmt.Fprintf(stderr, "Run `%s`? [y/N] ", g.asRun)
		var ans string
		fmt.Fscanln(stdin, &ans)
		if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
			fmt.Fprintln(stderr, "gcost: not run.")
			if g.ledErr == nil {
				_, _ = g.led.Add(g.entry(ledger.Declined))
			}
			return exitDeclined
		}
		g.overOK = true
		return g.run(stdin, stdout)
	}
	return g.request(asks)
}

// grown says why an approved hold no longer covers the command: it would now cost more, or
// upload more files, than what the person approved.
func grown(h ledger.Entry, g *guard) string {
	more := func(now, then float64) bool { return now > then*(1+1e-9)+1e-12 }
	if more(g.worst, h.Worst) || more(g.expected, h.Expected) || g.files > h.Files {
		return fmt.Sprintf("it changed since the person approved it (now expected %s, worst %s, %d local files; approved for %s, %s, %d files). Approve it again.",
			estimate.Money(g.expected), estimate.Money(g.worst), g.files, estimate.Money(h.Expected), estimate.Money(h.Worst), h.Files)
	}
	return ""
}

// request records that the command needs the person, and tells the caller (an agent) how to get
// approval. Nothing runs.
func (g *guard) request(asks []string) int {
	reason := strings.Join(asks, " ")
	fmt.Fprintf(g.stderr, "gcost: not run: this needs the person's approval, and there is no terminal here to ask.\n")
	fmt.Fprintf(g.stderr, "  command:   %s\n", g.asRun)
	if g.asRun != g.canonical() {
		fmt.Fprintf(g.stderr, "  priced as: %s\n", g.canonical())
	}
	fmt.Fprintf(g.stderr, "  expected:  %s   worst case: %s\n", estimate.Money(g.b.Expected), estimate.Money(g.b.Worst))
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

// shimPriceArgs turns the call into the words gcost prices, and reports whether it's a storage
// command at all. gsutil's common commands are priced as their gcloud storage equivalents.
func shimPriceArgs(name string, args []string) ([]string, bool) {
	if name == "gcloud" {
		return append([]string{"gcloud"}, args...), parse.HasStorageWord(args)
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

// passThrough runs the real tool in gcost's place: same arguments, environment, terminal,
// signals and exit code. On Unix it replaces the gcost process, so nothing is added after start.
func passThrough(real string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if runtime.GOOS != "windows" && stdin == os.Stdin && stdout == os.Stdout && stderr == os.Stderr {
		err := syscall.Exec(real, append([]string{real}, args...), os.Environ())
		fmt.Fprintf(stderr, "gcost wrapper: couldn't run %s: %v\n", real, err) // Exec returns only on failure
		return exitNoGcloud
	}
	return runReal(real, args, stdin, stdout, stderr, func(int) {})
}

// runReal runs the real tool as a child, passing on signals, calls settle with its exit code
// (128+n when a signal ended it) and returns that code. When a signal ended the child, gcost ends
// itself with the same signal after settling, so the shell sees what it would have seen.
func runReal(bin string, args []string, stdin io.Reader, stdout, stderr io.Writer, settle func(int)) int {
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "gcost: %s is not installed (https://cloud.google.com/sdk/docs/install).\n", bin)
			return exitNoGcloud
		}
		fmt.Fprintln(stderr, "gcost:", err)
		return 1
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				if s == syscall.SIGINT || s == syscall.SIGQUIT {
					// Ctrl-C reaches the whole foreground group, the child included; pass it on
					// only if the child didn't get it (sent to gcost alone).
					select {
					case <-done:
						return
					case <-time.After(200 * time.Millisecond):
					}
				}
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	code, sig := 0, syscall.Signal(0)
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sig = ws.Signal()
			code = 128 + int(sig)
		}
	default:
		fmt.Fprintln(stderr, "gcost:", err)
		code = 1
	}
	settle(code)
	if sig != 0 && runtime.GOOS != "windows" {
		signal.Reset(sig)
		_ = syscall.Kill(os.Getpid(), sig)
		time.Sleep(100 * time.Millisecond)
	}
	return code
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

// wrapperCmd is `gcost wrapper install|status|uninstall|env`.
func wrapperCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: gcost wrapper install|status|uninstall|env")
		return exitUsage
	}
	if runtime.GOOS == "windows" {
		fmt.Fprintln(stderr, "gcost wrapper: not supported on Windows yet")
		return 1
	}
	switch args[0] {
	case "install":
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(stderr, "gcost wrapper:", err)
			return 1
		}
		dir, err := wrapper.Install(exe)
		if err != nil {
			fmt.Fprintln(stderr, "gcost wrapper install:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Installed gcloud and gsutil links to gcost in %s.\n", dir)
		for _, t := range wrapper.Tools {
			if p, err := realbin.Find(t); err == nil {
				fmt.Fprintf(stdout, "The real %s: %s\n", t, p)
			} else {
				fmt.Fprintf(stdout, "No real %s found on PATH (%v); set %s if it's elsewhere.\n", t, err, realbin.Override(t))
			}
		}
		fmt.Fprintf(stdout, `
Nothing uses it until the folder is first on PATH. gcost changes no settings itself.

For Claude Code's Bash only, add a SessionStart hook to ~/.claude/settings.json:
  "SessionStart": [{"hooks": [{"type": "command", "command": "%s hook --session-start"}]}]
It puts the folder first on PATH for Claude's shell commands (through CLAUDE_ENV_FILE), and tells
the PreToolUse hook that this session's gcloud calls go through the wrapper. Start a new session.

For your own shell too (optional), add to your profile:
  %s
`, exe, wrapper.PathLine(dir))
		return 0
	case "uninstall":
		dir, err := wrapper.Uninstall()
		if err != nil {
			fmt.Fprintln(stderr, "gcost wrapper uninstall:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed the links in %s. Remove the SessionStart hook (and any PATH line) you added for it.\n", dir)
		return 0
	case "env":
		dir, err := wrapper.Dir()
		if err != nil {
			fmt.Fprintln(stderr, "gcost wrapper:", err)
			return 1
		}
		fmt.Fprintln(stdout, wrapper.PathLine(dir))
		return 0
	case "status":
		dir, err := wrapper.Dir()
		if err != nil {
			fmt.Fprintln(stderr, "gcost wrapper:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Folder: %s\n", dir)
		fmt.Fprintf(stdout, "Links intact: %v\n", wrapper.Intact(dir))
		for _, t := range wrapper.Tools {
			first, _ := exec.LookPath(t)
			real, rerr := realbin.Find(t)
			switch {
			case rerr != nil:
				fmt.Fprintf(stdout, "%s: no real one found (%v)\n", t, rerr)
			case first != "" && filepath.Dir(first) == dir:
				fmt.Fprintf(stdout, "%s: through the wrapper on this PATH; the real one is %s\n", t, real)
			default:
				fmt.Fprintf(stdout, "%s: NOT through the wrapper on this PATH (first is %s)\n", t, first)
			}
		}
		fmt.Fprintf(stdout, "Claude Code sessions that turned it on: %d\n", wrapper.Sessions())
		return 0
	}
	fmt.Fprintln(stderr, "usage: gcost wrapper install|status|uninstall|env")
	return exitUsage
}

// agentEnv names an environment variable that shows gcost runs inside an AI agent's shell.
func agentEnv() string {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SSE_PORT", "CODEX_SANDBOX", "CURSOR_AGENT", "GEMINI_CLI"} {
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
			Expected: req.Expected, Worst: req.Worst, Files: req.Files, OverOK: true,
			Note: "approved by the person at a terminal (request " + id + ")"})
		hold = h.ID
		tx.Set(id, ledger.Approved, nil, "approved as hold "+h.ID)
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "gcost approve:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Approved: hold %s counts toward your spend now. The command can run once, unchanged, in the next %s.\n", hold, ledger.HoldTTL())
	return 0
}
