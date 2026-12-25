package integration

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// BigQuery, end to end, with the fake bq (the fake gcloud started as bq): there is no BigQuery
// emulator that answers dry runs, so this fake is the only one. It logs every call; gcost's own
// calls must all be `query --dry_run`, and nothing reaches Google (the harness's tripwire).

// dryRun makes the fake bq answer a dry run with bytes processed over one table in the US.
func (e *env) dryRun(bytes string) {
	js := `{"configuration":{"dryRun":true,"query":{}},"jobReference":{"projectId":"p","location":"US"},` +
		`"statistics":{"totalBytesProcessed":"` + bytes + `","query":{"referencedTables":[{"tableId":"t"}],"statementType":"SELECT"}}}`
	os.WriteFile(filepath.Join(e.fake, "bq-dryrun.json"), []byte(js), 0o600)
}

// bqCalls checks gcost's own bq calls were all dry runs, and returns the person's.
func (e *env) bqCalls() (lookups, ran []string) {
	e.t.Helper()
	for _, l := range e.log() {
		if !strings.HasPrefix(l, "bq ") {
			continue
		}
		if strings.Contains(l+" ", " --dry_run ") {
			if !strings.HasPrefix(l, "bq --format=prettyjson") || !strings.Contains(l, " query --dry_run ") {
				e.t.Errorf("gcost's bq call isn't its allowed dry run: %q", l)
			}
			lookups = append(lookups, l)
		} else {
			ran = append(ran, l)
		}
	}
	return
}

func TestBQThroughWrapper(t *testing.T) {
	e, dir := wrapEnv(t)
	if _, err := os.Stat(filepath.Join(dir, "bq")); err != nil {
		t.Fatal("the README snippet made no bq script:", err)
	}
	e.vars["GCOST_BUDGET"] = "5/day"

	// Free: runs without a lookup, a hold or a word.
	if code, _, errs := e.sh(`bq ls && bq show ds.t && bq head -n 5 ds.t`, ""); code != 0 || errs != "" {
		t.Fatalf("%d %s", code, errs)
	}
	if lk, ran := e.bqCalls(); len(lk) != 0 || len(ran) != 3 || len(e.entries()) != 0 {
		t.Fatalf("free: lookups %q ran %q entries %+v", lk, ran, e.entries())
	}

	// A small query: one dry run, then it runs and counts.
	e.dryRun("1073741824") // 1 GiB: $0.0061
	q := `bq query --nouse_legacy_sql 'SELECT a FROM ds.t'`
	if code, _, errs := e.sh(q, ""); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	lk, ran := e.bqCalls()
	if len(lk) != 1 || len(ran) != 4 || !strings.HasSuffix(lk[0], "query --dry_run --use_legacy_sql=false SELECT a FROM ds.t") {
		t.Fatalf("lookups %q ran %q", lk, ran)
	}
	es := e.held()
	if len(es) != 1 || es[0].Expected < 0.006 || es[0].Expected > 0.0062 || !strings.Contains(es[0].Command, "[project=p location=us query=") {
		t.Fatalf("%+v", es)
	}

	// From stdin: unknown, asks (nobody to ask here: exit 6), and the query isn't taken from bq.
	if code, _, errs := e.sh(`echo 'SELECT 1' | bq query`, ""); code != 6 || !strings.Contains(errs, "stdin") {
		t.Fatalf("stdin: %d %s", code, errs)
	}
	// Load and shell ask; an unknown subcommand runs with a note and isn't counted.
	for _, l := range []string{`bq load ds.t ./a.csv`, `bq shell`, `bq mk --reservation --slots=100 r`} {
		if code, _, errs := e.sh(l, ""); code != 6 {
			t.Fatalf("%s: %d %s", l, code, errs)
		}
	}
	n := len(e.held())
	if code, _, errs := e.sh(`bq frobnicate x`, ""); code != 0 || !strings.Contains(errs, "doesn't know what `bq frobnicate` costs") || len(e.held()) != n {
		t.Fatalf("unpriced: %d %s", code, errs)
	}

	// 2 TB: $11.37, over the $5 day: asks, runs nothing.
	e.dryRun("2000000000000")
	code, _, errs := e.sh(`bq query --nouse_legacy_sql 'SELECT * FROM ds.big'`, "")
	m := requestID.FindStringSubmatch(errs)
	if _, ran := e.bqCalls(); code != 6 || m == nil || len(ran) != 5 || !strings.Contains(errs, "$11.37") {
		t.Fatalf("%d ran %q\n%s", code, ran, errs)
	}
	// Approved once: runs once.
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 {
		t.Fatalf("%d %s", c, out)
	}
	if code, _, errs := e.sh(`bq query --nouse_legacy_sql 'SELECT * FROM ds.big'`, ""); code != 0 {
		t.Fatalf("approved: %d %s", code, errs)
	}
	if code, _, _ := e.sh(`bq query --nouse_legacy_sql 'SELECT * FROM ds.big'`, ""); code != 6 {
		t.Fatal("ran twice on one approval")
	}

	// The dry run fails: unknown, asks.
	os.Remove(filepath.Join(e.fake, "bq-dryrun.json"))
	os.WriteFile(filepath.Join(e.fake, "bq-dryrun.err"), []byte("BigQuery error: Access Denied\n"), 0o600)
	if code, _, errs := e.sh(`bq query 'SELECT 2'`, ""); code != 6 || !strings.Contains(errs, "--maximum_bytes_billed") {
		t.Fatalf("failed dry run: %d %s", code, errs)
	}
	// If bq ever ran a "dry run" for real (no dryRun:true in its answer), gcost refuses it.
	os.Remove(filepath.Join(e.fake, "bq-dryrun.err"))
	os.WriteFile(filepath.Join(e.fake, "bq-dryrun.json"), []byte(`{"jobReference":{"projectId":"p"},"statistics":{"totalBytesProcessed":"5"}}`), 0o600)
	if code, _, _ := e.sh(`bq query 'SELECT 3'`, ""); code != 6 {
		t.Fatalf("trusted a job that wasn't a dry run: %d", code)
	}
	e.bqCalls() // every gcost call was a dry run
}

