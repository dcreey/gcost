// Package hook is gcost's Claude Code hook on the Bash tool.
//
// PreToolUse (gcost hook) estimates every cloud storage command in the call, and:
//   - asks the person first when it would go over their budget (GCOST_BUDGET), showing the spend,
//     the limit and the new total; with GCOST_OVER_BUDGET=deny it refuses instead;
//   - asks the person first when it's above GCOST_MAX (default $1, lab rule 27), can't be estimated,
//     has inputs gcost can't see ($VAR, $(...), stdin, a missing local source: the cost is unknown,
//     so it shows the worst case), has low confidence with a big gap, runs in a loop gcost can't
//     count, or comes after too many cloud commands in a short time (GCOST_BURST, default 20 in
//     10 minutes);
//   - checks the budget against the worst case when the expected total can't be trusted;
//   - reads relative local paths from the hook input's cwd, after any cd earlier in the line;
//   - otherwise stays silent, and the command runs as usual. It never allows a command on its own.
//
// Whatever it doesn't deny gets a hold in the ledger, keyed to the tool call (tool_use_id): it
// counts toward the budget at once, because the command may run. PostToolUse and
// PostToolUseFailure (gcost hook --post) confirm the hold, ran or failed. When the person denies
// the command at Claude Code's prompt, no post hook fires, and the hold simply expires after
// GCOST_HOLD_TTL (15 minutes). After 3 holds in a session expired unconfirmed in a day, it asks
// before placing more, and says why.
//
// A live hold the MCP server (gcost mcp) or gcost estimate placed for the same command, not yet
// taken by another call, is adopted instead of placing a second one, so it isn't counted twice. If the person
// approved it (through MCP elicitation), the hook doesn't ask again. Only the person can approve:
// the agent can't answer Claude Code's prompt or an elicitation for them.
package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/wrapper"
)

// Source lets tests replace the live lookups.
var Source facts.Source

// Now is the hook's clock (tests replace it).
var Now = ledger.Clock

