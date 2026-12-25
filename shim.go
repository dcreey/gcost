package main

// The PATH wrapper's parts of gcost: two sh scripts named gcloud and gsutil, first on PATH, run
// `exec gcost --shim gcloud "$@"` (see wrap). gcost sees each call as it happens, with its real
// arguments and working directory.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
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

// shimArgs turns the call into the words gcost prices, and reports whether it's a storage
// command at all. gsutil's common commands are priced as their gcloud storage equivalents.
func shimArgs(name string, args []string) ([]string, bool) {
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
	if stdin == os.Stdin && stdout == os.Stdout && stderr == os.Stderr {
		if err := execve(real, args); err != errNoExec {
			fmt.Fprintf(stderr, "gcost: couldn't run %s: %v\n", real, err) // returns only on failure
			return exitNoGcloud
		}
	}
	return runReal(real, args, stdin, stdout, stderr, func(int) {})
}

// runReal runs the real tool as a child, passing on signals, calls settle with its exit code
// (128+n when a signal ended it, which the shell reads as that signal) and returns that code.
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
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
	default:
		fmt.Fprintln(stderr, "gcost:", err)
		code = 1
	}
	settle(code)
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
			Expected: req.Expected, Worst: req.Worst, Files: req.Files, OverOK: true,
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
