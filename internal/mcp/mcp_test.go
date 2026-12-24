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
	if c["allowed"] != false || c["needs_approval"] != true || len(c["over"].([]any)) != 1 || !strings.Contains(text, "Stop and ask the person") || !strings.Contains(text, "Never change the budget yourself") {
		t.Errorf("2.50 is over today's $5: %v\n%s", c, text)
	}
	if res := call(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{}}}`); res["structuredContent"].(map[string]any)["check"] != nil {
		t.Error("no expected_cost, no check")
	}
	if after, _ := os.ReadFile(l.Path); string(after) != string(before) {
		t.Error("gcost_spend_status wrote to the ledger")
	}
}

// serve runs a scripted client: each line in order, replies collected.
func serve(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var r []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err, l)
		}
		r = append(r, m)
	}
	return r
}

const (
	initElicit   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{}}}}`
	initNoElicit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`
	estimateCall = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"estimate_gcloud_storage_cost","arguments":{"command":"gcloud storage cp -r ./x gs://b","class":"ARCHIVE","location":"us-central1"}}}`
)

func elicitSetup(t *testing.T) *ledger.Ledger {
	t.Helper()
	t.Setenv("GCOST_HOME", t.TempDir())
	t.Setenv("GCOST_BUDGET", "1/day")
	t.Setenv("GCOST_OVER_BUDGET", "")
	t.Setenv("GCOST_NOW", "2026-12-24T12:00:00Z")
	t.Setenv("GCOST_APPROVAL_TTL", "")
	// 20,000 one-shot uploads into Archive: $1 of writes, over a $1 budget with the minimum storage.
	sizes := make([]int64, 20000)
	Source = &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")}, LocalSet: &facts.Local{Files: 20000, Bytes: 20000, Sizes: sizes}}
	t.Cleanup(func() { Source = nil })
	l, _ := ledger.Open()
	return l
}

func approvals(t *testing.T, l *ledger.Ledger) []ledger.Entry {
	t.Helper()
	es, _ := l.Read()
	var out []ledger.Entry
	for _, e := range es {
		if e.State == ledger.Approved {
			out = append(out, e)
		}
	}
	return out
}

func TestElicitationAccepted(t *testing.T) {
	l := elicitSetup(t)
	accept := `{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":true}}}`
	r := serve(t, initElicit, estimateCall, `{"jsonrpc":"2.0","id":9,"method":"ping"}`, accept)
	// Replies: initialize, the elicitation request, the tool result, then the ping kept while waiting.
	if len(r) != 4 || r[1]["method"] != "elicitation/create" || r[2]["id"].(float64) != 2 || r[3]["id"].(float64) != 9 {
		t.Fatalf("%v", r)
	}
	msg := r[1]["params"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, "over your Cloud Storage budget") || !strings.Contains(msg, "gcloud storage cp -r ./x gs://b") || !strings.Contains(msg, "works once") {
		t.Errorf("message: %s", msg)
	}
	b := r[2]["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any)
	if b["approved"] != true || b["allowed"] != true || b["approvalId"] == "" {
		t.Fatalf("budget: %v", b)
	}
	a := approvals(t, l)
	if len(a) != 1 || a[0].Command != "gcloud storage cp -r ./x gs://b" || a[0].Source != ledger.MCP || !a[0].Expires.Equal(time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)) || a[0].Counts() {
		t.Fatalf("approval: %+v", a)
	}
	// Asking again finds the same approval and doesn't ask the person twice.
	r = serve(t, initElicit, estimateCall)
	if len(r) != 2 || r[1]["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any)["approvalId"] != a[0].ID {
		t.Fatalf("%v", r)
	}
}

func TestElicitationDeclined(t *testing.T) {
	l := elicitSetup(t)
	for _, answer := range []string{
		`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"decline"}}`,
		`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"cancel"}}`,
		`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":false}}}`,
		`{"jsonrpc":"2.0","id":"gcost-elicit-1","error":{"code":-32601,"message":"no"}}`,
	} {
		r := serve(t, initElicit, estimateCall, answer)
		b := r[2]["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any)
		if b["approved"] != false || b["allowed"] != false || !strings.Contains(b["message"].(string), "did not approve") {
			t.Errorf("%s: %v", answer, b)
		}
	}
	if len(approvals(t, l)) != 0 {
		t.Fatal("nothing approved")
	}
}

func TestNoElicitationNeedsApproval(t *testing.T) {
	l := elicitSetup(t)
	r := serve(t, initNoElicit, estimateCall)
	if len(r) != 2 {
		t.Fatalf("no elicitation request without the capability: %v", r)
	}
	b := r[1]["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any)
	if b["needs_approval"] != true || b["approved"] != false || len(approvals(t, l)) != 0 {
		t.Fatalf("%v", b)
	}
	// Under the budget: no budget fuss at all.
	t.Setenv("GCOST_BUDGET", "100/day")
	r = serve(t, initNoElicit, estimateCall)
	if b := r[1]["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any); b["allowed"] != true || b["needs_approval"] != false {
		t.Fatalf("%v", b)
	}
}

func TestSpendStatusElicitsForAPlannedAmount(t *testing.T) {
	l := elicitSetup(t)
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{"expected_cost":3}}}`
	accept := `{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":true}}}`
	r := serve(t, initElicit, call, accept)
	c := r[2]["result"].(map[string]any)["structuredContent"].(map[string]any)["check"].(map[string]any)
	if c["approved"] != true {
		t.Fatalf("%v", c)
	}
	if a := approvals(t, l); len(a) != 1 || a[0].Command != "" || a[0].Expected != 3 {
		t.Fatalf("an amount approval: %+v", a)
	}
}