type input struct {
	SessionID    string          `json:"session_id"`
	ToolUseID    string          `json:"tool_use_id"`
	Event        string          `json:"hook_event_name"`
	ToolName     string          `json:"tool_name"`
	ToolResponse json.RawMessage `json:"tool_response"`
	Error        string          `json:"error"` // PostToolUseFailure, e.g. "Exit code 1 ..."
	Cwd          string          `json:"cwd"`   // where the Bash command starts
	ToolInput    struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

func read(stdin io.Reader) (input, []parse.Found, bool) {
	var in input
	if err := json.NewDecoder(stdin).Decode(&in); err != nil || in.ToolName != "Bash" {
		return in, nil, false
	}
	found := parse.Scan(in.ToolInput.Command)
	return in, found, len(found) > 0
}

// callKey ties a PreToolUse record to its PostToolUse: the session and the exact shell line.
func callKey(session, line string) string {
	h := sha256.Sum256([]byte(session + "\x00" + line))
	return hex.EncodeToString(h[:8])
}

func openLedger() (*ledger.Ledger, error) {
	l, err := ledger.Open()
	if err != nil {
		return nil, err
	}
	l.Now = Now
	return l, nil
}

// item is one command's share of the decision.
type item struct {
	words    []string
	expected float64 // all runs
	worst    float64
	gate     float64 // what the budget is checked against: expected, or worst when it can't be trusted
	unknown  bool    // inputs gcost can't see: the expected cost is unknown
	runs     int     // 0 when unknown (counted as 1)
	note     string
	costAsk  string // why it's above GCOST_MAX ("" if not); an approval clears it
	key      string // how the ledger names it (canonical command, plus the bill's key)
	skip     bool   // free or unpriced: nothing to hold
	running  *ledger.Running
	lasts    time.Duration // how long it may run (a build's timeout)
	bill     string        // the bill shown with costAsk
}

// Run is the PreToolUse hook. It always exits 0: a broken hook must not block work.
func Run(stdin io.Reader, stdout, stderr io.Writer) int {
	var in input
	if err := json.NewDecoder(stdin).Decode(&in); err != nil || in.ToolName != "Bash" {
		return 0
	}
	line := in.ToolInput.Command
	if !mightMatter(line) {
		return 0 // the common case: nothing about gcloud, gcost or PATH
	}
	found := parse.Scan(line)
	pre := guardAsks(line)
	if wrapper.Active(in.SessionID) {
		// This session's shell runs gcloud and gsutil through gcost's wrapper, which prices each
		// call as it runs. The hook prices only what gets past it, and asks about that.
		dir, _ := wrapper.Dir()
		var by []string
		by, found = bypasses(line, found, dir)
		pre = append(pre, by...)
	}
	if len(found) == 0 {
		if len(pre) > 0 {
			emit(stdout, "ask", reasonText(pre, nil))
		}
		return 0
	}
	limit := 1.0
	if v := os.Getenv("GCOST_MAX"); v != "" {
		if n, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64); err == nil {
			limit = n
		}
	}
	asks := pre
	var bills []string
	var items []item
	var total, totalWorst, totalGate float64
	unknown := false
	runs := 0
	for _, f := range found {
		it, a, b := price(f, limit, in.Cwd)
		if it.skip {
			continue // free or unpriced: nothing to ask about or hold
		}
		asks = append(asks, a...)
		bills = append(bills, b...)
		items = append(items, it)
		total += it.expected
		totalWorst += it.worst
		totalGate += it.gate
		unknown = unknown || it.unknown
		runs += max(f.Runs, 1)
	}
	if len(items) == 0 {
		if len(asks) > 0 {
			emit(stdout, "ask", reasonText(asks, nil))
		}
		return 0
	}

	decision, denyReason := "", ""
	var budgetAsk string
	limits, lerr := ledger.LimitsFromEnv()
	led, err := openLedger()
	if err == nil {
		err = lerr
	}
	if err == nil {
		key := callKey(in.SessionID, in.ToolInput.Command)
		err = led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
			now := Now()
			// Holds gcost mcp or gcost estimate placed for these commands: adopted, not placed again.
			adopted := map[int]ledger.Entry{}
			taken := map[string]bool{}
			heldGate, heldRuns := 0.0, 0
			for i := range items {
				it := &items[i]
				var rest []ledger.Entry
				for _, e := range entries {
					if !taken[e.ID] {
						rest = append(rest, e)
					}
				}
				n := float64(max(it.runs, 1))
				h, ok := ledger.FindAdoptable(rest, it.key, it.expected/n, it.worst/n, now)
				if !ok {
					continue
				}
				taken[h.ID] = true
				adopted[i] = h
				heldGate += it.gate
				heldRuns += max(it.runs, 1)
				if h.OverOK {
					it.costAsk, it.bill = "", "" // the person already approved it (gcost mcp or at the terminal)
				}
			}
			// What the adopted holds cover is already counted; anything else is checked now.
			var over []ledger.Over
			if rest := totalGate - heldGate; len(adopted) == 0 || rest > 1e-12 {
				over = ledger.Check(entries, limits, now, in.SessionID, rest)
			}
			if len(over) > 0 {
				var lines []string
				for _, o := range over {
					lines = append(lines, "- "+o.String())
				}
				cost := fmt.Sprintf("is expected to cost %s (worst %s)", estimate.Money(total), estimate.Money(totalWorst))
				if unknown {
					cost = fmt.Sprintf("has a cost gcost can't know, so it is checked at its worst case, %s", estimate.Money(totalWorst))
				} else if totalGate > total+1e-12 {
					cost = fmt.Sprintf("is checked at its worst case, %s, because gcost can't trust the expected %s", estimate.Money(totalWorst), estimate.Money(total))
				}
				msg := fmt.Sprintf("over budget. This command %s.\n%s\n%s", cost, strings.Join(lines, "\n"), ledger.RaiseHint)
				if ledger.OverBudgetMode() == "deny" {
					denyReason, decision = "gcost: "+msg, "deny"
					return nil // a denied command doesn't run: no hold
				}
				budgetAsk = msg + " Approve only if you mean to go over."
			}
			if n := ledger.UnconfirmedCount(entries, now, in.SessionID, ledger.Hook); n >= ledger.UnconfirmedLimit {
				asks = append(asks, fmt.Sprintf("%d cloud storage commands in this session in the last 24 hours were held but never confirmed: "+
					"they were denied, or ran without gcost seeing them end, so gcost can't tell what they cost (`gcost spend` lists them). "+
					"Approve only if you expect this one to run.", n))
			}
			if b := ledger.BurstFromEnv(); b.N > 0 {
				if n, t := ledger.BurstCount(entries, b, now); n+runs-heldRuns > b.N {
					asks = append(asks, fmt.Sprintf("%d cloud storage commands in the last %s (expected %s, worst %s), and this adds %d: more than GCOST_BURST=%s. "+
						"An agent may be running them one at a time; one recursive command (gcloud storage cp -r or rsync -r) is usually far cheaper.",
						n, b.Window, estimate.Money(t.Expected), estimate.Money(t.Worst), runs, b))
				}
			}
			for i, it := range items {
				if h, ok := adopted[i]; ok {
					tx.Adopt(h.ID, in.ToolUseID, in.SessionID, key)
					continue
				}
				tx.Add(ledger.Entry{Source: ledger.Hook, State: ledger.Held, Command: it.key,
					Bucket: app.BucketsIn(it.words), Expected: it.expected, Worst: it.worst, Runs: it.runs,
					Session: in.SessionID, Call: key, ToolUse: in.ToolUseID, Note: it.note, Running: it.running, HoldFor: it.lasts})
			}
			return nil
		})
	}
	for _, it := range items {
		if it.costAsk != "" {
			asks = append(asks, it.costAsk)
			bills = append(bills, it.bill)
		}
	}
	if budgetAsk != "" {
		asks = append([]string{budgetAsk}, asks...)
	}
	if err != nil {
		fmt.Fprintln(stderr, "gcost hook: ledger:", err)
		if len(limits) > 0 || lerr != nil {
			asks = append(asks, "gcost can't check your budget: "+err.Error())
		}
	}
	if decision == "" && len(asks) > 0 {
		decision = "ask"
	}
	if decision == "" {
		return 0
	}
	reason := denyReason
	if decision == "ask" {
		reason = reasonText(asks, bills)
	}
	emit(stdout, decision, reason)
	return 0
}

