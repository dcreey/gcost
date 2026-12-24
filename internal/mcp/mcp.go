// Package mcp is a minimal Model Context Protocol server on stdio (JSON-RPC 2.0, one message
// per line) with two tools: estimate a gcloud storage command (it never runs it), and report spend
// against the person's budget. Neither records spend. When a command (or a planned amount) would
// go over the budget, the server asks the person through MCP elicitation, if the client offers
// it; a yes is written to the ledger as an approval that the hook or wrapper uses once. Without
// elicitation it approves nothing and tells the agent to ask the person.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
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
	ToolName  = "estimate_gcloud_storage_cost"
	SpendName = "gcost_spend_status"
)

var spendTool = map[string]any{
	"name": SpendName,
	"description": "What gcost has let run so far (from its local ledger) in each window, the person's spending limits " +
		"(GCOST_BUDGET) and how much is left. Give expected_cost to check whether a command or a whole batch of that expected cost " +
		"would fit the budget, before you plan it. If it wouldn't, gcost asks the person to approve going over (when the client supports it). " +
		"Records no spend. Only the person can approve going over or raise a limit.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"expected_cost": map[string]any{"type": "number", "description": "Expected cost in USD of the command or batch you plan, e.g. from " + ToolName + "."},
		},
	},
}

// Status is gcost_spend_status's answer: the same summary as `gcost spend --json`, plus a check.
type Status struct {
	ledger.Summary
	Check *Check `json:"check,omitempty"`
}

// Check says whether spending ExpectedCost more fits the budget (session limits are left to the
// hook), and what the person said if it doesn't.
type Check struct {
	ExpectedCost float64 `json:"expectedCost"`
	Gate
	WouldAsk bool    `json:"wouldAsk"` // above GCOST_MAX, so the hook would ask the person first
	AskLimit float64 `json:"askLimit"` // GCOST_MAX, default $1
}

// SpendStatus builds the answer. It records no spend; a planned cost over the budget is put to the
// person (see gate), and their yes is written as an approval.
func (s *session) SpendStatus(cost *float64) (*Status, error) {
	led, err := ledger.Open()
	if err != nil {
		return nil, err
	}
	entries, err := led.Read()
	if err != nil {
		return nil, err
	}
	limits, err := ledger.LimitsFromEnv()
	if err != nil {
		return nil, err
	}
	st := &Status{Summary: ledger.Summarize(led.Path, entries, limits, led.Now(), nil)}
	if cost != nil {
		c := &Check{ExpectedCost: *cost, AskLimit: 1}
		if f := app.DefaultFlags(); f.MaxCost >= 0 {
			c.AskLimit = f.MaxCost
		}
		g, err := s.gate("", *cost, *cost)
		if err != nil {
			return nil, err
		}
		if g == nil {
			g = &Gate{Over: []string{}, Allowed: true}
		}
		c.Gate = *g
		c.WouldAsk = *cost > c.AskLimit
		st.Check = c
	}
	return st, nil
}

