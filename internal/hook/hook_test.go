package hook

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/pricing"
)

func runHook(t *testing.T, cmd string) string {
	t.Helper()
	var out, errb bytes.Buffer
	in := `{"tool_name":"Bash","tool_input":{"command":` + quote(cmd) + `}}`
	if code := Run(strings.NewReader(in), &out, &errb); code != 0 {
		t.Fatalf("hook exit %d", code)
	}
	return out.String()
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

func TestHook(t *testing.T) {
	arch := &facts.Bucket{Name: "big", Class: "ARCHIVE", ClassKnown: true, LocationKnown: true, Location: pricing.Location{Name: "us-central1", Type: "region"},
		SoftDeleteDays: 7, Objects: 0, Bytes: 0, LookupOps: 1, ProjectNumber: "1", Source: "fake"}
	sizes := make([]int64, 70000)
	for i := range sizes {
		sizes[i] = 800_000
	}
	Source = &facts.Fake{Buckets: map[string]*facts.Bucket{"big": arch}, Count: map[string][3]int64{"big": {0, 0, 0}},
		LocalSet: &facts.Local{Files: 70000, Bytes: 56e9, Sizes: sizes}}
	defer func() { Source = nil }()
	t.Setenv("GCOST_MAX", "1")
	out := runHook(t, "cd /tmp && gcloud storage cp -r ./photos gs://big")
	if !strings.Contains(out, `"permissionDecision":"ask"`) || !strings.Contains(out, "Uploads") {
		t.Fatalf("expensive command must ask: %s", out)
	}
	if out := runHook(t, "ls -la"); out != "" {
		t.Errorf("non-gcloud command: %q", out)
	}
	if out := runHook(t, "gcloud storage buckets describe gs://big"); out != "" {
		t.Errorf("trivial command: %q", out)
	}
	if out := runHook(t, "gcloud storage buckets relocate gs://big --location=us"); !strings.Contains(out, "ask") {
		t.Errorf("unestimated command must ask: %q", out)
	}
	t.Setenv("GCOST_MAX", "100")
	if out := runHook(t, "gcloud storage cp -r ./photos gs://big"); out != "" {
		t.Errorf("under the limit stays silent: %q", out)
	}
	var o bytes.Buffer
	if Run(strings.NewReader("garbage"), &o, &o) != 0 || o.Len() != 0 {
		t.Error("bad input must not block")
	}
}