func reasonText(asks, bills []string) string {
	reason := "gcost: " + asks[0]
	if len(asks) > 1 {
		reason = "gcost:\n- " + strings.Join(asks, "\n- ")
	}
	if len(bills) > 0 {
		reason += "\n\n" + strings.Join(bills, "\n")
	}
	return reason
}

func emit(stdout io.Writer, decision, reason string) {
	out := map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":            "PreToolUse",
		"permissionDecision":       decision,
		"permissionDecisionReason": reason,
	}}
	_ = json.NewEncoder(stdout).Encode(out)
}

// price estimates one found command over all its runs, and says why the person should be asked.
// cwd is where the Bash command starts (from the hook input); a cd earlier in the line moves it.
func price(f parse.Found, limit float64, cwd string) (it item, asks, bills []string) {
	it = item{words: f.Words, runs: f.Runs, key: canonical(f.Words)}
	n := max(f.Runs, 1)
	cmd := strings.Join(f.Words, " ")
	switch {
	case f.Tool == "gsutil":
		u := ledger.UnknownCost()
		it.expected, it.worst, it.gate = u*float64(n), u*float64(n), u*float64(n)
		it.note = "gsutil isn't estimated; counts as " + estimate.Money(u) + " a run (GCOST_UNKNOWN_COST)"
		asks = append(asks, fmt.Sprintf("`%s` runs gsutil in a %s loop, which gcost doesn't estimate.", cmd, f.Loop))
	default:
		words := f.Words
		if f.Runs > 0 && f.Var != "" && f.Item != "" {
			words = substitute(words, f.Var, f.Item) // estimate one run with the list's first item
		}
		flags := app.DefaultFlags()
		flags.Ov.Dir, flags.Ov.DirUnknown, flags.Ov.Unexpanded = dir(cwd, f.Dir), f.DirUnknown, true
		b, _, err := app.Estimate(words, flags, Source)
		if err != nil {
			u := ledger.UnknownCost()
			it.expected, it.worst, it.gate = u*float64(n), u*float64(n), u*float64(n)
			it.note = "gcost couldn't read it; counts as " + estimate.Money(u)
			asks = append(asks, fmt.Sprintf("%s: gcost couldn't read it (%v)", cmd, err))
			break
		}
		if b.Kind == "free" || b.Kind == "unpriced" {
			it.skip = true
			return it, nil, nil
		}
		it.key, it.running, it.lasts = app.Key(words, b), app.Running(b), b.Lasts
		e, w, note := app.Charge(b)
		it.expected, it.worst, it.note = e*float64(n), w*float64(n), note
		it.gate = it.expected
		if b.Kind == "estimated" {
			it.gate = max(b.Limit()*float64(n), it.expected)
		}
		switch {
		case b.Kind == "not-estimated":
			asks = append(asks, "gcost can't estimate `"+cmd+"`.")
			bills = append(bills, b.Text())
		case b.Kind == "estimated" && len(b.Unresolved) > 0:
			it.unknown = true
			// The expected cost is unknown: always ask, with the worst case. In costAsk, so a
			// person's approval through gcost mcp clears it.
			it.costAsk = fmt.Sprintf("%s, so the cost is unknown: worst case %s.", b.UnresolvedText(), estimate.Money(it.worst))
			if n > 1 {
				it.costAsk = fmt.Sprintf("%s, so the cost is unknown: worst case %s for %d runs in a %s loop.", b.UnresolvedText(), estimate.Money(it.worst), n, f.Loop)
			}
			it.bill = b.Text()
		case b.Kind == "estimated" && (b.Limit()*float64(n) > limit || b.Confidence == estimate.Low && b.BigGap):
			if n > 1 {
				it.costAsk = fmt.Sprintf("`%s` runs %d times in a %s loop: about %s in all (worst %s), above %s.",
					cmd, n, f.Loop, estimate.Money(it.expected), estimate.Money(it.worst), estimate.Money(limit))
			} else {
				it.costAsk = fmt.Sprintf("this may cost more than %s.", estimate.Money(limit))
			}
			it.bill = b.Text()
		}
	}
	if f.Loop != "" && f.Runs == 0 {
		asks = append(asks, loopAdvice(f))
		// One run of `cp "$f" gs://b` prices nothing ($f isn't a file), so an uncountable loop is
		// recorded at least at GCOST_UNKNOWN_COST, the price of a command gcost can't estimate.
		u := ledger.UnknownCost()
		if it.expected < u {
			it.expected = u
		}
		if it.worst < u {
			it.worst = u
		}
		it.gate = max(it.gate, it.expected)
		if it.note != "" {
			it.note += "; "
		}
		it.note += "runs in a " + f.Loop + " loop gcost can't count; counted once, at least " + estimate.Money(u) + " (GCOST_UNKNOWN_COST)"
	}
	return it, asks, bills
}