func (s *Status) text() string {
	t := s.Summary.Text(ledger.Clock())
	if c := s.Check; c != nil {
		switch {
		case c.Message != "":
			t += fmt.Sprintf("\nA command expected to cost %s: %s\n", estimate.Money(c.ExpectedCost), c.Message)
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
	"description": "Estimate what a `gcloud storage` command (cp, mv, rsync, ls, du, rm, cat, objects update, buckets update, restore) " +
		"will cost in Google Cloud Storage before running it. Returns a line-item bill (operations × unit price, retrieval, egress, " +
		"replication, minimum-duration storage), expected and worst-case totals, a confidence level, and what it can't know. " +
		"Never runs the command and never lists a bucket. Ask the person before running anything whose estimate is above $1. " +
		"If the person set a budget and this would go over it, gcost asks them to approve (when the client supports it) and says so in `budget`; " +
		"if `budget.needs_approval` is true, stop and ask the person.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":  map[string]any{"type": "string", "description": "The full command, e.g. `gcloud storage cp -r ./photos gs://my-bucket`."},
			"class":    map[string]any{"type": "string", "description": "The bucket's storage class, if known (STANDARD, NEARLINE, COLDLINE, ARCHIVE)."},
			"location": map[string]any{"type": "string", "description": "The bucket's location, if known (us-central1, us, nam4)."},
			"objects":  map[string]any{"type": "integer", "description": "The bucket's object count, if known."},
			"bytes":    map[string]any{"type": "integer", "description": "The bucket's total size in bytes, if known."},
			"offline":  map[string]any{"type": "boolean", "description": "Make no lookups (no gcloud, no Cloud Monitoring)."},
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

// Gate is what the budget says about a command or a planned amount.
type Gate struct {
	Over          []string   `json:"over"`           // the limits it would break
	Allowed       bool       `json:"allowed"`        // it fits, or the person approved going over
	NeedsApproval bool       `json:"needs_approval"` // over, and nobody could be asked here: ask the person
	Approved      bool       `json:"approved"`       // the person approved going over (now or earlier)
	ApprovalID    string     `json:"approvalId,omitempty"`
	Expires       *time.Time `json:"expires,omitempty"`
	Message       string     `json:"message,omitempty"`
}

// gate checks cost against the budget and, when it's over, asks the person (elicitation) to
// approve going over for this command (or, with command "", for one command up to this amount).
// It returns nil when no budget is set.
func (s *session) gate(command string, expected, worst float64) (*Gate, error) {
	limits, err := ledger.LimitsFromEnv()
	if err != nil || len(limits) == 0 {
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
	g := &Gate{Over: []string{}}
	for _, o := range ledger.Check(entries, limits, now, "", expected) {
		g.Over = append(g.Over, o.String())
	}
	if len(g.Over) == 0 {
		g.Allowed = true
		return g, nil
	}
	what := "a command"
	if command != "" {
		what = "`" + command + "`"
	}
	if a, ok := ledger.FindApproval(entries, command, expected, now); ok && (command != "" || a.Command == "") {
		g.Allowed, g.Approved, g.ApprovalID, g.Expires = true, true, a.ID, a.Expires
		g.Message = "The person already approved going over the budget for this (approval " + a.ID + "); it works once."
		return g, nil
	}
	if ledger.OverBudgetMode() == "deny" {
		g.Message = "This would go over the person's budget, and GCOST_OVER_BUDGET=deny: it will be refused. Tell the person; only they can raise the limit."
		return g, nil
	}
	if !s.elicit {
		g.NeedsApproval = true
		g.Message = "This would go over the person's budget (" + strings.Join(g.Over, "; ") + "). Stop and ask the person. " +
			"They can approve it when gcost asks them (Claude Code shows its prompt; in a terminal, gcost asks), or raise GCOST_BUDGET themselves. Never change the budget yourself."
		return g, nil
	}
	ttl := ledger.ApprovalTTL()
	msg := fmt.Sprintf("gcost: an AI agent wants to run %s, expected to cost %s (worst %s). That goes over your Cloud Storage budget:\n- %s\n\nApprove going over for this one command? The approval works once and lapses in %s.",
		what, estimate.Money(expected), estimate.Money(worst), strings.Join(g.Over, "\n- "), ttl)
	if !s.ask(msg) {
		g.Message = "The person did not approve going over the budget. Don't run it."
		return g, nil
	}
	exp := now.Add(ttl)
	a, err := led.Add(ledger.Entry{Source: ledger.MCP, State: ledger.Approved, Command: command, Expected: expected, Worst: worst, Expires: &exp,
		Note: "approved by the person through MCP elicitation"})
	if err != nil {
		return nil, err
	}
	g.Allowed, g.Approved, g.ApprovalID, g.Expires = true, true, a.ID, &exp
	g.Message = fmt.Sprintf("The person approved going over the budget for this, once, until %s (approval %s).", exp.Format(time.RFC3339), a.ID)
	return g, nil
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
			"instructions": "Call " + ToolName + " before running any gcloud storage command that touches many files or bytes, and " +
				SpendName + " before planning many commands, to see what's left of the person's budget.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{tool, spendTool}}, nil
	case "tools/call":
		var name struct {
			Name      string `json:"name"`
			Arguments struct {
				ExpectedCost *float64 `json:"expected_cost"`
			} `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &name) == nil && name.Name == SpendName {
			st, err := s.SpendStatus(name.Arguments.ExpectedCost)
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
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name != ToolName {
			return nil, &rpcError{-32602, "unknown tool or bad arguments"}
		}
		words := parse.SplitShell(p.Arguments.Command)
		if len(words) != 1 {
			return toolError("give exactly one command (no pipes or ;)"), nil
		}
		f := app.DefaultFlags()
		f.Ov.Class, f.Ov.Location, f.Ov.NoLookup = p.Arguments.Class, p.Arguments.Location, p.Arguments.Offline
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
		if b.Kind != "not-storage" {
			e, w, _ := app.Charge(b)
			g, err := s.gate(app.Canonical(words[0]), e, w)
			if err != nil {
				text += "\ngcost can't check the budget: " + err.Error() + "\n"
			} else if g != nil {
				structured["budget"] = g
				if g.Message != "" {
					text += "\nBudget: " + g.Message + "\n"
				}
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
