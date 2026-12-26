// Package mcp is a minimal Model Context Protocol server on stdio (JSON-RPC 2.0, one message
// per line). Its tools:
//   - gcost_estimate estimates a gcloud, gsutil or bq command (it never runs it) and
//     places a hold for its cost, which counts toward the budget until gcost_confirm records how
//     the command ended, gcost_cancel releases it, or it expires unconfirmed (GCOST_HOLD_TTL);
//   - gcost_confirm and gcost_cancel;
//   - gcost_spend_status reports spend against the person's budget (read-only).
//
// When a hold would go over the budget, or after 3 holds expired unconfirmed in a day, the server
// asks the person through MCP elicitation, if the client offers it, naming the hold; a yes places
// that hold marked as approved (the Claude Code hook then doesn't ask again for it). Without
// elicitation it places no hold and tells the agent to ask the person.
package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Tool names.
const (
	ToolName    = "gcost_estimate"
	SpendName   = "gcost_spend_status"
	ConfirmName = "gcost_confirm"
	CancelName  = "gcost_cancel"
)

var spendTool = map[string]any{
	"name": SpendName,
	"description": "What gcost has let run so far (from its local ledger) in each window, live holds, holds that expired unconfirmed, " +
		"the person's spending limits (GCOST_BUDGET) and how much is left. Give expected_cost to check whether a command or a whole batch of that " +
		"expected cost would fit the budget, before you plan it. Read-only: it records nothing and approves nothing. Each command still needs " +
		ToolName + " (which asks the person when it goes over). Only the person can approve going over or raise a limit.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"expected_cost": map[string]any{"type": "number", "description": "Expected cost in USD of the command or batch you plan, e.g. from " + ToolName + "."},
		},
	},
}

var confirmTool = map[string]any{
	"name":        ConfirmName,
	"description": "Record that the command held by " + ToolName + " ran, with its exit code. Call it right after the command ends, every time: a failed command counts too.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"hold_id":   map[string]any{"type": "string", "description": "The hold_id " + ToolName + " returned."},
			"exit_code": map[string]any{"type": "integer", "description": "The command's exit code (0 if it succeeded)."},
			"command":   map[string]any{"type": "string", "description": "The command you ran, if you want gcost to check it matches the held one."},
		},
		"required": []string{"hold_id"},
	},
}

var cancelTool = map[string]any{
	"name":        CancelName,
	"description": "Release a hold from " + ToolName + " when you decide not to run the command, so it stops counting toward the budget.",
	"inputSchema": map[string]any{
		"type":       "object",
		"properties": map[string]any{"hold_id": map[string]any{"type": "string", "description": "The hold_id " + ToolName + " returned."}},
		"required":   []string{"hold_id"},
	},
}

// Status is gcost_spend_status's answer: the same summary as `gcost spend --json`, plus a check.
type Status struct {
	ledger.Summary
	Check *Check `json:"check,omitempty"`
}

// Check says whether spending ExpectedCost more fits the budget (session limits are left to the
// hook). It's read-only: nobody is asked, nothing is approved.
type Check struct {
	ExpectedCost float64  `json:"expectedCost"`
	Over         []string `json:"over"`     // the limits it would break
	Fits         bool     `json:"fits"`     // within every limit
	WouldAsk     bool     `json:"wouldAsk"` // above GCOST_MAX, so the hook would ask the person first
	AskLimit     float64  `json:"askLimit"` // GCOST_MAX, default $1
}

// SpendStatus builds the answer. It records nothing.
func SpendStatus(cost *float64) (*Status, error) {
	led, err := ledger.Open()
	if err != nil {
		return nil, err
	}
	entries, err := led.ReadAll() // the summary has all-time totals
	if err != nil {
		return nil, err
	}
	limits, err := ledger.LimitsFromEnv()
	if err != nil {
		return nil, err
	}
	now := led.Now()
	st := &Status{Summary: ledger.Summarize(led.Path, entries, limits, now, nil)}
	if cost != nil {
		c := &Check{ExpectedCost: *cost, AskLimit: 1, Over: []string{}}
		if f := app.DefaultFlags(); f.MaxCost >= 0 {
			c.AskLimit = f.MaxCost
		}
		for _, o := range ledger.Check(entries, limits, now, "", *cost) {
			c.Over = append(c.Over, o.String())
		}
		c.Fits = len(c.Over) == 0
		c.WouldAsk = *cost > c.AskLimit
		st.Check = c
	}
	return st, nil
}

