package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dcreey/gcost/internal/facts"
)

func TestServe(t *testing.T) {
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
	if !strings.Contains(lines[1], ToolName) {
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
