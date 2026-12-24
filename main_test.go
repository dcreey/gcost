package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func runCLI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

var photo = []string{"--offline", "--class", "ARCHIVE", "--location", "us-central1", "--local-files", "70000", "--local-bytes", "56GB"}

func TestEstimateCommand(t *testing.T) {
	code, out, _ := runCLI(append(append([]string{"estimate"}, photo...), "gcloud", "storage", "cp", "-r", "./photos", "gs://bucket")...)
	if code != 0 || !strings.Contains(out, "Uploads, 1 per file") || !strings.Contains(out, "Expected total") {
		t.Fatalf("%d\n%s", code, out)
	}
	code, out, _ = runCLI(append(append([]string{"estimate", "--json"}, photo...), "cp", "-r", "./photos", "gs://bucket")...)
	var b map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &b) != nil {
		t.Fatalf("json: %d %s", code, out)
	}
	for _, k := range []string{"confidence", "assumptions", "min", "expected", "max", "lines", "unknowns"} {
		if _, ok := b[k]; !ok {
			t.Errorf("JSON lacks %q", k)
		}
	}
	if e := b["expected"].(float64); e < 4 || e > 4.6 {
		t.Errorf("expected %v", e)
	}
}

func TestMaxCostAbortsWithItsOwnCode(t *testing.T) {
	code, _, errs := runCLI(append(append([]string{"--max-cost", "1"}, photo...), "cp", "-r", "./photos", "gs://bucket")...)
	if code != exitOverMax || !strings.Contains(errs, "not run") {
		t.Fatalf("code %d: %s", code, errs)
	}
	// Low confidence (class unknown): the worst case is compared.
	code, _, errs = runCLI("--max-cost", "1", "--offline", "--local-files", "70000", "--local-bytes", "56GB", "cp", "-r", "./photos", "gs://bucket")
	if code != exitOverMax || !strings.Contains(errs, "worst case") {
		t.Fatalf("code %d: %s", code, errs)
	}
}

func TestNotEstimatedNeedsYes(t *testing.T) {
	code, _, errs := runCLI("--max-cost", "5", "--offline", "storage", "buckets", "relocate", "gs://b", "--location=us")
	if code != exitNotEstimated || !strings.Contains(errs, "NOT ESTIMATED") {
		t.Fatalf("code %d: %s", code, errs)
	}
}

func TestNobodyToAsk(t *testing.T) {
	code, _, errs := runCLI(append(photo, "cp", "-r", "./photos", "gs://bucket")...)
	if code != exitDeclined || !strings.Contains(errs, "nobody to ask") {
		t.Fatalf("code %d: %s", code, errs)
	}
}

func TestUsage(t *testing.T) {
	if code, _, _ := runCLI(); code != exitUsage {
		t.Error(code)
	}
	if code, _, _ := runCLI("estimate"); code != exitUsage {
		t.Error(code)
	}
	if code, out, _ := runCLI("version"); code != 0 || !strings.HasPrefix(out, "gcost") {
		t.Error(code, out)
	}
	if code, _, _ := runCLI("--max-cost"); code != exitUsage {
		t.Error("a flag without its value is a usage error")
	}
}

func TestGcloudArgs(t *testing.T) {
	for _, c := range []struct {
		in      string
		storage bool
		want    string
	}{
		{"cp -r a gs://b", true, "storage cp -r a gs://b"},
		{"gcloud storage cp a gs://b", true, "storage cp a gs://b"},
		{"gcloud --project p storage ls", true, "--project p storage ls"},
		{"gcloud config set storage/parallel_composite_upload_enabled False", false, "config set storage/parallel_composite_upload_enabled False"},
	} {
		if got := strings.Join(gcloudArgs(strings.Fields(c.in), c.storage), " "); got != c.want {
			t.Errorf("%q -> %q, want %q", c.in, got, c.want)
		}
	}
}
