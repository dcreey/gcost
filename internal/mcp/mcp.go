// Package mcp is a minimal Model Context Protocol server on stdio (JSON-RPC 2.0, one message
// per line) with one tool: estimate a gcloud storage command. It never runs the command.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/facts"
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

// ToolName is the one tool.
const ToolName = "estimate_gcloud_storage_cost"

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
			"instructions":    "Call " + ToolName + " before running any gcloud storage command that touches many files or bytes.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{tool}}, nil
	case "tools/call":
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
