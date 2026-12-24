package hook

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/pricing"
)

func runHook(t *testing.T, cmd string) string {
	t.Helper()
	return runHookIn(t, `{"tool_name":"Bash","session_id":"s1","tool_input":{"command":`+quote(cmd)+`}}`)
}

func runHookIn(t *testing.T, in string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if code := Run(strings.NewReader(in), &out, &errb); code != 0 {
		t.Fatalf("hook exit %d", code)
	}
	return out.String()
}

func runPost(t *testing.T, in string) {
	t.Helper()
	var out, errb bytes.Buffer
	if code := Post(strings.NewReader(in), &out, &errb); code != 0 || out.Len() != 0 {
		t.Fatalf("post hook: %d %q %s", code, out.String(), errb.String())
	}
}

// setup gives each test its own ledger, a fake clock, and fake lookups: an Archive bucket "big"
// and an empty Standard bucket "small".
func setup(t *testing.T) *time.Time {
	t.Helper()
	t.Setenv("GCOST_HOME", t.TempDir())
	t.Setenv("GCOST_BUDGET", "")
	t.Setenv("GCOST_BURST", "")
	t.Setenv("GCOST_MAX", "1")
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	Now = func() time.Time { return now }
	arch := &facts.Bucket{Name: "big", Class: "ARCHIVE", ClassKnown: true, LocationKnown: true, Location: pricing.Location{Name: "us-central1", Type: "region"},
		SoftDeleteDays: 7, LookupOps: 1, ProjectNumber: "1", Source: "fake"}
	std := *arch
	std.Name, std.Class = "small", "STANDARD"
	sizes := make([]int64, 70000)
	for i := range sizes {
		sizes[i] = 800_000
	}
	Source = &facts.Fake{Buckets: map[string]*facts.Bucket{"big": arch, "small": &std}, Count: map[string][3]int64{"big": {0, 0, 0}, "small": {0, 0, 0}},
		LocalSet: &facts.Local{Files: 70000, Bytes: 56e9, Sizes: sizes}}
	t.Cleanup(func() { Source, Now = nil, ledger.Clock })
	return &now
}

