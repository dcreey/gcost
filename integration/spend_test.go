package integration

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/ledger"
)

// A dime a command: 2,000 small files into Archive is 2,000 writes at $0.00005 = $0.10, plus
// minimum storage and a lookup. Each passes --max-cost 1; together they hit a $1 budget.
var dime = []string{"--local-files", "2000", "--local-bytes", "2MB", "cp", "-r", "./photos", "gs://arch"}

func dimeEnv(t *testing.T) (*env, float64) {
	e := newEnv(t)
	e.bucket("arch", "ARCHIVE", "us-central1", "region", 7)
	e.objects("arch", 0, 0)
	b := e.estimate(dime...)
	if b.Expected < 0.10 || b.Expected > 0.11 {
		t.Fatalf("a dime command costs %v", b.Expected)
	}
	return e, b.Expected
}

func spendJSON(t *testing.T, e *env, args ...string) ledger.Summary {
	t.Helper()
	code, out, errs := e.gcost("", append([]string{"spend", "--json"}, args...)...)
	var s ledger.Summary
	if code != 0 || json.Unmarshal([]byte(out), &s) != nil {
		t.Fatalf("spend: %d %s %s", code, out, errs)
	}
	return s
}

func window(s ledger.Summary, w string) ledger.WindowSpend {
	for _, x := range s.Windows {
		if x.Window == w {
			return x
		}
	}
	return ledger.WindowSpend{}
}

func TestWrapperManyDimesHitTheBudget(t *testing.T) {
	e, each := dimeEnv(t)
	e.vars["GCOST_BUDGET"] = "1/day"
	n := int(1 / each) // how many fit
	for i := 0; i < n; i++ {
		e.now = T0.Add(time.Duration(i) * time.Minute)
		if code, _, errs := e.gcost("", append([]string{"--max-cost", "1"}, dime...)...); code != 0 {
			t.Fatalf("command %d: %d %s", i+1, code, errs)
		}
	}
	code, _, errs := e.gcost("", append([]string{"--max-cost", "1"}, dime...)...)
	if code != 4 || !strings.Contains(errs, "over budget") || !strings.Contains(errs, "of the $1/day limit") {
		t.Fatalf("command %d: %d %s", n+1, code, errs)
	}
	es := e.entries()
	if len(es) != n || len(e.ran()) != n {
		t.Fatalf("%d entries, %d runs, want %d", len(es), len(e.ran()), n)
	}
	for _, x := range es {
		if x.State != ledger.Ran || x.Source != ledger.Wrapper {
			t.Fatalf("%+v", x)
		}
	}
	// A day later the window has rolled.
	e.now = T0.Add(25 * time.Hour)
	if code, _, errs := e.gcost("", append([]string{"--max-cost", "1"}, dime...)...); code != 0 {
		t.Fatalf("next day: %d %s", code, errs)
	}
}

func TestHookManyDimesHitTheBudget(t *testing.T) {
	e, each := dimeEnv(t)
	e.vars["GCOST_BUDGET"] = "1/day"
	e.vars["GCOST_MAX"] = "1"
	cmd := "gcloud storage cp -r ./photos gs://arch"
	e.files("photos", 2000, 1000) // the hook walks real files: 2,000 sparse 1 KB files
	n := int(1 / each)
	bash := map[string]any{"stdout": "", "stderr": "", "interrupted": false, "isImage": false}
	for i := 0; i < n; i++ {
		e.now = T0.Add(time.Duration(i) * time.Minute)
		id := fmt.Sprintf("toolu_%02d", i)
		if d, r := e.hook(false, "sess", id, cmd, nil); d != "" {
			t.Fatalf("command %d: %s %s", i+1, d, r)
		}
		e.hook(true, "sess", id, cmd, bash)
	}
	// Over budget, Claude Code asks the person (GCOST_OVER_BUDGET=ask, the default)...
	d, r := e.hook(false, "sess", "toolu_last", cmd, nil)
	if d != "ask" || !strings.Contains(r, "of the $1/day limit") || !strings.Contains(r, "for a total of") {
		t.Fatalf("command %d: %s %s", n+1, d, r)
	}
	// ...or, with GCOST_OVER_BUDGET=deny, refuses.
	e.vars["GCOST_OVER_BUDGET"] = "deny"
	if d, _ := e.hook(false, "sess", "toolu_deny", cmd, nil); d != "deny" {
		t.Fatalf("deny mode: %s", d)
	}
	es := e.entries()
	if len(es) != n+1 { // the asked one is pending: it may run
		t.Fatalf("%d entries", len(es))
	}
	es = es[:n]
	if len(es) != n {
		t.Fatalf("%d entries", len(es))
	}
	for _, x := range es {
		if x.State != ledger.Ran || x.Source != ledger.Hook || x.Session != "sess" {
			t.Fatalf("%+v", x)
		}
	}
}

