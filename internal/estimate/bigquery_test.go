package estimate

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/rates"
	"github.com/dcreey/gcost/internal/realbin"
)

func bqTable(t *testing.T) *rates.Table {
	rt, err := rates.Load()
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func bq(t *testing.T, f *facts.Fake, line string) *Bill {
	t.Helper()
	b := (&Estimator{F: f}).BigQuery(strings.Fields(line), bqTable(t))
	for _, args := range f.BQArgs { // every lookup gcost made is on its allow-list: a dry run
		if err := realbin.Allowed("bq", args); err != nil {
			t.Fatalf("gcost ran %q: %v", args, err)
		}
	}
	return b
}

func TestBQKinds(t *testing.T) {
	for line, want := range map[string]string{
		"bq ls": "free", "bq show ds.t": "free", "bq head -n 10 ds.t": "free", "bq rm -f -t ds.t": "free",
		"bq --project_id=p ls": "free", "bq mk -d ds": "free", "bq mk -t ds.t a:STRING": "free",
		"bq get-iam-policy ds": "free", "bq query --dry_run 'SELECT 1'": "free", "bq": "free",
		"bq query --use_legacy_sql=false 'SELECT 1'": "query",
		"bq load ds.t ./a.csv":                       "ask", "bq cp ds.a ds.b": "ask", "bq extract ds.t gs://b/x": "ask",
		"bq mk --reservation --slots=100 r": "ask", "bq mk --transfer_config --data_source=x": "ask",
		"bq insert ds.t rows.json": "ask", "bq shell": "ask", "bq update --expiration 3600 ds.t": "ask",
		"bq frobnicate": "unpriced",
	} {
		if got := BQKind(strings.Fields(line)); got != want {
			t.Errorf("%s: %s, want %s", line, got, want)
		}
	}
}

// 2 TB scanned in the US: 2e12 bytes = 1.819 TiB at $6.25 = $11.37.
func TestBQQueryPriced(t *testing.T) {
	q := "SELECT * FROM ds.big"
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 2e12, Tables: 1, Statement: "SELECT", Project: "p", Location: "US"}}}
	b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", "--nouse_legacy_sql", q}, bqTable(t))
	want := math.Ceil(2e12/(1<<20)) * (1 << 20) / (1 << 40) * 6.25
	if b.Kind != "estimated" || math.Abs(b.Expected-want) > 1e-9 || b.Worst != b.Expected || len(b.Unresolved) != 0 {
		t.Fatalf("%s: %v %v %v\n%s", b.Kind, b.Expected, want, b.Unresolved, b.Text())
	}
	if math.Abs(b.Expected-11.3687) > 0.001 || b.Key != "project=p location=us" {
		t.Fatalf("%v %q", b.Expected, b.Key)
	}
	if len(f.Calls) != 1 || !strings.Contains(f.Calls[0], "query --dry_run --use_legacy_sql=false "+q) {
		t.Fatalf("%q", f.Calls)
	}
	t.Log("\n" + b.Text())
}

// 10 MB minimum per table referenced (3 tables: 30 MiB billed for a 1 KB query).
func TestBQMinimum(t *testing.T) {
	q := "SELECT a FROM x JOIN y JOIN z"
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1000, Tables: 3, Location: "US"}}}
	b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", q}, bqTable(t))
	if want := 30.0 * (1 << 20) / (1 << 40) * 6.25; math.Abs(b.Expected-want) > 1e-12 {
		t.Fatalf("%v want %v", b.Expected, want)
	}
}