func ledgerEntries(t *testing.T) []ledger.Entry {
	t.Helper()
	l, _ := ledger.Open()
	es, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func decision(t *testing.T, out string) (string, string) {
	t.Helper()
	if out == "" {
		return "", ""
	}
	var o struct {
		H struct {
			D string `json:"permissionDecision"`
			R string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &o); err != nil {
		t.Fatal(err, out)
	}
	return o.H.D, o.H.R
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

func TestHook(t *testing.T) {
	setup(t)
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

func TestPreRecordsPendingAndPostMarksIt(t *testing.T) {
	setup(t)
	t.Setenv("GCOST_MAX", "100")
	line := "gcloud storage cp -r ./photos gs://big && gcloud storage ls gs://small"
	if out := runHook(t, line); out != "" {
		t.Fatalf("under the limit stays silent: %s", out)
	}
	es := ledgerEntries(t)
	if len(es) != 2 || es[0].State != ledger.Pending || es[0].Source != ledger.Hook || es[0].Session != "s1" || es[0].Bucket != "big" || es[0].Expected < 4 {
		t.Fatalf("%+v", es)
	}
	// Another session's identical line, and a post for a different line, leave them pending.
	runPost(t, `{"tool_name":"Bash","session_id":"s2","tool_input":{"command":`+quote(line)+`}}`)
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"gcloud storage ls gs://other"}}`)
	for _, e := range ledgerEntries(t) {
		if e.State != ledger.Pending {
			t.Fatalf("wrong match: %+v", e)
		}
	}
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_input":{"command":`+quote(line)+`},"tool_response":{"stdout":"","exit_code":0}}`)
	for _, e := range ledgerEntries(t) {
		if e.State != ledger.Ran || e.Exit == nil || *e.Exit != 0 {
			t.Fatalf("not marked ran: %+v", e)
		}
	}
	// tool_use_id is preferred when Claude Code sends it.
	runHookIn(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu1","tool_input":{"command":"gcloud storage ls gs://small"}}`)
	runHookIn(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu2","tool_input":{"command":"gcloud storage ls gs://small"}}`)
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu2","tool_input":{"command":"gcloud storage ls gs://small"},"tool_response":{"exitCode":1}}`)
	es = ledgerEntries(t)
	if es[2].ToolUse != "tu1" || es[2].State != ledger.Pending || es[3].State != ledger.Failed || *es[3].Exit != 1 {
		t.Fatalf("%+v\n%+v", es[2], es[3])
	}
	// PostToolUseFailure carries the exit code in its error text.
	runHookIn(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu3","tool_input":{"command":"gcloud storage ls gs://small"}}`)
	runPost(t, `{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","session_id":"s1","tool_use_id":"tu3","tool_input":{"command":"gcloud storage ls gs://small"},"error":"Exit code 2\nERROR: (gcloud) boom"}`)
	if es := ledgerEntries(t); es[4].State != ledger.Failed || *es[4].Exit != 2 {
		t.Fatalf("%+v", es[4])
	}
	// No exit code at all: ran, never failed.
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu1","tool_input":{"command":"gcloud storage ls gs://small"},"tool_response":{"stdout":"x"}}`)
	if es := ledgerEntries(t); es[2].State != ledger.Ran || es[2].Exit != nil {
		t.Fatalf("%+v", es[2])
	}
}

func TestOverBudget(t *testing.T) {
	setup(t)
	t.Setenv("GCOST_MAX", "100")
	t.Setenv("GCOST_BUDGET", "6/day")
	cp := "gcloud storage cp -r ./photos gs://big"
	if out := runHook(t, cp); out != "" {
		t.Fatalf("first is under $6: %s", out)
	}
	// The first never got a post: pending still counts. Over budget asks the person, with the totals.
	d, r := decision(t, runHook(t, cp))
	if d != "ask" || !strings.Contains(r, "over budget") || !strings.Contains(r, "of the $6/day limit") || !strings.Contains(r, "for a total of $8.52") ||
		!strings.Contains(r, "GCOST_BUDGET") || !strings.Contains(r, "An agent must not change it") {
		t.Fatalf("%s: %s", d, r)
	}
	if es := ledgerEntries(t); len(es) != 2 {
		t.Fatalf("an asked command may run, so it's recorded: %+v", es)
	}
	// A budget the agent writes into its own command line is ignored: only the hook's env counts.
	if d, _ = decision(t, runHook(t, "GCOST_BUDGET=1000/day "+cp)); d != "ask" {
		t.Fatalf("inline GCOST_BUDGET raised the limit: %s", d)
	}
	// GCOST_OVER_BUDGET=deny refuses instead, and records nothing.
	t.Setenv("GCOST_OVER_BUDGET", "deny")
	n := len(ledgerEntries(t))
	if d, r = decision(t, runHook(t, cp)); d != "deny" || !strings.Contains(r, "over budget") {
		t.Fatalf("deny mode: %s %s", d, r)
	}
	if len(ledgerEntries(t)) != n {
		t.Fatal("a denied command isn't recorded")
	}
	// Session limits follow the session id.
	t.Setenv("GCOST_BUDGET", "6/session")
	if d, _ := decision(t, runHookIn(t, `{"tool_name":"Bash","session_id":"other","tool_input":{"command":"gcloud storage cp -r ./photos gs://big"}}`)); d == "deny" {
		t.Fatal("a new session starts at zero")
	}
	if d, _ := decision(t, runHook(t, cp)); d != "deny" {
		t.Fatal("same session is over")
	}
	// A broken budget asks rather than letting everything through or blocking.
	t.Setenv("GCOST_BUDGET", "lots")
	if d, r := decision(t, runHook(t, "gcloud storage ls gs://small")); d != "ask" || !strings.Contains(r, "can't check your budget") {
		t.Fatalf("%s %s", d, r)
	}
}

func TestApprovalIsUsedOnceAndExpires(t *testing.T) {
	now := setup(t)
	t.Setenv("GCOST_MAX", "100")
	t.Setenv("GCOST_BUDGET", "1/day")
	t.Setenv("GCOST_OVER_BUDGET", "deny") // so "not approved" shows as a deny
	cp := "gcloud storage cp -r ./photos gs://big"
	l, _ := ledger.Open()
	l.Now = func() time.Time { return *now }
	exp := now.Add(time.Hour)
	// What gcost mcp writes when the person approves this command (about $4.26, worst $4.61).
	a, _ := l.Add(ledger.Entry{Source: ledger.MCP, State: ledger.Approved, Command: "gcloud storage cp -r ./photos gs://big", Expected: 4.3, Worst: 4.7, Expires: &exp})
	if d, r := decision(t, runHook(t, cp)); d != "" {
		t.Fatalf("approved command: %s %s", d, r)
	}
	es := ledgerEntries(t)
	var got ledger.Entry
	for _, e := range es {
		if e.ID == a.ID {
			got = e
		}
	}
	if got.State != ledger.Used {
		t.Fatalf("approval not used up: %+v", got)
	}
	var last ledger.Entry
	for _, e := range es {
		if e.Source == ledger.Hook {
			last = e
		}
	}
	if last.State != ledger.Pending || !last.Counts() || !strings.Contains(last.Note, "approved by the person") {
		t.Fatalf("the approved command still counts: %+v", last)
	}
	// Used once: the same command again is over budget again.
	if d, _ := decision(t, runHook(t, cp)); d != "deny" {
		t.Fatal("an approval works once")
	}
	// It doesn't cover another command either.
	exp2 := now.Add(time.Hour)
	l.Add(ledger.Entry{Source: ledger.MCP, State: ledger.Approved, Command: "gcloud storage cp -r ./other gs://big", Expected: 5, Worst: 5, Expires: &exp2})
	if d, _ := decision(t, runHook(t, cp)); d != "deny" {
		t.Fatal("an approval for another command must not raise the budget for this one")
	}
	// And it lapses.
	l.Add(ledger.Entry{Source: ledger.MCP, State: ledger.Approved, Command: "gcloud storage cp -r ./photos gs://big", Expected: 5, Worst: 5, Expires: &exp2})
	*now = now.Add(61 * time.Minute)
	if d, _ := decision(t, runHook(t, cp)); d != "deny" {
		t.Fatal("an expired approval")
	}
}

func TestBurstAsks(t *testing.T) {
	now := setup(t)
	t.Setenv("GCOST_BURST", "3/10m")
	for i := 0; i < 3; i++ {
		if out := runHook(t, "gcloud storage ls gs://small"); out != "" {
			t.Fatalf("command %d: %s", i+1, out)
		}
	}
	d, r := decision(t, runHook(t, "gcloud storage ls gs://small"))
	if d != "ask" || !strings.Contains(r, "3 cloud storage commands in the last 10m0s") || !strings.Contains(r, "GCOST_BURST=3/10m") {
		t.Fatalf("%s: %s", d, r)
	}
	*now = now.Add(11 * time.Minute)
	if out := runHook(t, "gcloud storage ls gs://small"); out != "" {
		t.Fatalf("the window rolled: %s", out)
	}
}

func TestLoops(t *testing.T) {
	setup(t)
	t.Setenv("GCOST_MAX", "100")
	d, r := decision(t, runHook(t, `for f in ./photos/*; do gcloud storage cp "$f" gs://small; done`))
	if d != "ask" || !strings.Contains(r, "can't tell how many times") || !strings.Contains(r, "cp -r") || !strings.Contains(r, "pack them") {
		t.Fatalf("%s: %s", d, r)
	}
	if es := ledgerEntries(t); es[len(es)-1].Expected < 0.10 || !strings.Contains(es[len(es)-1].Note, "GCOST_UNKNOWN_COST") {
		t.Fatalf("an uncountable loop is recorded at least at GCOST_UNKNOWN_COST: %+v", es[len(es)-1])
	}
	if d, _ = decision(t, runHook(t, `find ./photos -type f -exec gcloud storage cp {} gs://small ';'`)); d != "ask" {
		t.Fatal("find -exec must ask")
	}
	if d, _ = decision(t, runHook(t, `ls | xargs -I{} gsutil cp {} gs://small`)); d != "ask" {
		t.Fatal("gsutil in xargs must ask")
	}
	// A literal list multiplies: 30 × the per-run cost of uploading ./photos into Archive (~$4.3).
	t.Setenv("GCOST_MAX", "50")
	list := strings.Repeat("./photos ", 30)
	d, r = decision(t, runHook(t, "for d in "+list+"; do gcloud storage cp -r $d gs://big; done"))
	if d != "ask" || !strings.Contains(r, "runs 30 times in a for loop") {
		t.Fatalf("%s: %s", d, r)
	}
	es := ledgerEntries(t)
	if last := es[len(es)-1]; last.Runs != 30 || last.Expected < 30*4 {
		t.Fatalf("%+v", last)
	}
}