func TestPendingAndFailedCount(t *testing.T) {
	e, each := dimeEnv(t)
	e.files("photos", 2000, 1000)
	e.hook(false, "s", "t1", "gcloud storage cp -r ./photos gs://arch", nil) // no post ever comes
	e.exitCode(1)
	if code, _, _ := e.gcost("", append([]string{"--yes"}, dime...)...); code != 1 {
		t.Fatalf("gcloud's exit code: %d", code)
	}
	s := spendJSON(t, e)
	day := window(s, "day")
	if day.Commands != 2 || day.Expected < 2*each*0.99 || len(s.Pending) != 1 || s.Failed != 1 {
		t.Fatalf("pending and failed both count: %+v pending %d failed %d", day, len(s.Pending), s.Failed)
	}
	// The person clears stale pending entries; a day later it stops counting.
	e.now = T0.Add(25 * time.Hour)
	if code, out, _ := e.gcost("", "spend", "--clear-pending"); code != 0 || !strings.Contains(out, "Marked 1") {
		t.Fatalf("%d %s", code, out)
	}
	if s := spendJSON(t, e); len(s.Pending) != 0 || window(s, "all").Commands != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestEstimatesNeverAddToSpend(t *testing.T) {
	e, _ := dimeEnv(t)
	e.gcost("", append([]string{"estimate"}, dime...)...)
	e.gcost("", append([]string{"estimate", "--json"}, dime...)...)
	e.gcost("", append([]string{"--dry-run"}, dime...)...)
	e.gcost("", dime...) // no terminal and no --yes: nobody to ask, not run
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"estimate_gcloud_storage_cost","arguments":{"command":"gcloud storage cp -r ./photos gs://arch"}}}` + "\n"
	if code, out, _ := e.gcost(req, "mcp"); code != 0 || !strings.Contains(out, "Expected total") {
		t.Fatalf("mcp: %d %s", code, out)
	}
	if es := e.entries(); len(es) != 0 {
		t.Fatalf("recorded: %+v", es)
	}
	e.lookupsOnly()
}

func TestWindowsRoll(t *testing.T) {
	e, each := dimeEnv(t)
	e.gcost("", append([]string{"--yes"}, dime...)...)
	for _, c := range []struct {
		after                 time.Duration
		day, week, month, all int
	}{
		{time.Minute, 1, 1, 1, 1},
		{25 * time.Hour, 0, 1, 1, 1},
		{8 * 24 * time.Hour, 0, 0, 1, 1},
		{31 * 24 * time.Hour, 0, 0, 0, 1},
	} {
		e.now = T0.Add(c.after)
		s := spendJSON(t, e)
		got := []int{window(s, "day").Commands, window(s, "week").Commands, window(s, "month").Commands, window(s, "all").Commands}
		if !reflect.DeepEqual(got, []int{c.day, c.week, c.month, c.all}) {
			t.Errorf("after %s: %v", c.after, got)
		}
	}
	// --since leaves out what came before.
	e.now = T0.Add(40 * 24 * time.Hour)
	e.gcost("", append([]string{"--yes"}, dime...)...)
	s := spendJSON(t, e, "--since", T0.Add(39*24*time.Hour).Format("2006-01-02"))
	if w := s.Windows[len(s.Windows)-1]; w.Commands != 1 || w.Expected > each*1.01 {
		t.Errorf("since: %+v", w)
	}
	// Session limits: each Claude Code session starts at zero.
	e.vars["GCOST_BUDGET"] = "0.15/session"
	e.files("photos", 2000, 1000)
	cmd := "gcloud storage cp -r ./photos gs://arch"
	if d, _ := e.hook(false, "A", "", cmd, nil); d != "" {
		t.Fatal("first in session A")
	}
	if d, _ := e.hook(false, "A", "", cmd, nil); d != "ask" {
		t.Fatal("second in session A is over $0.15")
	}
	if d, _ := e.hook(false, "B", "", cmd, nil); d != "" {
		t.Fatal("session B starts at zero")
	}
}

func TestParallelProcessesKeepTheLedgerValid(t *testing.T) {
	e, _ := dimeEnv(t)
	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _, errs := e.gcost("", append([]string{"--yes"}, dime...)...); code != 0 {
				t.Errorf("%d %s", code, errs)
			}
		}()
	}
	wg.Wait()
	es := e.entries()
	if len(es) != n {
		t.Fatalf("%d entries, want %d", len(es), n)
	}
	for _, x := range es {
		if x.State != ledger.Ran {
			t.Errorf("%+v", x)
		}
	}
}

func TestBurstAsksAfterN(t *testing.T) {
	e := newEnv(t)
	e.bucket("std", "STANDARD", "us-central1", "region", 7)
	e.objects("std", 10, 10)
	e.vars["GCOST_BURST"] = "5/10m"
	for i := 0; i < 5; i++ {
		if d, r := e.hook(false, "s", "", "gcloud storage ls gs://std", nil); d != "" {
			t.Fatalf("%d: %s %s", i, d, r)
		}
	}
	d, r := e.hook(false, "s", "", "gcloud storage ls gs://std", nil)
	if d != "ask" || !strings.Contains(r, "5 cloud storage commands") {
		t.Fatalf("%s %s", d, r)
	}
	e.now = T0.Add(11 * time.Minute)
	if d, _ := e.hook(false, "s", "", "gcloud storage ls gs://std", nil); d != "" {
		t.Fatal("the window rolled")
	}
}

func TestLoopsAreCaught(t *testing.T) {
	e := newEnv(t)
	e.bucket("arch", "ARCHIVE", "us-central1", "region", 7)
	e.objects("arch", 0, 0)
	e.files("photos", 3, 1<<20)
	e.vars["GCOST_MAX"] = "100"
	for _, line := range []string{
		`for f in *; do gcloud storage cp "$f" gs://arch; done`,
		`ls photos | xargs -I{} gcloud storage cp photos/{} gs://arch`,
		`find photos -type f -exec gcloud storage cp {} gs://arch ';'`,
		`for f in photos/*; do gsutil cp "$f" gs://arch; done`,
	} {
		d, r := e.hook(false, "s", "", line, nil)
		if d != "ask" || !strings.Contains(r, "can't tell how many times") {
			t.Errorf("%s: %s %s", line, d, r)
		}
		if es := e.entries(); es[len(es)-1].Expected < 0.10 {
			t.Errorf("%s: recorded at %v, want at least GCOST_UNKNOWN_COST", line, es[len(es)-1].Expected)
		}
	}
	// A literal list: 3 runs, each a 1 MiB upload into Archive, multiplied.
	b := e.estimate("cp", "photos/f00000.jpg", "gs://arch")
	e.hook(false, "s", "", `for f in photos/f00000.jpg photos/f00001.jpg photos/f00002.jpg; do gcloud storage cp $f gs://arch; done`, nil)
	es := e.entries()
	last := es[len(es)-1]
	if last.Runs != 3 {
		t.Fatalf("%+v", last)
	}
	near(t, "literal list", last.Expected, 3*b.Expected)
	// gsutil outside a loop isn't gcost's to judge.
	if d, _ := e.hook(false, "s", "", "gsutil cp photos/f00000.jpg gs://arch", nil); d != "" {
		t.Error("plain gsutil")
	}
}