// dir is the directory relative local paths are read from: the hook's cwd, moved by any cd
// earlier in the line ("" when neither is known: then gcost's own working directory).
func dir(cwd, cd string) string {
	if cd == "~" || strings.HasPrefix(cd, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			cd = filepath.Join(home, cd[1:])
		}
	}
	switch {
	case filepath.IsAbs(cd):
		return cd
	case cwd == "":
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	return filepath.Join(cwd, cd)
}

// substitute puts a loop item in place of $var and ${var}.
func substitute(words []string, name, val string) []string {
	out := make([]string, len(words))
	r := strings.NewReplacer("${"+name+"}", val, "$"+name, val)
	for i, w := range words {
		out[i] = r.Replace(w)
	}
	return out
}

func loopAdvice(f parse.Found) string {
	return fmt.Sprintf("`%s` runs inside a %s loop, and gcost can't tell how many times. Every run is billed separately (in Archive each write costs 10 times Standard). "+
		"One recursive command does it in one go: `gcloud storage cp -r DIR gs://BUCKET` or `gcloud storage rsync -r DIR gs://BUCKET`. "+
		"For many small files, pack them into one archive (tar or zip) first and upload that.", strings.Join(f.Words, " "), f.Loop)
}

// Post is the PostToolUse (and PostToolUseFailure) hook: it confirms the holds of this Bash call,
// ran or failed, even ones that expired while it ran. It prints nothing and always exits 0.
func Post(stdin io.Reader, stdout, stderr io.Writer) int {
	in, _, ok := read(stdin)
	if !ok {
		return 0
	}
	state, exit := outcome(in)
	led, err := openLedger()
	if err != nil {
		fmt.Fprintln(stderr, "gcost hook --post:", err)
		return 0
	}
	key := callKey(in.SessionID, in.ToolInput.Command)
	err = led.Update(func(entries []ledger.Entry, tx *ledger.Tx) error {
		byToolUse := false
		if in.ToolUseID != "" {
			for _, e := range entries {
				if e.ToolUse == in.ToolUseID {
					byToolUse = true
					break
				}
			}
		}
		for _, e := range entries {
			if e.State != ledger.Held {
				continue
			}
			if byToolUse && e.ToolUse == in.ToolUseID || !byToolUse && e.Call == key {
				tx.Set(e.ID, state, exit, "")
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "gcost hook --post:", err)
	}
	return 0
}

var exitCode = regexp.MustCompile(`(?i)exit code (\d+)`)

// outcome reads how the Bash call ended. Claude Code doesn't promise an exit code in
// tool_response, so this looks for the usual names and otherwise calls it ran, which counts.
// An interrupted command may have done part of its work, so it counts too.
func outcome(in input) (ledger.State, *int) {
	if in.Event == "PostToolUseFailure" {
		if m := exitCode.FindStringSubmatch(in.Error); m != nil {
			if code, err := strconv.Atoi(m[1]); err == nil {
				return ledger.Failed, &code
			}
		}
		return ledger.Failed, nil
	}
	var r map[string]any
	if json.Unmarshal(in.ToolResponse, &r) != nil {
		return ledger.Ran, nil
	}
	for _, k := range []string{"exit_code", "exitCode", "returnCode", "return_code"} {
		if v, ok := r[k].(float64); ok {
			code := int(v)
			if code != 0 {
				return ledger.Failed, &code
			}
			return ledger.Ran, &code
		}
	}
	if v, ok := r["is_error"].(bool); ok && v {
		return ledger.Failed, nil
	}
	return ledger.Ran, nil
}

// canonical is how the ledger names a command; gsutil is kept as written.
func canonical(words []string) string {
	if len(words) > 0 && (words[0] == "gsutil" || strings.HasSuffix(words[0], "/gsutil")) {
		return ledger.Redact(strings.Join(words, " "))
	}
	return app.Canonical(words)
}
