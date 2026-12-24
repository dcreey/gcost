// Package mcp is a minimal Model Context Protocol server on stdio (JSON-RPC 2.0, one message
// per line) with two read-only tools: estimate a gcloud storage command (it never runs it), and
// report spend against the person's budget. Neither writes to the ledger.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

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
	"description": "Read-only: what gcost has let run so far (from its local ledger) in each window, the person's spending limits " +
		"(GCOST_BUDGET) and how much is left. Give expected_cost to check whether a command or a whole batch of that expected cost " +
		"would fit the budget, before you plan it. Records nothing. Only the person can raise a limit.",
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

// Check says whether spending ExpectedCost more fits the budget.
type Check struct {
	ExpectedCost float64  `json:"expectedCost"`
	Allowed      bool     `json:"allowed"`  // within every limit (session limits are left to the hook)
	Over         []string `json:"over"`     // the limits it would break
	WouldAsk     bool     `json:"wouldAsk"` // above GCOST_MAX, so the hook would ask the person first
	AskLimit     float64  `json:"askLimit"` // GCOST_MAX, default $1
}

// SpendStatus builds the answer. It reads the ledger and writes nothing.
func SpendStatus(cost *float64) (*Status, error) {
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
	now := led.Now()
	st := &Status{Summary: ledger.Summarize(led.Path, entries, limits, now, nil)}
	if cost != nil {
		c := &Check{ExpectedCost: *cost, Over: []string{}, AskLimit: 1}
		if f := app.DefaultFlags(); f.MaxCost >= 0 {
			c.AskLimit = f.MaxCost
		}
		for _, o := range ledger.Check(entries, limits, now, "", *cost) {
			c.Over = append(c.Over, o.String())
		}
		c.Allowed = len(c.Over) == 0
		c.WouldAsk = *cost > c.AskLimit
		st.Check = c
	}
	return st, nil
}

func (s *Status) text() string {
	t := s.Summary.Text(ledger.Clock())
	if c := s.Check; c != nil {
		switch {
		case !c.Allowed:
			t += fmt.Sprintf("\nA command expected to cost %s would be refused: %s.\n%s\n", estimate.Money(c.ExpectedCost), strings.Join(c.Over, "; "), ledger.RaiseHint)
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
		"Never runs the command and never lists a bucket. Ask the person before running anything whose estimate is above $1.",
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

// Serve answers requests until in closes.
func Serve(in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			continue // a notification: no reply
		}
		res, rerr := handle(req)
		_ = enc.Encode(response{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
	}
	return sc.Err()
}

func handle(req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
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
		return map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": b.Text()}},
			"structuredContent": structured,
		}, nil
	}
	return nil, &rpcError{-32601, fmt.Sprintf("method %q not found", req.Method)}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}