func TestMCPSpendStatusMatchesSpendJSON(t *testing.T) {
	e, each := dimeEnv(t)
	e.vars["GCOST_BUDGET"] = "1/day,5/week"
	e.gcost("", append([]string{"--yes"}, dime...)...)
	e.gcost("", append([]string{"--yes"}, dime...)...)
	_, cli, _ := e.gcost("", "spend", "--json")
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gcost_spend_status","arguments":{"expected_cost":%v}}}`+"\n", 1-2*each+0.01)
	code, out, errs := e.gcost(req, "mcp")
	if code != 0 {
		t.Fatal(code, errs)
	}
	var resp struct {
		Result struct {
			Structured map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err, out)
	}
	check := resp.Result.Structured["check"].(map[string]any)
	delete(resp.Result.Structured, "check")
	var want map[string]any
	json.Unmarshal([]byte(cli), &want)
	if !reflect.DeepEqual(resp.Result.Structured, want) {
		t.Errorf("mcp:\n%v\nspend --json:\n%v", resp.Result.Structured, want)
	}
	if check["allowed"] != false {
		t.Errorf("a cent over what's left must not be allowed: %v", check)
	}
	if len(e.entries()) != 2 {
		t.Error("the spend tool recorded something")
	}
}

func TestWrapperJSONStillRunsAndRecords(t *testing.T) {
	e, _ := dimeEnv(t)
	code, out, errs := e.gcost("", append([]string{"--json", "--yes"}, dime...)...)
	if code != 0 || out != "" || !strings.Contains(errs, `"expected"`) || len(e.entries()) != 1 || len(e.ran()) != 1 {
		t.Fatalf("%d %q %s", code, out, errs)
	}
}