// The hook prices bq when the wrapper isn't there, and leaves it to the wrapper when it is.
func TestBQHook(t *testing.T) {
	e := newEnv(t)
	e.vars["GCOST_BUDGET"] = "5/day"
	if d, _ := e.hook(false, "s", "t1", `bq ls`, nil); d != "" || len(e.entries()) != 0 {
		t.Fatalf("free bq: %q %+v", d, e.entries())
	}
	e.dryRun("2000000000000")
	if d, r := e.hook(false, "s", "t2", `bq query --nouse_legacy_sql 'SELECT * FROM ds.big'`, nil); d != "ask" || !strings.Contains(r, "$11.37") {
		t.Fatalf("2 TB: %q %s", d, r)
	}
	if d, _ := e.hook(false, "s", "t3", `bq load ds.t a.csv`, nil); d != "ask" {
		t.Fatalf("load: %q", d)
	}
	if lk, ran := e.bqCalls(); len(lk) != 1 || len(ran) != 0 {
		t.Fatalf("lookups %q ran %q", lk, ran)
	}

	// With the wrapper active the hook leaves bq to it, but asks about a way around it.
	w, _ := wrapEnv(t)
	w.vars["CLAUDE_ENV_FILE"] = filepath.Join(t.TempDir(), "env")
	w.gcost(`{"session_id":"s2"}`, "hook", "--session-start")
	w.sh(`. '`+w.vars["CLAUDE_ENV_FILE"]+`'`, "") // as Claude's Bash does: the wrapper is first on PATH
	w.dryRun("2000000000000")
	if d, _ := w.hook(false, "s2", "t5", `bq query 'SELECT * FROM ds.big'`, nil); d != "" || len(w.entries()) != 0 {
		t.Fatalf("wrapper active: %q %+v", d, w.entries())
	}
	if d, _ := w.hook(false, "s2", "t6", `alias bq=true; bq ls`, nil); d != "ask" {
		t.Fatalf("alias: %q", d)
	}
	if d, _ := w.hook(false, "s2", "t7", `/usr/local/bin/bq query 'SELECT * FROM ds.big'`, nil); d != "ask" || len(w.entries()) != 1 {
		t.Fatalf("full path: %q %+v", d, w.entries())
	}
}

// The MCP tool prices a query, and a free command is just free.
func TestBQMCP(t *testing.T) {
	e := newEnv(t)
	e.dryRun("1099511627776") // 1 TiB: $6.25
	sc := mcpEstimate(t, e, "bq query --nouse_legacy_sql 'SELECT * FROM ds.t'", "")
	if sc["kind"] != "estimated" || sc["expected"].(float64) != 6.25 {
		t.Fatalf("%v", sc)
	}
	if sc := mcpEstimate(t, e, "bq ls ds", ""); sc["kind"] != "free" {
		t.Fatalf("%v", sc)
	}
	if lk, ran := e.bqCalls(); len(lk) != 1 || len(ran) != 0 {
		t.Fatalf("lookups %q ran %q", lk, ran)
	}
}

// Through the wrapper the query is final: a backticked table and a JSON path are priced, not
// treated as shell. And an estimate's hold for a query confirms cleanly with its command.
func TestBQBackticksAndConfirm(t *testing.T) {
	e, _ := wrapEnv(t)
	e.vars["GCOST_BUDGET"] = "5/day"
	e.dryRun("1073741824")
	if code, _, errs := e.sh("bq query --nouse_legacy_sql 'SELECT * FROM `p.ds.t` WHERE JSON_VALUE(j, \"$.a\") = 1'", ""); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if es := e.held(); len(es) != 1 || es[0].Expected < 0.006 {
		t.Fatalf("%+v", e.held())
	}
	code, out, errs := e.gcost("", "estimate", "bq", "query", "SELECT 1")
	m := regexp.MustCompile(`gcost confirmed ([0-9a-f]{6,8})`).FindStringSubmatch(out + errs)
	if code != 0 || m == nil {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if code, _, errs := e.gcost("", "confirmed", m[1], "--exit", "0", "--command", "bq query 'SELECT 1'"); code != 0 || strings.Contains(errs, "differs") {
		t.Fatalf("confirm: %d %s", code, errs)
	}
}