func TestBQUnknowns(t *testing.T) {
	f := &facts.Fake{}
	// From stdin: unknown; with --maximum_bytes_billed, that's the worst case.
	if b := bq(t, f, "bq query --nouse_legacy_sql"); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "stdin") {
		t.Fatalf("%s %s", b.Kind, b.Reason)
	}
	b := bq(t, f, "bq query --maximum_bytes_billed=1099511627776")
	if b.Kind != "estimated" || len(b.Unresolved) != 1 || math.Abs(b.Worst-6.25) > 1e-9 || b.Expected != 0 {
		t.Fatalf("%s %v %v %v", b.Kind, b.Worst, b.Expected, b.Unresolved)
	}
	if len(f.Calls) != 0 {
		t.Fatalf("a stdin query was looked up: %q", f.Calls)
	}
	// The dry run fails: unknown, and gcost says to add --maximum_bytes_billed.
	f.DryRunErr = &facts.LookupError{Kind: facts.NotSignedIn, Msg: "not signed in"}
	b = (&Estimator{F: f}).BigQuery([]string{"bq", "query", "SELECT 1"}, bqTable(t))
	if b.Kind != "not-estimated" || !strings.Contains(b.Reason, "--maximum_bytes_billed") {
		t.Fatalf("%s %s", b.Kind, b.Reason)
	}
	// 0 bytes over tables (row-level security, external tables): unknown, never free.
	f = &facts.Fake{DryRuns: map[string]*facts.DryRun{"SELECT * FROM s": {Bytes: 0, Tables: 1, Location: "US"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", "SELECT * FROM s"}, bqTable(t)); b.Kind != "not-estimated" {
		t.Fatalf("0 bytes: %s %v", b.Kind, b.Expected)
	}
	// A location gcost has no price for: asks.
	f = &facts.Fake{DryRuns: map[string]*facts.DryRun{"SELECT * FROM t": {Bytes: 5e9, Tables: 1, Location: "asia-northeast1"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", "SELECT * FROM t"}, bqTable(t)); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "asia-northeast1") {
		t.Fatalf("%s %s", b.Kind, b.Reason)
	}
	// A shell variable in the query (the hook sees the line before the shell expands it).
	if b := bq(t, &facts.Fake{}, "bq query $Q"); b.Kind != "not-estimated" {
		t.Fatalf("%s", b.Kind)
	}
	// A scheduled query: asks.
	if b := bq(t, &facts.Fake{}, "bq query --schedule=every_24_hours SELECT"); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "scheduled") {
		t.Fatalf("%s %s", b.Kind, b.Reason)
	}
}

// A query from --flagfile: the text's hash is in the key, so an approval covers that text only.
func TestBQFlagfile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "q.sql")
	os.WriteFile(p, []byte("SELECT * FROM ds.t\n"), 0o644)
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{"SELECT * FROM ds.t": {Bytes: 1 << 30, Tables: 1, Project: "p", Location: "US"}}}
	b := bq(t, f, "bq query --flagfile="+p)
	k1 := b.Key
	os.WriteFile(p, []byte("SELECT * FROM ds.other\n"), 0o644)
	f.DryRuns["SELECT * FROM ds.other"] = &facts.DryRun{Bytes: 1 << 30, Tables: 1, Project: "p", Location: "US"}
	if b2 := bq(t, f, "bq query --flagfile="+p); b2.Key == k1 || !strings.Contains(k1, "query-sha256=") {
		t.Fatalf("%q %q", k1, b2.Key)
	}
}

// A dry run answer that doesn't say it was a dry run is refused.
func TestParseDryRunRefusesARealRun(t *testing.T) {
	ok := `{"configuration":{"dryRun":true},"jobReference":{"projectId":"p","location":"US"},"statistics":{"totalBytesProcessed":"123","query":{"referencedTables":[{}],"statementType":"SELECT"}}}`
	if d, err := facts.ParseDryRun([]byte(ok)); err != nil || d.Bytes != 123 || d.Tables != 1 || d.Location != "US" {
		t.Fatal(d, err)
	}
	if _, err := facts.ParseDryRun([]byte(strings.Replace(ok, `"dryRun":true`, `"dryRun":false`, 1))); err == nil {
		t.Fatal("trusted a job that wasn't a dry run")
	}
}
