package hook

import (
	"bytes"
	"encoding/json"
	"os"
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
	if out := runHook(t, "gcloud storage batch-operations jobs create j --bucket=big --put-metadata=a=b"); !strings.Contains(out, "ask") {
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

func TestPreHoldsAndPostConfirms(t *testing.T) {
	setup(t)
	t.Setenv("GCOST_MAX", "100")
	line := "gcloud storage cp -r ./photos gs://big && gcloud storage ls gs://small"
	if out := runHook(t, line); out != "" {
		t.Fatalf("under the limit stays silent: %s", out)
	}
	es := ledgerEntries(t)
	if len(es) != 2 || es[0].State != ledger.Held || es[0].Expires == nil || es[0].Source != ledger.Hook || es[0].Session != "s1" || es[0].Bucket != "big" || es[0].Expected < 4 {
		t.Fatalf("%+v", es)
	}
	// Another session's identical line, and a post for a different line, leave them held.
	runPost(t, `{"tool_name":"Bash","session_id":"s2","tool_input":{"command":`+quote(line)+`}}`)
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"gcloud storage ls gs://other"}}`)
	for _, e := range ledgerEntries(t) {
		if e.State != ledger.Held {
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
	if es[2].ToolUse != "tu1" || es[2].State != ledger.Held || es[3].State != ledger.Failed || *es[3].Exit != 1 {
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
	// The first never got a post: its hold is live, so it still counts. Over budget asks the person, with the totals.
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

// A hold gcost mcp placed (and the person approved there) is adopted by the hook: no second hold,
// no second ask, and the post hook confirms it.
func TestAdoptsMCPHold(t *testing.T) {
	now := setup(t)
	t.Setenv("GCOST_MAX", "1")
	t.Setenv("GCOST_BUDGET", "1/day")
	t.Setenv("GCOST_OVER_BUDGET", "deny") // so "not approved" shows as a deny
	cp := "gcloud storage cp -r ./photos gs://big"
	l, _ := ledger.Open()
	l.Now = func() time.Time { return *now }
	// What gcost mcp places when the person approves this command (about $4.26).
	lim, _ := ledger.ParseBudget("1/day")
	h, _, err := l.PlaceHold(ledger.Entry{Source: ledger.MCP, Command: cp, Expected: 4.3, Worst: 4.7}, lim, true)
	if err != nil || !h.OverOK {
		t.Fatal(h, err)
	}
	in := `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu9","tool_input":{"command":` + quote(cp) + `}}`
	if d, r := decision(t, runHookIn(t, in)); d != "" {
		t.Fatalf("approved MCP hold: %s %s", d, r)
	}
	es := ledgerEntries(t)
	if len(es) != 1 || es[0].ID != h.ID || es[0].ToolUse != "tu9" || es[0].Session != "s1" || es[0].State != ledger.Held {
		t.Fatalf("adopted, not held twice: %+v", es)
	}
	if s := ledger.Spend(es, lim[0], *now, ""); s.Expected != 4.3 || s.Commands != 1 {
		t.Fatalf("counted once: %+v", s)
	}
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu9","tool_input":{"command":`+quote(cp)+`},"tool_response":{"exit_code":0}}`)
	if es := ledgerEntries(t); es[0].State != ledger.Ran {
		t.Fatalf("confirmed: %+v", es[0])
	}
	// Taken once: the same command again is over budget again.
	if d, _ := decision(t, runHook(t, cp)); d != "deny" {
		t.Fatal("a hold is adopted once")
	}
	// A hold for another command doesn't cover this one.
	t.Setenv("GCOST_BUDGET", "100/day")
	lim, _ = ledger.ParseBudget("100/day")
	l.PlaceHold(ledger.Entry{Source: ledger.MCP, Command: "gcloud storage cp -r ./other gs://big", Expected: 5}, lim, false)
	runHook(t, cp)
	if es := ledgerEntries(t); len(es) != 3 || es[2].Source != ledger.Hook {
		t.Fatalf("%+v", es)
	}
	// An MCP hold the person didn't approve (it fit the budget) is adopted too, but the $1 ask stays.
	h2, _, _ := l.PlaceHold(ledger.Entry{Source: ledger.MCP, Command: cp, Expected: 4.3, Worst: 4.7}, lim, false)
	d, _ := decision(t, runHook(t, cp))
	es = ledgerEntries(t)
	if d != "ask" || len(es) != 4 || es[3].ID != h2.ID || es[3].Call == "" {
		t.Fatalf("%s %+v", d, es)
	}
	// An expired MCP hold isn't adopted.
	l.PlaceHold(ledger.Entry{Source: ledger.MCP, Command: "gcloud storage ls gs://small"}, lim, false)
	*now = now.Add(16 * time.Minute)
	runHook(t, "gcloud storage ls gs://small")
	if es := ledgerEntries(t); len(es) != 6 {
		t.Fatalf("%d entries", len(es))
	}
}

