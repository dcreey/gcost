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
	if math.Abs(b.Expected-11.3687) > 0.001 || !strings.HasPrefix(b.Key, "project=p location=us query=") {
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
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1000, Tables: 3, Statement: "SELECT", Location: "US"}}}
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
	f = &facts.Fake{DryRuns: map[string]*facts.DryRun{"SELECT * FROM t": {Bytes: 5e9, Tables: 1, Statement: "SELECT", Location: "me-central2"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", "SELECT * FROM t"}, bqTable(t)); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "me-central2") {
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

// Multi-region BigQuery on-demand pricing: EU, Europe, and Asia regions use their region-specific
// rates from data/rates.json, while unpriced regions ask.
func TestBQMultiRegion(t *testing.T) {
	q := "SELECT * FROM ds.t"
	for loc, perTiB := range map[string]float64{
		"EU":              6.25,
		"europe-west1":    7.50,
		"asia-northeast1": 7.50,
		"asia-southeast1": 8.4375,
	} {
		f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1 << 40, Tables: 1, Statement: "SELECT", Project: "p", Location: loc}}}
		b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", "--location=" + loc, q}, bqTable(t))
		if b.Kind != "estimated" || math.Abs(b.Expected-perTiB) > 1e-9 {
			t.Errorf("%s: kind=%s expected=%v want=%v (%s)", loc, b.Kind, b.Expected, perTiB, b.Reason)
		}
	}
	// bq load cites the requested location's active logical storage rate.
	b := (&Estimator{}).BigQuery(strings.Fields("bq load --location=europe-west1 ds.t ./a.csv"), bqTable(t))
	if b.Kind != "not-estimated" || !strings.Contains(b.Reason, "europe-west1") {
		t.Errorf("load in europe-west1: %s %s", b.Kind, b.Reason)
	}
}

// A query from --flagfile: the text's hash is in the key, so an approval covers that text only.
func TestBQFlagfile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "q.sql")
	os.WriteFile(p, []byte("SELECT * FROM ds.t\n"), 0o644)
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{"SELECT * FROM ds.t": {Bytes: 1 << 30, Tables: 1, Statement: "SELECT", Project: "p", Location: "US"}}}
	b := bq(t, f, "bq query --flagfile="+p)
	k1 := b.Key
	os.WriteFile(p, []byte("SELECT * FROM ds.other\n"), 0o644)
	f.DryRuns["SELECT * FROM ds.other"] = &facts.DryRun{Bytes: 1 << 30, Tables: 1, Statement: "SELECT", Project: "p", Location: "US"}
	if b2 := bq(t, f, "bq query --flagfile="+p); b2.Key == k1 || b2.Kind != "estimated" {
		t.Fatalf("%q %q", k1, b2.Key)
	}
	// A flagfile that sets flags, or a flagfile with inline text, or with another command: asks.
	os.WriteFile(p, []byte("--destination_table=d.t\nSELECT 1\n"), 0o644)
	if b := bq(t, f, "bq query --flagfile="+p); b.Kind != "not-estimated" {
		t.Fatalf("flags in a flagfile: %s", b.Kind)
	}
	for _, l := range []string{"bq --flagfile=" + p, "bq query --flagfile=" + p + " SELECT"} {
		if k := BQKind(strings.Fields(l)); k != "ask" {
			t.Errorf("%s: %s", l, k)
		}
	}
}

// Fail closed on what gcost can't read: an unknown flag before a word may make that word the
// command (or swallow it), so it asks, never "free" or "unpriced".
func TestBQUnknownFlagsAsk(t *testing.T) {
	for _, l := range []string{"bq --some_new_flag ls query", "bq --some_new_flag x query SELECT", "bq query --new_flag x SELECT"} {
		if k := BQKind(strings.Fields(l)); k != "ask" {
			t.Errorf("%s: %s", l, k)
		}
	}
	if k := BQKind(strings.Fields("bq ls --max_results 10 ds")); k != "free" {
		t.Errorf("ls with a known value flag: %s", k)
	}
}

// Statement types the analysis rate doesn't settle ask; a lower-bound figure asks; a cached
// dry run says so.
func TestBQStatementsAndAccuracy(t *testing.T) {
	q := "x"
	for st, want := range map[string]string{"SELECT": "estimated", "MERGE": "estimated", "CREATE_TABLE": "estimated",
		"SCRIPT": "ask", "CALL": "ask", "EXPORT_DATA": "ask", "CREATE_MODEL": "ask", "": "ask",
		"CREATE_MATERIALIZED_VIEW": "ask", "CREATE_CAPACITY": "ask", "CREATE_RESERVATION": "ask", "CREATE_SEARCH_INDEX": "ask"} {
		f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1 << 30, Tables: 1, Statement: st, Location: "US"}}}
		b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", q}, bqTable(t))
		got := "estimated"
		if b.Kind != "estimated" || len(b.Unresolved) > 0 {
			got = "ask"
		}
		if got != want {
			t.Errorf("%q: %s (%s %v)", st, got, b.Kind, b.Unresolved)
		}
	}
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1 << 30, Tables: 1, Statement: "SELECT", Location: "US", Accuracy: "LOWER_BOUND"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", q}, bqTable(t)); b.Kind == "estimated" && len(b.Unresolved) == 0 {
		t.Error("priced a lower bound")
	}
	f = &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1 << 30, Tables: 1, Statement: "SELECT", Location: "US", From: "from cache, 3h old"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", q}, bqTable(t)); b.Confidence != Medium || !strings.Contains(strings.Join(b.Assumptions, " "), "from cache, 3h old") {
		t.Errorf("cache age: %s %v", b.Confidence, b.Assumptions)
	}
	// --maximum_bytes_billed=0 means no limit, not a $0 worst case.
	if b := bq(t, &facts.Fake{}, "bq query --maximum_bytes_billed=0"); b.Kind != "not-estimated" {
		t.Errorf("mbb 0: %s %v", b.Kind, b.Worst)
	}
}

// Backticks and $ are literal once the shell has run (the wrapper); only a line seen before the
// shell (hook, MCP) treats them as unknown.
func TestBQBackticks(t *testing.T) {
	q := "SELECT * FROM `p.ds.t` WHERE JSON_VALUE(j, '$.a') = 1"
	f := &facts.Fake{DryRuns: map[string]*facts.DryRun{q: {Bytes: 1 << 30, Tables: 1, Statement: "SELECT", Location: "US"}}}
	if b := (&Estimator{F: f}).BigQuery([]string{"bq", "query", q}, bqTable(t)); b.Kind != "estimated" || len(b.Unresolved) > 0 {
		t.Fatalf("expanded: %s %v", b.Kind, b.Unresolved)
	}
	if b := (&Estimator{F: f, Ov: Overrides{Unexpanded: true}}).BigQuery([]string{"bq", "query", q}, bqTable(t)); b.Kind == "estimated" && len(b.Unresolved) == 0 {
		t.Fatal("unexpanded: priced a line the shell may still change")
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
