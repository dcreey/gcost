package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/ledger"
)

// TestMain keeps every test away from the real ledger.
func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "gcost-test")
	os.Setenv("GCOST_HOME", dir)
	os.Unsetenv("GCOST_BUDGET")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func runCLI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

var photo = []string{"--offline", "--class", "ARCHIVE", "--location", "us-central1", "--local-files", "70000", "--local-bytes", "56GB"}

func TestEstimateCommand(t *testing.T) {
	c := fakeGcloud(t, 0)
	code, out, _ := runCLI(append(append([]string{"estimate"}, photo...), "gcloud", "storage", "cp", "-r", "./photos", "gs://bucket")...)
	if code != 0 || !strings.Contains(out, "Uploads, 1 per file") || !strings.Contains(out, "Expected total") || !strings.Contains(out, "gcost: hold ") ||
		!strings.Contains(out, "gcost confirmed ") || !strings.Contains(out, "--exit $?") {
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
	es := entries(t)
	if id, _ := b["hold_id"].(string); len(es) != 2 || id != es[1].ID || es[1].State != ledger.Held || es[1].Source != ledger.CLI || len(calls(c)) != 0 {
		t.Fatalf("each estimate places a hold and runs nothing: %v %+v", b["hold_id"], es)
	}
}

// estimate, run, confirmed: the agent flow without hooks.
func TestConfirmedAndCancel(t *testing.T) {
	fakeGcloud(t, 0)
	t.Setenv("GCOST_NOW", "2026-12-24T12:00:00Z")
	t.Setenv("GCOST_BUDGET", "100/day")
	hold := func() string {
		t.Helper()
		code, out, errs := runCLI(append([]string{"estimate", "--json"}, photoCp...)...)
		var b struct {
			HoldID string `json:"hold_id"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &b) != nil || b.HoldID == "" {
			t.Fatalf("%d %s %s", code, out, errs)
		}
		return b.HoldID
	}
	id := hold()
	code, out, errs := runCLI("confirmed", id, "--exit", "3", "--command", "gcloud storage cp -r ./other gs://bucket")
	if code != 0 || !strings.Contains(out, "confirmed: failed") || !strings.Contains(errs, "differs from the held one") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if code, out, _ := runCLI("confirmed", id); code != 0 || !strings.Contains(out, "already confirmed (failed); nothing changed") {
		t.Fatalf("twice: %d %s", code, out)
	}
	if code, _, errs := runCLI("confirmed", "abcdef"); code != 1 || !strings.Contains(errs, `no hold "abcdef"`) {
		t.Fatalf("unknown: %d %s", code, errs)
	}
	if code, _, _ := runCLI("confirmed"); code != exitUsage {
		t.Error("no id")
	}
	if code, _, _ := runCLI("confirmed", id, "--exit", "x"); code != exitUsage {
		t.Error("bad exit code")
	}
	// The command written as gcost runs it matches the held one.
	id2 := hold()
	if code, _, errs := runCLI("confirmed", id2, "--exit=0", "--command", "gcost --yes cp -r ./photos gs://bucket"); code != 0 || errs != "" {
		t.Fatalf("%d %s", code, errs)
	}
	id3 := hold()
	if code, out, _ := runCLI("cancel", id3); code != 0 || !strings.Contains(out, "released") {
		t.Fatalf("cancel: %d %s", code, out)
	}
	if code, _, errs := runCLI("cancel", id); code != 1 || !strings.Contains(errs, "already confirmed") {
		t.Fatalf("cancel a confirmed one: %d %s", code, errs)
	}
	if code, _, errs := runCLI("confirmed", id3); code != 1 || !strings.Contains(errs, "cancelled") {
		t.Fatalf("confirm a cancelled one: %d %s", code, errs)
	}
	// Expired: an error, but what ran is still recorded.
	id4 := hold()
	t.Setenv("GCOST_NOW", "2026-12-24T12:20:00Z")
	if code, _, errs := runCLI("confirmed", id4); code != 1 || !strings.Contains(errs, "had expired") || !strings.Contains(errs, "Recorded as ran anyway") {
		t.Fatalf("expired: %d %s", code, errs)
	}
	es := entries(t)
	if len(es) != 4 || es[0].State != ledger.Failed || es[1].State != ledger.Ran || es[2].State != ledger.Cancelled || es[3].State != ledger.Ran {
		t.Fatalf("%+v", es)
	}
}

// gcost estimate checks the budget when it places the hold.
func TestEstimateOverBudget(t *testing.T) {
	c := fakeGcloud(t, 0)
	t.Setenv("GCOST_BUDGET", "1/day")
	code, out, errs := runCLI(append([]string{"estimate"}, photoCp...)...)
	if code != exitOverMax || !strings.Contains(errs, "over budget") || !strings.Contains(out, "Expected total") || strings.Contains(out, "hold") || len(entries(t)) != 0 {
		t.Fatalf("no terminal: %d %s %s", code, out, errs)
	}
	// --json still prints the bill, without a hold_id.
	code, out, _ = runCLI(append([]string{"estimate", "--json"}, photoCp...)...)
	var jb map[string]any
	if code != exitOverMax || json.Unmarshal([]byte(out), &jb) != nil || jb["expected"] == nil || jb["hold_id"] != nil {
		t.Fatalf("json: %d %s", code, out)
	}
	// A pure estimate isn't checked or recorded.
	if code, _, _ := runCLI(append([]string{"estimate", "--no-hold"}, photoCp...)...); code != 0 || len(entries(t)) != 0 {
		t.Fatal("--no-hold")
	}
	defer func(f func(io.Reader) bool) { isTerminal = f }(isTerminal)
	isTerminal = func(io.Reader) bool { return true }
	var o, e bytes.Buffer
	if code := run(append([]string{"estimate"}, photoCp...), strings.NewReader("y\n"), &o, &e); code != 0 || !strings.Contains(o.String(), "gcost: hold") {
		t.Fatalf("approved at the terminal: %d %s", code, e.String())
	}
	if es := entries(t); len(es) != 1 || es[0].State != ledger.Held || !es[0].OverOK || len(calls(c)) != 0 {
		t.Fatalf("%+v", es)
	}
	if code := run(append([]string{"estimate"}, photoCp...), strings.NewReader("n\n"), &o, &e); code != exitDeclined {
		t.Fatal("declined")
	}
	t.Setenv("GCOST_OVER_BUDGET", "deny")
	if code := run(append([]string{"estimate"}, photoCp...), strings.NewReader("y\n"), &o, &e); code != exitOverMax {
		t.Fatal("deny mode")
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
	code, _, errs := runCLI("--max-cost", "5", "--offline", "storage", "batch-operations", "jobs", "create", "j", "--bucket=b", "--put-metadata=a=b")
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

// fakeGcloud puts a gcloud on PATH that records its arguments and exits with code, so no test can
// reach the real one. It returns the file the calls are written to.
func fakeGcloud(t *testing.T, code int) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexit %d\n", calls, code)
	if err := os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GCOST_HOME", t.TempDir())
	t.Setenv("GCOST_BUDGET", "")
	t.Setenv("GCOST_SESSION", "")
	return calls
}

// calls lists the commands gcost ran, leaving out its own local `gcloud config list` read.
func calls(path string) []string {
	b, _ := os.ReadFile(path)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" && !strings.HasPrefix(l, "config list --format=json") {
			out = append(out, l)
		}
	}
	return out
}

func entries(t *testing.T) []ledger.Entry {
	t.Helper()
	l, err := ledger.Open()
	if err != nil {
		t.Fatal(err)
	}
	es, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	return es
}

var photoCp = append(append([]string{}, photo...), "cp", "-r", "./photos", "gs://bucket")

func TestWrapperRecordsWhatRuns(t *testing.T) {
	c := fakeGcloud(t, 0)
	code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...)
	if code != 0 || len(calls(c)) != 1 || calls(c)[0] != "storage cp -r ./photos gs://bucket" {
		t.Fatalf("code %d calls %v: %s", code, calls(c), errs)
	}
	es := entries(t)
	if len(es) != 1 || es[0].State != ledger.Ran || *es[0].Exit != 0 || es[0].Source != ledger.Wrapper ||
		es[0].Bucket != "bucket" || es[0].Command != "gcloud storage cp -r ./photos gs://bucket" || es[0].Expected < 4 || es[0].Worst < es[0].Expected {
		t.Fatalf("%+v", es)
	}
	c = fakeGcloud(t, 7)
	if code, _, _ := runCLI(append([]string{"--yes"}, photoCp...)...); code != 7 {
		t.Fatalf("gcloud's exit code: %d", code)
	}
	if es := entries(t); len(es) != 1 || es[0].State != ledger.Failed || *es[0].Exit != 7 || !es[0].Counts(time.Now()) {
		t.Fatalf("%+v", es)
	}
}

func TestPureEstimatesAreNeverRecorded(t *testing.T) {
	c := fakeGcloud(t, 0)
	runCLI(append([]string{"estimate", "--no-hold"}, photoCp...)...)
	runCLI(append([]string{"estimate", "--json", "--dry-run"}, photoCp...)...)
	if code, out, _ := runCLI(append([]string{"--dry-run"}, photoCp...)...); code != 0 || !strings.Contains(out, "Expected total") {
		t.Errorf("--dry-run prints the bill: %d %s", code, out)
	}
	runCLI(photoCp...)                                         // nobody to ask
	runCLI(append([]string{"--max-cost", "1"}, photoCp...)...) // over --max-cost
	if es := entries(t); len(es) != 0 || len(calls(c)) != 0 {
		t.Fatalf("recorded %+v, ran %v", es, calls(c))
	}
	// A command that isn't a storage command passes through and isn't gcost's to count.
	if code, _, _ := runCLI("gcloud", "config", "list"); code != 0 || len(calls(c)) != 1 || len(entries(t)) != 0 {
		t.Fatalf("passthrough: %d %v %v", code, calls(c), entries(t))
	}
}

func TestBudgetRefuses(t *testing.T) {
	c := fakeGcloud(t, 0)
	t.Setenv("GCOST_BUDGET", "6/day")
	if code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...); code != 0 {
		t.Fatalf("first run (about $4.30) is under $6: %d %s", code, errs)
	}
	code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...)
	if code != exitOverMax || !strings.Contains(errs, "over budget") || !strings.Contains(errs, "of the $6/day limit") || !strings.Contains(errs, "GCOST_BUDGET") {
		t.Fatalf("second run: %d %s", code, errs)
	}
	if len(calls(c)) != 1 || len(entries(t)) != 1 {
		t.Fatalf("the refused command must not run or be recorded: %v", calls(c))
	}
	// --budget can only make it stricter: asking for more doesn't raise GCOST_BUDGET.
	if code, _, _ := runCLI(append([]string{"--yes", "--budget", "1000/day"}, photoCp...)...); code != exitOverMax {
		t.Fatalf("--budget raised the limit: %d", code)
	}
	t.Setenv("GCOST_BUDGET", "")
	if code, _, _ := runCLI(append([]string{"--yes", "--budget", "5/day"}, photoCp...)...); code != exitOverMax {
		t.Fatalf("--budget alone applies: %d", code)
	}
	// A broken GCOST_BUDGET refuses rather than running unchecked.
	t.Setenv("GCOST_BUDGET", "lots")
	if code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...); code != exitOverMax || !strings.Contains(errs, "GCOST_BUDGET") {
		t.Fatalf("broken budget: %d %s", code, errs)
	}
}

func TestDeclinedPromptIsRecordedButNotSpent(t *testing.T) {
	c := fakeGcloud(t, 0)
	defer func(f func(io.Reader) bool) { isTerminal = f }(isTerminal)
	isTerminal = func(io.Reader) bool { return true }
	var out, errb bytes.Buffer
	if code := run(photoCp, strings.NewReader("n\n"), &out, &errb); code != exitDeclined {
		t.Fatalf("%d %s", code, errb.String())
	}
	es := entries(t)
	if len(es) != 1 || es[0].State != ledger.Declined || es[0].Counts(time.Now()) || len(calls(c)) != 0 {
		t.Fatalf("%+v", es)
	}
	if code := run(photoCp, strings.NewReader("y\n"), &out, &errb); code != 0 || len(calls(c)) != 1 {
		t.Fatalf("yes runs it: %d", code)
	}
}

func TestUnknownCostIsCounted(t *testing.T) {
	fakeGcloud(t, 0)
	t.Setenv("GCOST_UNKNOWN_COST", "")
	code, _, errs := runCLI("--yes", "--offline", "storage", "batch-operations", "jobs", "create", "j", "--bucket=b", "--put-metadata=a=b")
	if code != 0 || !strings.Contains(errs, "counts as $0.1000 (GCOST_UNKNOWN_COST)") {
		t.Fatalf("%d %s", code, errs)
	}
	if es := entries(t); len(es) != 1 || es[0].Expected != 0.10 || es[0].State != ledger.Ran {
		t.Fatalf("%+v", es)
	}
}

func TestSpendCommand(t *testing.T) {
	fakeGcloud(t, 0)
	runCLI(append([]string{"--yes"}, photoCp...)...)
	code, out, _ := runCLI("spend")
	if code != 0 || !strings.Contains(out, "Last 24 hours:") || !strings.Contains(out, "gs://bucket") {
		t.Fatalf("%d %s", code, out)
	}
	code, out, _ = runCLI("spend", "--json", "--since", "2000-01-01")
	var s ledger.Summary
	if code != 0 || json.Unmarshal([]byte(out), &s) != nil || len(s.Top) != 1 {
		t.Fatalf("json: %d %s", code, out)
	}
	if code, _, _ := runCLI("spend", "--clear-pending"); code != exitUsage {
		t.Fatal("--clear-pending is gone: holds expire on their own")
	}
	if code, _, _ := runCLI("spend", "--since", "yesterday"); code != exitUsage {
		t.Error("bad date")
	}
}

func TestOverBudgetAtTheTerminal(t *testing.T) {
	c := fakeGcloud(t, 0)
	t.Setenv("GCOST_BUDGET", "1/day")
	defer func(f func(io.Reader) bool) { isTerminal = f }(isTerminal)
	isTerminal = func(io.Reader) bool { return true }
	var out, errb bytes.Buffer
	// No: not run, recorded as declined.
	if code := run(append([]string{"--yes"}, photoCp...), strings.NewReader("n\n"), &out, &errb); code != exitDeclined || !strings.Contains(errb.String(), "OVER BUDGET") {
		t.Fatalf("%d %s", code, errb.String())
	}
	if es := entries(t); len(es) != 1 || es[0].State != ledger.Declined || len(calls(c)) != 0 {
		t.Fatalf("%+v", es)
	}
	// Yes: runs once, and the normal "Run it?" isn't asked again.
	errb.Reset()
	if code := run(photoCp, strings.NewReader("y\n"), &out, &errb); code != 0 || len(calls(c)) != 1 || strings.Count(errb.String(), "[y/N]") != 1 {
		t.Fatalf("%d %v %s", code, calls(c), errb.String())
	}
	if es := entries(t); es[1].State != ledger.Ran || !strings.Contains(es[1].Note, "approved by the person at the terminal") {
		t.Fatalf("%+v", es[1])
	}
	// GCOST_OVER_BUDGET=deny doesn't offer it.
	t.Setenv("GCOST_OVER_BUDGET", "deny")
	errb.Reset()
	if code := run(photoCp, strings.NewReader("y\n"), &out, &errb); code != exitOverMax || len(calls(c)) != 1 {
		t.Fatalf("deny: %d %s", code, errb.String())
	}
}

// A hold gcost mcp placed for the same command (approved there by the person) is taken over by the
// wrapper: run and confirmed, not held twice.
func TestWrapperAdoptsMCPHold(t *testing.T) {
	c := fakeGcloud(t, 0)
	t.Setenv("GCOST_BUDGET", "1/day")
	l, _ := ledger.Open()
	lim, _ := ledger.ParseBudget("1/day")
	h, _, _ := l.PlaceHold(ledger.Entry{Source: ledger.MCP, Command: "gcloud storage cp -r ./photos gs://bucket", Expected: 4.5, Worst: 5.5}, lim, true)
	// No terminal, --yes: --yes alone never approves going over, but the person's approved hold does, once.
	if code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...); code != 0 || !strings.Contains(errs, "using hold "+h.ID) {
		t.Fatalf("%d %s", code, errs)
	}
	if es := entries(t); len(es) != 1 || es[0].ID != h.ID || es[0].State != ledger.Ran {
		t.Fatalf("one entry, confirmed: %+v", es)
	}
	code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...)
	if code != exitOverMax || !strings.Contains(errs, "--yes doesn't approve it") || len(calls(c)) != 1 {
		t.Fatalf("second run: %d %s", code, errs)
	}
}

// gcost estimate, then the same command through the wrapper: one hold, run and confirmed.
func TestWrapperAdoptsEstimateHold(t *testing.T) {
	c := fakeGcloud(t, 0)
	code, out, _ := runCLI(append([]string{"estimate", "--json"}, photoCp...)...)
	var b struct {
		HoldID string `json:"hold_id"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &b) != nil || b.HoldID == "" {
		t.Fatal(code, out)
	}
	if code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...); code != 0 || !strings.Contains(errs, "using hold "+b.HoldID+", placed by gcost estimate") {
		t.Fatalf("%d %s", code, errs)
	}
	if es := entries(t); len(es) != 1 || es[0].State != ledger.Ran || len(calls(c)) != 1 {
		t.Fatalf("%+v", es)
	}
	if code, out, _ := runCLI("confirmed", b.HoldID, "--exit", "0"); code != 0 || !strings.Contains(out, "already confirmed") {
		t.Fatalf("%d %s", code, out)
	}
}

// GCOST_GCLOUD names the real gcloud, for a shim called gcloud that runs gcost.
func TestGcostGcloud(t *testing.T) {
	c := fakeGcloud(t, 0)
	real := filepath.Join(filepath.Dir(c), "gcloud")
	t.Setenv("PATH", t.TempDir()) // nothing called gcloud on PATH
	t.Setenv("GCOST_GCLOUD", real)
	if code, _, errs := runCLI(append([]string{"--yes"}, photoCp...)...); code != 0 || len(calls(c)) != 1 {
		t.Fatalf("%d %s %v", code, errs, calls(c))
	}
	// A non-storage command passes through without a bill.
	if code, _, errs := runCLI("gcloud", "config", "list"); code != 0 || errs != "" {
		t.Fatalf("%d %q", code, errs)
	}
}

// /dev/null is a character device but not a terminal: nobody can be asked.
func TestDevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Fatal("stdin from /dev/null counted as a terminal")
	}
	if isTerminal(strings.NewReader("y\n")) {
		t.Fatal("a pipe is not a terminal")
	}
}
