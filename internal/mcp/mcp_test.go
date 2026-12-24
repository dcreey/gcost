package mcp

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/ledger"
)

func TestServe(t *testing.T) {
	t.Setenv("GCOST_HOME", t.TempDir())
	Source = &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")}, LocalSet: &facts.Local{Files: 10, Bytes: 10, Sizes: make([]int64, 10)}}
	defer func() { Source = nil }()
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"estimate_gcloud_storage_cost","arguments":{"command":"gcloud storage cp -r ./x gs://b","class":"ARCHIVE","location":"us-central1"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"estimate_gcloud_storage_cost","arguments":{"command":"a | b"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"nope"}`,
		`not json`,
	}, "\n")
	var out bytes.Buffer
	if err := Serve(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("want 6 replies (none for the notification), got %d:\n%s", len(lines), out.String())
	}
	var r []map[string]any
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		r = append(r, m)
	}
	if r[0]["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Error("initialize")
	}
	if l, _ := ledger.Open(); fileExists(l.Path) {
		t.Error("the estimate tool must record nothing")
	}
	if !strings.Contains(lines[1], ToolName) || !strings.Contains(lines[1], SpendName) {
		t.Error("tools/list")
	}
	res := r[2]["result"].(map[string]any)
	sc := res["structuredContent"].(map[string]any)
	if sc["kind"] != "estimated" || sc["confidence"] == nil || !strings.Contains(lines[2], "storage.buckets.get") {
		t.Errorf("call: %s", lines[2])
	}
	if r[3]["result"].(map[string]any)["isError"] != true {
		t.Error("a pipeline must be refused")
	}
	if r[4]["error"] == nil || r[5]["error"] == nil {
		t.Error("errors")
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func call(t *testing.T, line string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(strings.NewReader(line), &out); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err, out.String())
	}
	return m["result"].(map[string]any)
}

func TestSpendStatus(t *testing.T) {
	t.Setenv("GCOST_HOME", t.TempDir())
	t.Setenv("GCOST_BUDGET", "5/day,20/week")
	t.Setenv("GCOST_MAX", "")
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	t.Setenv("GCOST_NOW", now.Format(time.RFC3339))
	l, _ := ledger.Open()
	l.Add(ledger.Entry{Time: now.Add(-time.Hour), State: ledger.Ran, Expected: 3, Worst: 4, Command: "gcloud storage cp a gs://b", Bucket: "b"})
	l.Add(ledger.Entry{Time: now.Add(-2 * 24 * time.Hour), State: ledger.Ran, Expected: 10, Command: "x"})
	before, _ := os.ReadFile(l.Path)

	res := call(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{"expected_cost":1.5}}}`)
	sc := res["structuredContent"].(map[string]any)
	limits := sc["limits"].([]any)
	if len(limits) != 2 || limits[0].(map[string]any)["left"].(float64) != 2 || limits[1].(map[string]any)["left"].(float64) != 7 {
		t.Fatalf("limits: %v", limits)
	}
	c := sc["check"].(map[string]any)
	if c["allowed"] != true || c["wouldAsk"] != true {
		t.Errorf("1.50 fits ($2 left today) but is above the $1 ask limit: %v", c)
	}
	res = call(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{"expected_cost":2.5}}}`)
	c = res["structuredContent"].(map[string]any)["check"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if c["allowed"] != false || len(c["over"].([]any)) != 1 || !strings.Contains(text, "would be refused") || !strings.Contains(text, "Only the person can raise it") {
		t.Errorf("2.50 is over today's $5: %v\n%s", c, text)
	}
	if res := call(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{}}}`); res["structuredContent"].(map[string]any)["check"] != nil {
		t.Error("no expected_cost, no check")
	}
	if after, _ := os.ReadFile(l.Path); string(after) != string(before) {
		t.Error("gcost_spend_status wrote to the ledger")
	}
}