func (s *Status) text() string {
	t := s.Summary.Text(ledger.Clock())
	if c := s.Check; c != nil {
		switch {
		case !c.Fits:
			t += fmt.Sprintf("\nA command expected to cost %s would go over the budget (%s). gcost will ask the person when you estimate it; only they can approve going over.\n", estimate.Money(c.ExpectedCost), strings.Join(c.Over, "; "))
		case c.WouldAsk:
			t += fmt.Sprintf("\nA command expected to cost %s fits the budget, but it's above %s, so the person will be asked first.\n", estimate.Money(c.ExpectedCost), estimate.Money(c.AskLimit))
		default:
			t += fmt.Sprintf("\nA command expected to cost %s fits the budget.\n", estimate.Money(c.ExpectedCost))
		}
	}
	return t
}

var tool = map[string]any{
	"name": ToolName,
	"description": "Estimate what a Google Cloud command (gcloud, gsutil or bq) will cost before running it, not only storage commands: " +
		"storage copies, syncs, listings and deletes, BigQuery queries (from a free dry run), and commands that create billed " +
		"resources (VMs, disks, GKE, Cloud SQL: $/hour while they run), and Cloud Build image builds (gcloud builds submit --tag or " +
		"--pack, priced at the whole timeout; builds from a config still need the person). Returns a line-item bill, expected and worst-case totals, " +
		"a confidence level, and what it can't know. " +
		"Never runs the command and never lists a bucket. Ask the person before running anything whose estimate is above $1. " +
		"It places a hold for the cost (`hold_id`), which counts toward the person's budget at once: run the command, then call " + ConfirmName +
		" with the hold_id and the exit code; if you don't run it, call " + CancelName + ". An unconfirmed hold expires after 15 minutes. " +
		"If this would go over the budget, gcost asks the person to approve (when the client supports it) and says so in `hold`; " +
		"if `hold.needs_approval` is true, no hold was placed: stop and ask the person. Set no_hold for a pure estimate that records nothing.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":  map[string]any{"type": "string", "description": "The full command, e.g. `gcloud storage cp -r ./photos gs://my-bucket`."},
			"class":    map[string]any{"type": "string", "description": "The bucket's storage class, if known (STANDARD, NEARLINE, COLDLINE, ARCHIVE)."},
			"location": map[string]any{"type": "string", "description": "The bucket's location, if known (us-central1, us, nam4)."},
			"objects":  map[string]any{"type": "integer", "description": "The bucket's object count, if known."},
			"bytes":    map[string]any{"type": "integer", "description": "The bucket's total size in bytes, if known."},
			"offline":  map[string]any{"type": "boolean", "description": "Make no lookups (no gcloud, no Cloud Monitoring)."},
			"no_hold":  map[string]any{"type": "boolean", "description": "Only estimate: place no hold, record nothing (for comparing options you won't all run)."},
		},
		"required": []string{"command"},
	},
}

// Source lets tests replace the live lookups.
var Source facts.Source

// session is one client connection. While it waits for the person's answer to an elicitation it
// keeps any other message that arrives, and handles it afterwards.
type session struct {
	sc     *bufio.Scanner
	enc    *json.Encoder
	queue  [][]byte
	elicit bool // the client declared the elicitation capability
	n      int
}

func (s *session) next() ([]byte, bool) {
	if len(s.queue) > 0 {
		l := s.queue[0]
		s.queue = s.queue[1:]
		return l, true
	}
	if !s.sc.Scan() {
		return nil, false
	}
	return append([]byte(nil), s.sc.Bytes()...), true
}