// The person approves an overage through MCP elicitation; the hook and the wrapper honour it once.
func TestMCPApprovalUsedOnceByHookAndWrapper(t *testing.T) {
	e, _ := dimeEnv(t)
	e.files("photos", 2000, 1000)
	e.vars["GCOST_BUDGET"] = "0.05/day"
	cmd := "gcloud storage cp -r ./photos gs://arch"
	if d, _ := e.hook(false, "s", "", cmd, nil); d != "ask" {
		t.Fatalf("over $0.05 without approval: %s", d)
	}
	mcp := func(answer string) map[string]any {
		lines := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{}}}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"estimate_gcloud_storage_cost","arguments":{"command":"` + cmd + `"}}}` + "\n" + answer + "\n"
		code, out, errs := e.gcost(lines, "mcp")
		if code != 0 {
			t.Fatal(code, errs)
		}
		var last map[string]any
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			if m["id"] == 2.0 {
				last = m
			}
		}
		return last["result"].(map[string]any)["structuredContent"].(map[string]any)["budget"].(map[string]any)
	}
	// Declined: nothing approved, still denied.
	if b := mcp(`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"decline"}}`); b["approved"] != false {
		t.Fatalf("%v", b)
	}
	if d, _ := e.hook(false, "s", "", cmd, nil); d != "ask" {
		t.Fatal("declined, still over")
	}
	// Accepted: the next matching command goes through once.
	if b := mcp(`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":true}}}`); b["approved"] != true {
		t.Fatalf("%v", b)
	}
	if d, r := e.hook(false, "s", "", cmd, nil); d != "" {
		t.Fatalf("approved: %s %s", d, r)
	}
	if d, _ := e.hook(false, "s", "", cmd, nil); d != "ask" {
		t.Fatal("used once")
	}
	// The wrapper too: approve again, then `gcost --yes` without a terminal runs it once.
	mcp(`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":true}}}`)
	if code, _, errs := e.gcost("", "--yes", "cp", "-r", "./photos", "gs://arch"); code != 0 {
		t.Fatalf("wrapper with approval: %d %s", code, errs)
	}
	code, _, errs := e.gcost("", "--yes", "cp", "-r", "./photos", "gs://arch")
	if code != 4 || !strings.Contains(errs, "--yes doesn't approve it") {
		t.Fatalf("wrapper, approval used: %d %s", code, errs)
	}
	// Expired approvals don't count.
	mcp(`{"jsonrpc":"2.0","id":"gcost-elicit-1","result":{"action":"accept","content":{"approve":true}}}`)
	e.now = e.now.Add(2 * time.Hour)
	if code, _, _ := e.gcost("", "--yes", "cp", "-r", "./photos", "gs://arch"); code != 4 {
		t.Fatal("expired approval used")
	}
}

// The owner's 2¢ test: uploads of a cent each (plus soft-delete fractions) against 0.02/day.
func TestTwoCentLimit(t *testing.T) {
	e := newEnv(t)
	e.bucket("lab-test", "STANDARD", "us-central1", "region", 7)
	e.objects("lab-test", 0, 0)
	e.vars["GCOST_BUDGET"] = "0.02/day"
	cent := []string{"--local-files", "2000", "--local-bytes", "2MB", "cp", "-r", "./photos", "gs://lab-test"}
	if b := e.estimate(cent...); b.Expected < 0.01 || b.Expected > 0.0101 {
		t.Fatalf("a cent: %v", b.Expected)
	}
	// $0.01, then $0.01 more reaches $0.02 exactly: within the limit.
	for i := 1; i <= 2; i++ {
		if code, _, errs := e.gcostDevNull(append([]string{"--yes"}, cent...)...); code != 0 {
			t.Fatalf("command %d: %d %s", i, code, errs)
		}
	}
	// The hook agrees: after the two, a third asks, and its total reads more than the limit.
	e.files("photos", 2000, 1000)
	d, r := e.hook(false, "s", "", "gcloud storage cp -r ./photos gs://lab-test", nil)
	if d != "ask" || !strings.Contains(r, "for a total of $0.03") {
		t.Fatalf("third: %s %s", d, r)
	}
}

// Stdin from /dev/null (an agent's Bash tool): over budget, no prompt, exit 4, nothing declined.
func TestNoTerminalOverBudgetDevNull(t *testing.T) {
	e, _ := dimeEnv(t)
	e.vars["GCOST_BUDGET"] = "0.05/day"
	code, _, errs := e.gcostDevNull(append([]string{"--yes"}, dime...)...)
	if code != 4 || strings.Contains(errs, "[y/N]") || !strings.Contains(errs, "over budget") || !strings.Contains(errs, "--yes doesn't approve it") {
		t.Fatalf("%d %s", code, errs)
	}
	if es := e.entries(); len(es) != 0 || len(e.ran()) != 0 {
		t.Fatalf("recorded %+v, ran %v", es, e.ran())
	}
}