// gcost estimate's hold is adopted too: estimate, run under the hook, then gcost confirmed counts
// the command once.
func TestAdoptsEstimateHold(t *testing.T) {
	setup(t)
	t.Setenv("GCOST_MAX", "100")
	cp := "gcloud storage cp -r ./photos gs://big"
	l, _ := ledger.Open()
	l.Now = Now
	h, _, _ := l.PlaceHold(ledger.Entry{Source: ledger.CLI, Command: cp, Expected: 4.3, Worst: 4.7}, nil, false)
	in := `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu1","tool_input":{"command":` + quote(cp) + `}}`
	runHookIn(t, in)
	runPost(t, `{"tool_name":"Bash","session_id":"s1","tool_use_id":"tu1","tool_input":{"command":`+quote(cp)+`},"tool_response":{"stdout":""}}`)
	es := ledgerEntries(t)
	if len(es) != 1 || es[0].ID != h.ID || es[0].State != ledger.Ran {
		t.Fatalf("%+v", es)
	}
	if _, done, _, err := l.Confirm(h.ID, nil, cp); done || err != nil {
		t.Fatal("the agent's gcost confirmed changes nothing")
	}
}

// The person denies the command at Claude Code's prompt: no post hook fires. The hold counts for
// 15 minutes, then expires; after 3 such holds in a session the hook asks before placing more.
func TestDeniedCommandsExpire(t *testing.T) {
	now := setup(t)
	t.Setenv("GCOST_MAX", "100")
	lim, _ := ledger.ParseBudget("100/day")
	cp := "gcloud storage cp -r ./photos gs://big"
	runHook(t, cp)
	spent := func() float64 { return ledger.Spend(ledgerEntries(t), lim[0], *now, "").Expected }
	if spent() < 4 {
		t.Fatal("the hold counts at once")
	}
	*now = now.Add(15 * time.Minute)
	if spent() != 0 {
		t.Fatal("expired after 15 minutes")
	}
	for i := 0; i < 2; i++ {
		if out := runHook(t, cp); out != "" {
			t.Fatalf("%d unconfirmed: %s", i+1, out)
		}
		*now = now.Add(16 * time.Minute)
	}
	// Another session isn't affected.
	if out := runHookIn(t, `{"tool_name":"Bash","session_id":"s2","tool_input":{"command":`+quote(cp)+`}}`); out != "" {
		t.Fatalf("other session: %s", out)
	}
	d, r := decision(t, runHook(t, cp))
	if d != "ask" || !strings.Contains(r, "3 cloud storage commands in this session") || !strings.Contains(r, "never confirmed") {
		t.Fatalf("%s %s", d, r)
	}
	// A day later they've aged out.
	*now = now.Add(25 * time.Hour)
	if out := runHook(t, cp); out != "" {
		t.Fatalf("a day later: %s", out)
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

// countingSource fails the test on any lookup.
type countingSource struct {
	facts.Fake
	t *testing.T
}

func (c *countingSource) Bucket(n string) (*facts.Bucket, error) {
	c.t.Errorf("a lookup of gs://%s on a command with no storage command", n)
	return nil, nil
}

// An ordinary Bash command makes no lookups, opens no ledger and returns at once.
func TestNonStorageCommandIsFree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GCOST_HOME", home)
	t.Setenv("GCOST_GCLOUD", "/nonexistent/gcloud")
	Source = &countingSource{t: t}
	t.Cleanup(func() { Source = nil })
	for _, cmd := range []string{"ls -la", "go test ./... && git status", "echo gs://not-a-command", "cat storage.txt | grep cp"} {
		start := time.Now()
		if out := runHook(t, cmd); out != "" {
			t.Errorf("%q: %s", cmd, out)
		}
		if d := time.Since(start); d > 20*time.Millisecond {
			t.Errorf("%q took %v; an ordinary command must take a few milliseconds", cmd, d)
		}
	}
	if es, _ := os.ReadDir(home); len(es) > 0 {
		t.Errorf("the hook wrote %v for commands with no storage command", es)
	}
}

func BenchmarkNonStorageCommand(b *testing.B) {
	in := `{"tool_name":"Bash","session_id":"s1","tool_input":{"command":"go test ./... && git status && make build"}}`
	b.Setenv("GCOST_HOME", b.TempDir())
	for i := 0; i < b.N; i++ {
		var out, errb bytes.Buffer
		Run(strings.NewReader(in), &out, &errb)
	}
}