// Serve answers requests until in closes.
func Serve(in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	s := &session{sc: sc, enc: json.NewEncoder(out)}
	for {
		raw, ok := s.next()
		if !ok {
			return sc.Err()
		}
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = s.enc.Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 || req.Method == "" {
			continue // a notification, or a stray response: no reply
		}
		res, rerr := s.handle(req)
		_ = s.enc.Encode(response{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
	}
}

// ask sends elicitation/create and waits for the person's answer. It reports whether they
// approved; a client without elicitation, a decline, a cancel or a closed connection is a no.
func (s *session) ask(message string) bool {
	s.n++
	id := fmt.Sprintf(`"gcost-elicit-%d"`, s.n)
	_ = s.enc.Encode(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": "elicitation/create", "params": map[string]any{
		"message": message,
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approve": map[string]any{"type": "boolean", "title": "Approve going over the budget for this", "default": false},
			},
			"required": []string{"approve"},
		},
	}})
	for s.sc.Scan() {
		raw := append([]byte(nil), s.sc.Bytes()...)
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result *struct {
				Action  string         `json:"action"`
				Content map[string]any `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &r) == nil && r.Method == "" && string(r.ID) == id {
			return r.Result != nil && r.Result.Action == "accept" && r.Result.Content["approve"] == true
		}
		s.queue = append(s.queue, raw) // something else: handle it after
	}
	return false
}

// Hold is what placing a hold for a command came to.
type Hold struct {
	ID            string     `json:"hold_id,omitempty"` // empty: no hold was placed
	Expires       *time.Time `json:"expires,omitempty"`
	Over          []string   `json:"over"`                  // the limits it goes over
	Unconfirmed   int        `json:"unconfirmed,omitempty"` // holds from gcost mcp that expired unconfirmed in the last day
	Allowed       bool       `json:"allowed"`               // a hold was placed: it fits, or the person approved
	NeedsApproval bool       `json:"needs_approval"`        // nobody could be asked here: ask the person
	Approved      bool       `json:"approved"`              // the person approved this hold through elicitation
	Message       string     `json:"message,omitempty"`
}

// hold checks the budget and places a hold for the command. Over the budget, after
// UnconfirmedLimit holds expired unconfirmed, or when unknown is set (inputs gcost can't see, so the
// cost is unknown), it first asks the person (elicitation), naming the hold; their yes is tied to that
// hold, not to an amount. gate is what the budget is checked against: expected, or worst when the
// expected total can't be trusted.
func (s *session) hold(command, bucket string, expected, worst, gate float64, note, unknown string, run *ledger.Running, lasts time.Duration) (*Hold, error) {
	limits, err := ledger.LimitsFromEnv()
	if err != nil {
		return nil, err
	}
	led, err := ledger.Open()
	if err != nil {
		return nil, err
	}
	entries, err := led.Read()
	if err != nil {
		return nil, err
	}
	now := led.Now()
	h := &Hold{Over: []string{}}
	for _, o := range ledger.Check(entries, limits, now, "", gate) {
		h.Over = append(h.Over, o.String())
	}
	h.Unconfirmed = ledger.UnconfirmedCount(entries, now, "", ledger.MCP)
	e := ledger.Entry{ID: ledger.NewHoldID(entries), Source: ledger.MCP, Command: command, Bucket: bucket, Expected: expected, Worst: worst, Note: note, Running: run, HoldFor: lasts}
	if len(h.Over) > 0 && ledger.OverBudgetMode() == "deny" {
		h.Message = "This would go over the person's budget (" + strings.Join(h.Over, "; ") + "), and GCOST_OVER_BUDGET=deny: no hold placed, and it will be refused. Tell the person; only they can raise the limit."
		return h, nil
	}
	var why []string
	if unknown != "" {
		why = append(why, unknown)
	}
	if len(h.Over) > 0 {
		why = append(why, "That goes over your cloud budget:\n- "+strings.Join(h.Over, "\n- "))
	}
	if h.Unconfirmed >= ledger.UnconfirmedLimit {
		why = append(why, fmt.Sprintf("%d earlier holds from this agent expired in the last 24 hours without being confirmed, so gcost can't tell whether those commands ran or what they cost.", h.Unconfirmed))
	}
	if len(why) > 0 {
		if !s.elicit {
			h.NeedsApproval = true
			h.Message = "No hold placed: " + strings.Join(why, " ") + " Stop and ask the person. " +
				"They can approve it when gcost asks them (Claude Code shows its prompt; in a terminal, gcost asks), or raise GCOST_BUDGET themselves. Never change the budget yourself."
			return h, nil
		}
		msg := fmt.Sprintf("gcost: an AI agent wants to run `%s`, expected to cost %s (worst %s). %s\n\nApprove hold %s for this one command? It counts toward your spend; unconfirmed, it lapses in %s.",
			command, estimate.Money(expected), estimate.Money(worst), strings.Join(why, "\n\n"), e.ID, ledger.HoldTTL())
		if !s.ask(msg) {
			h.Message = "The person did not approve it. No hold placed. Don't run it."
			_, _ = led.Add(ledger.Entry{Source: ledger.MCP, State: ledger.Declined, Command: command, Bucket: bucket, Expected: expected, Worst: worst, Note: "declined through MCP elicitation"})
			return h, nil
		}
		h.Approved = true
		e.OverOK = true
		e.Note = strings.TrimPrefix(e.Note+"; approved by the person through MCP elicitation", "; ")
	}
	placed, over, err := led.PlaceHold(e, limits, h.Approved)
	if err != nil {
		return nil, err
	}
	if len(over) > 0 {
		h.Over = h.Over[:0]
		for _, o := range over {
			h.Over = append(h.Over, o.String())
		}
		h.Message = "No hold placed: another command took what was left of the budget (" + strings.Join(h.Over, "; ") + "). Estimate it again; gcost will ask the person."
		return h, nil
	}
	h.ID, h.Expires, h.Allowed = placed.ID, placed.Expires, true
	h.Message = fmt.Sprintf("Hold %s placed: %s counts toward the budget now. Run the command, then call %s with hold_id %q and its exit code; "+
		"if you don't run it, call %s. Unconfirmed, the hold expires at %s.", placed.ID, estimate.Money(expected), ConfirmName, placed.ID, CancelName, placed.Expires.Format(time.RFC3339))
	if h.Approved {
		h.Message = "The person approved it. " + h.Message
	}
	return h, nil
}

func textResult(text string, structured any) map[string]any {
	r := map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
	if structured != nil {
		r["structuredContent"] = structured
	}
	return r
}

// confirm and cancel are the gcost_confirm and gcost_cancel tools.
func confirm(id string, exit *int, command string) map[string]any {
	led, err := ledger.Open()
	if err != nil {
		return toolError("gcost can't open its ledger: " + err.Error())
	}
	if command != "" {
		if w := parse.Commands(command); len(w) == 1 {
			command = app.Canonical(w[0])
		}
	}
	e, done, warning, err := led.Confirm(id, exit, command)
	pre := ""
	if warning != "" {
		pre = "Warning: " + warning + ". "
	}
	switch {
	case errors.Is(err, ledger.ErrUnknownHold):
		return toolError("No hold " + strconv.Quote(id) + " in the ledger. Use the hold_id " + ToolName + " returned.")
	case errors.Is(err, ledger.ErrExpiredHold):
		return toolError(pre + "Hold " + id + " had expired (holds last " + ledger.HoldTTL().String() + "). Recorded as " + string(e.State) + " anyway, so what ran is counted. Confirm right after the command ends.")
	case err != nil:
		return toolError("gcost can't record it: " + err.Error())
	case !done && e.State == ledger.Cancelled:
		return toolError("Hold " + id + " was cancelled; nothing recorded. If the command did run, estimate it again and confirm the new hold.")
	case !done:
		return textResult(pre+"Hold "+id+" was already confirmed ("+string(e.State)+"); nothing changed.", map[string]any{"hold_id": id, "state": e.State, "changed": false})
	}
	return textResult(fmt.Sprintf("%sHold %s confirmed: %s, %s counted.", pre, id, e.State, estimate.Money(e.Expected)),
		map[string]any{"hold_id": id, "state": e.State, "changed": true, "warning": warning})
}

func cancel(id string) map[string]any {
	led, err := ledger.Open()
	if err != nil {
		return toolError("gcost can't open its ledger: " + err.Error())
	}
	e, err := led.Cancel(id)
	switch {
	case errors.Is(err, ledger.ErrUnknownHold):
		return toolError("No hold " + strconv.Quote(id) + " in the ledger.")
	case errors.Is(err, ledger.ErrConfirmed):
		return toolError("Hold " + id + " was already confirmed (" + string(e.State) + "): the command ran, so it stays counted.")
	case err != nil:
		return toolError("gcost can't record it: " + err.Error())
	}
	return textResult("Hold "+id+" released; it no longer counts.", map[string]any{"hold_id": id, "state": e.State})
}

func (s *session) handle(req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Elicitation json.RawMessage `json:"elicitation"`
			} `json:"capabilities"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.elicit = len(p.Capabilities.Elicitation) > 0 && string(p.Capabilities.Elicitation) != "null"
		v := p.ProtocolVersion
		if v == "" {
			v = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "gcost", "version": app.Version},
			"instructions": "Call " + ToolName + " before running any gcloud, gsutil or bq command that touches many files or much data, or creates, starts or resizes something billed: it places a hold. " +
				"Run the command, then call " + ConfirmName + " with the hold_id and exit code (or " + CancelName + " if you don't run it). Call " +
				SpendName + " before planning many commands, to see what's left of the person's budget.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{tool, confirmTool, cancelTool, spendTool}}, nil
	case "tools/call":
		var name struct {
			Name      string `json:"name"`
			Arguments struct {
				ExpectedCost *float64 `json:"expected_cost"`
				HoldID       string   `json:"hold_id"`
				ExitCode     *int     `json:"exit_code"`
				Command      string   `json:"command"`
			} `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &name) == nil {
			switch name.Name {
			case ConfirmName:
				return confirm(name.Arguments.HoldID, name.Arguments.ExitCode, name.Arguments.Command), nil
			case CancelName:
				return cancel(name.Arguments.HoldID), nil
			}
		}
		if name.Name == SpendName {
			st, err := SpendStatus(name.Arguments.ExpectedCost)
			if err != nil {
				return toolError("gcost can't read its ledger: " + err.Error()), nil
			}
			js, _ := json.Marshal(st)
			var structured map[string]any
			_ = json.Unmarshal(js, &structured)
			return map[string]any{
				"content":           []any{map[string]any{"type": "text", "text": st.text()}},
				"structuredContent": structured,
			}, nil
		}
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Command  string `json:"command"`
				Class    string `json:"class"`
				Location string `json:"location"`
				Objects  *int64 `json:"objects"`
				Bytes    *int64 `json:"bytes"`
				Offline  bool   `json:"offline"`
				NoHold   bool   `json:"no_hold"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name != ToolName {
			return nil, &rpcError{-32602, "unknown tool or bad arguments"}
		}
		words := parse.Commands(p.Arguments.Command)
		if len(words) != 1 {
			return toolError("give exactly one command (no pipes or ;)"), nil
		}
		f := app.DefaultFlags()
		f.Ov.Class, f.Ov.Location, f.Ov.NoLookup = p.Arguments.Class, p.Arguments.Location, p.Arguments.Offline
		f.Ov.Unexpanded = true
		if p.Arguments.Objects != nil {
			f.Ov.Objects = *p.Arguments.Objects
		}
		if p.Arguments.Bytes != nil {
			f.Ov.Bytes = *p.Arguments.Bytes
		}
		b, _, err := app.Estimate(words[0], f, Source)
		if err != nil {
			return toolError(err.Error()), nil
		}
		js, _ := json.Marshal(b)
		var structured map[string]any
		_ = json.Unmarshal(js, &structured)
		text := b.Text()
		if b.Kind != "not-storage" && b.Kind != "free" && b.Kind != "unpriced" && !p.Arguments.NoHold {
			e, w, note := app.Charge(b)
			gate, unknown := e, ""
			if b.Kind == "estimated" {
				gate = max(b.Limit(), e)
				if len(b.Unresolved) > 0 {
					unknown = b.UnresolvedText() + ", so the cost is unknown: worst case " + estimate.Money(b.Worst) + "."
				}
			}
			cmd := append([]string{"gcloud"}, app.GcloudArgs(words[0], true)...)
			h, err := s.hold(app.Key(words[0], b), app.BucketsIn(cmd), e, w, gate, note, unknown, app.Running(b), b.Lasts)
			if err != nil {
				text += "\ngcost can't place a hold or check the budget: " + err.Error() + "\n"
			} else {
				structured["hold"] = h
				structured["hold_id"] = h.ID
				text += "\n" + h.Message + "\n"
			}
		}
		return map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": text}},
			"structuredContent": structured,
		}, nil
	}
	return nil, &rpcError{-32601, fmt.Sprintf("method %q not found", req.Method)}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}
