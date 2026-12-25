package facts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dcreey/gcost/internal/realbin"
)

// DryRun is what `bq query --dry_run` says about a query, without running it.
type DryRun struct {
	Bytes     int64  `json:"bytes"`     // totalBytesProcessed
	Tables    int    `json:"tables"`    // tables referenced
	Statement string `json:"statement"` // SELECT, INSERT, CREATE_TABLE_AS_SELECT, SCRIPT, ...
	Project   string `json:"project"`
	Location  string `json:"location"`
	Accuracy  string `json:"accuracy,omitempty"` // totalBytesProcessedAccuracy, if bq gave it
	From      string `json:"-"`                  // "from cache, 3h old" when it came from the cache
}

// DryRunArgs is the bq command gcost runs for a query: the person's flags that say how to read
// it and where it runs, then `query --dry_run` and the query text. gcost builds it; it never edits
// the person's own command.
func DryRunArgs(global, flags []string, query string) []string {
	args := append([]string{"--format=prettyjson"}, global...)
	args = append(append(args, "query", "--dry_run"), flags...)
	return append(args, query)
}

// ParseDryRun reads bq's JSON job. It fails unless the job says it was a dry run: if bq ever
// ignored --dry_run, gcost would rather know nothing than trust it.
func ParseDryRun(b []byte) (*DryRun, error) {
	var j struct {
		Configuration struct {
			DryRun bool `json:"dryRun"`
		} `json:"configuration"`
		JobReference struct {
			ProjectID string `json:"projectId"`
			Location  string `json:"location"`
		} `json:"jobReference"`
		Statistics struct {
			TotalBytesProcessed string `json:"totalBytesProcessed"`
			Query               struct {
				Accuracy         string            `json:"totalBytesProcessedAccuracy"`
				ReferencedTables []json.RawMessage `json:"referencedTables"`
				StatementType    string            `json:"statementType"`
			} `json:"query"`
		} `json:"statistics"`
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, &LookupError{Kind: Other, Msg: "bq dry run: unreadable answer"}
	}
	if !j.Configuration.DryRun {
		return nil, &LookupError{Kind: Other, Msg: "bq didn't confirm a dry run; gcost won't trust its answer"}
	}
	n, err := strconv.ParseInt(j.Statistics.TotalBytesProcessed, 10, 64)
	if err != nil {
		return nil, &LookupError{Kind: Other, Msg: "bq dry run: no bytes processed in its answer"}
	}
	return &DryRun{Bytes: n, Tables: len(j.Statistics.Query.ReferencedTables), Statement: j.Statistics.Query.StatementType,
		Project: j.JobReference.ProjectID, Location: j.JobReference.Location, Accuracy: j.Statistics.Query.Accuracy}, nil
}

// DryRun runs `bq query --dry_run` (free: "you are not charged for performing a dry run").
func (l *Live) DryRun(args []string) (*DryRun, error) {
	out, err := realbin.Run("bq", args...)
	if err != nil {
		return nil, Classify(err, "bigquery.jobs.create")
	}
	return ParseDryRun(out)
}

// DryRun caches by the exact bq arguments (query text included), gcloud's scope and bq's own
// settings file, for the cache's TTL.
func (c *Cached) DryRun(args []string) (*DryRun, error) {
	rc := ""
	if home, err := os.UserHomeDir(); err == nil {
		if st, err := os.Stat(filepath.Join(home, ".bigqueryrc")); err == nil {
			rc = fmt.Sprint(st.Size(), st.ModTime().UnixNano())
		}
	}
	p := c.path("bq", "dryrun", append([]string{rc}, args...)...)
	if e, from := c.get(p); e != nil && e.Err == nil {
		var d DryRun
		if json.Unmarshal(e.Value, &d) == nil {
			d.From = from
			return &d, nil
		}
	}
	d, err := c.Inner.DryRun(args)
	c.put(p, d, err)
	return d, err
}

// DryRun answers from DryRuns, keyed by the query text (the last argument).
func (f *Fake) DryRun(args []string) (*DryRun, error) {
	f.Calls = append(f.Calls, "bq "+strings.Join(args, " "))
	f.BQArgs = append(f.BQArgs, args)
	if f.DryRunErr != nil {
		return nil, f.DryRunErr
	}
	if d, ok := f.DryRuns[args[len(args)-1]]; ok {
		return d, nil
	}
	return nil, &LookupError{Kind: Other, Msg: "fake: no dry run for that query"}
}
