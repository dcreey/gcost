package realbin

import (
	"strings"
	"testing"
)

// The allow-list: gcost's own cloud calls are free reads and bq dry runs, and nothing else.
func TestAllowed(t *testing.T) {
	ok := [][]string{
		{"gcloud", "storage", "buckets", "describe", "gs://b", "--format=json"},
		{"gcloud", "storage", "objects", "describe", "gs://b/o", "--format=json"},
		{"gcloud", "auth", "print-access-token"},
		{"bq", "--format=prettyjson", "query", "--dry_run", "SELECT 1"},
		{"bq", "--format=prettyjson", "--project_id=p", "--location=EU", "query", "--dry_run", "--use_legacy_sql=false", "--parameter=x:INT64:1", "SELECT * FROM t WHERE a = @x"},
	}
	for _, a := range ok {
		if err := Allowed(a[0], a[1:]); err != nil {
			t.Errorf("%q: %v", a, err)
		}
	}
	no := [][]string{
		{"gcloud", "storage", "ls", "gs://b"}, // listing is billed
		{"gcloud", "storage", "cp", "a", "gs://b"},
		{"gcloud", "compute", "instances", "list"},
		{"gcloud", "storage", "buckets"},
		{"gsutil", "ls"},
		{"bq", "query", "SELECT 1"},              // no dry run: would run
		{"bq", "query", "SELECT 1", "--dry_run"}, // query text must be last
		{"bq", "--dry_run", "query", "SELECT 1"}, // --dry_run must follow query
		{"bq", "query", "--dry_run", "--destination_table=d", "SELECT 1"},
		{"bq", "query", "--dry_run", "--maximum_bytes_billed=1", "SELECT 1"},
		{"bq", "query", "--dry_run", "--schedule=every 24 hours", "SELECT 1"},
		{"bq", "query", "--dry_run", "--project_id", "p", "SELECT 1"}, // a value as its own word
		{"bq", "query", "--dry_run", "SELECT 1", "SELECT 2"},
		{"bq", "load", "--dry_run", "d.t", "f.csv"},
		{"bq", "ls"},
		{"bq", "rm", "-f", "d.t"},
		{"bq"},
	}
	for _, a := range no {
		if err := Allowed(a[0], a[1:]); err == nil {
			t.Errorf("allowed %q", a)
		}
	}
	if _, err := Run("bq", "query", "SELECT 1"); err == nil || !strings.Contains(err.Error(), "dry_run") {
		t.Fatalf("Run ran a real query: %v", err)
	}
}
