package realbin

import (
	"fmt"
	"os/exec"
	"strings"
)

// The only cloud commands gcost itself ever runs. Each is free and changes nothing:
//   - gcloud storage buckets describe, storage objects describe: metadata reads (one Class B
//     operation each, a fraction of a cent per 10,000; shown on the bill as gcost's lookup)
//   - gcloud auth print-access-token: local, no API call billed
//   - bq query --dry_run: validates a query and returns the bytes it would process; "you are not
//     charged for performing a dry run" (docs.cloud.google.com/bigquery/docs/running-queries)
//
// Run refuses anything else, so a bug can't make gcost create, start, change or list anything.
var allowed = [][]string{
	{"gcloud", "storage", "buckets", "describe"},
	{"gcloud", "storage", "objects", "describe"},
	{"gcloud", "auth", "print-access-token"},
}

// bqDryRunFlags are the only flags gcost passes to bq: what changes how a query is read and
// where it runs, never what it does.
var bqDryRunFlags = map[string]bool{"--project_id": true, "--location": true, "--dataset_id": true,
	"--use_legacy_sql": true, "--nouse_legacy_sql": true, "--parameter": true, "--format": true, "--api": true}

// Allowed reports whether gcost may run tool with args.
func Allowed(tool string, args []string) error {
	if tool == "bq" {
		return allowedBQ(args)
	}
	for _, a := range allowed {
		if a[0] == tool && len(args) >= len(a)-1 && strings.Join(args[:len(a)-1], " ") == strings.Join(a[1:], " ") {
			return nil
		}
	}
	return fmt.Errorf("gcost doesn't run `%s %s` (not on its list of free lookups)", tool, strings.Join(args, " "))
}

// allowedBQ: [flags] query --dry_run [flags] <query text>, with the query text last.
func allowedBQ(args []string) error {
	q, dry := false, false
	for i, a := range args {
		name, _, _ := strings.Cut(a, "=")
		switch {
		case a == "query" && !q:
			q = true
		case a == "--dry_run" && q:
			dry = true
		case i == len(args)-1 && q && dry && !strings.HasPrefix(a, "-"):
		case strings.HasPrefix(a, "--") && strings.Contains(a, "=") && bqDryRunFlags[name], a == "--nouse_legacy_sql":
		default:
			return fmt.Errorf("gcost doesn't run bq with %q (only bq query --dry_run)", a)
		}
	}
	if !q || !dry {
		return fmt.Errorf("gcost runs bq only as bq query --dry_run")
	}
	return nil
}

// Run runs one of gcost's own lookups with the real tool (never the wrapper) and returns stdout.
func Run(tool string, args ...string) ([]byte, error) {
	if err := Allowed(tool, args); err != nil {
		return nil, err
	}
	bin, err := Find(tool)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", tool, err)
	}
	out, err := exec.Command(bin, args...).Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return out, fmt.Errorf("%s %s: %v: %s", tool, strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}
