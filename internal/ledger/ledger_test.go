package ledger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// clock is a fake clock tests move by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newLedger(t *testing.T) (*Ledger, *clock) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GCOST_HOME", dir)
	l, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	if l.Path != filepath.Join(dir, "ledger.jsonl") {
		t.Fatalf("path %s", l.Path)
	}
	c := &clock{t0}
	l.Now = c.now
	return l, c
}

func TestAppendAndStateUpdates(t *testing.T) {
	l, c := newLedger(t)
	e, err := l.Add(Entry{Command: "gcloud storage cp a gs://b", Bucket: "b", Expected: 0.1, Worst: 0.2, State: Held})
	if err != nil || e.ID == "" || !e.Time.Equal(t0) || e.Source != Wrapper {
		t.Fatalf("%+v %v", e, err)
	}
	c.t = t0.Add(time.Minute)
	if err := l.Finish(e.ID, 0); err != nil {
		t.Fatal(err)
	}
	e2, _ := l.Add(Entry{Command: "x", Source: Hook, State: Held})
	_ = l.Finish(e2.ID, 3)
	got, err := l.Read()
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if got[0].State != Ran || *got[0].Exit != 0 || got[0].Command != "gcloud storage cp a gs://b" || !got[0].Updated.Equal(t0.Add(time.Minute)) {
		t.Errorf("first: %+v", got[0])
	}
	if got[1].State != Failed || *got[1].Exit != 3 || !got[1].Counts(c.t) {
		t.Errorf("second: %+v", got[1])
	}
	// Append-only: four lines, the first never rewritten.
	data, _ := os.ReadFile(l.Path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], `"state":"held"`) {
		t.Errorf("lines: %q", lines)
	}
	if st, _ := os.Stat(l.Path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestReadSkipsBrokenLines(t *testing.T) {
	l, _ := newLedger(t)
	os.WriteFile(l.Path, []byte(`{"id":"a","time":"2026-12-24T12:00:00Z","state":"pending","source":"hook","expected":1}
not json
{"id":"zzz","time":"2026-12-24T12:00:00Z","state":"ran"}
{"id":"a","time":"2026-12-24T12:01:00Z","state":"ran","exit":0}
{"id":"b","time":"2026-12-24T12:02:00Z","state":"pen`), 0o600)
	got, err := l.Read()
	if err != nil || len(got) != 1 || got[0].State != Ran {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := (&Ledger{Path: filepath.Join(t.TempDir(), "none")}).Read(); err != nil {
		t.Error("a missing ledger is empty, not an error")
	}
}

// Parallel agents: every record lands whole.
func TestParallelWritersDontCorrupt(t *testing.T) {
	l, _ := newLedger(t)
	var wg sync.WaitGroup
	const n = 40
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := &Ledger{Path: l.Path, Now: l.Now} // its own handle, like another process
			e, err := mine.Add(Entry{Command: strings.Repeat("x", 3000), State: Held, Expected: 0.1})
			if err != nil {
				t.Error(err)
				return
			}
			if err := mine.Finish(e.ID, 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f, _ := os.Open(l.Path)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	lines := 0
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line %d corrupt: %v", lines, err)
		}
		lines++
	}
	got, _ := l.Read()
	if lines != 2*n || len(got) != n {
		t.Fatalf("%d lines, %d entries", lines, len(got))
	}
	for _, e := range got {
		if e.State != Ran {
			t.Errorf("%s: %s", e.ID, e.State)
		}
	}
}

func TestStaleLockIsBroken(t *testing.T) {
	l, _ := newLedger(t)
	os.MkdirAll(filepath.Dir(l.Path), 0o700)
	lp := l.Path + ".lock"
	os.WriteFile(lp, []byte("1"), 0o600)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(lp, old, old)
	if _, err := l.Add(Entry{State: Held}); err != nil {
		t.Fatalf("stale lock not broken: %v", err)
	}
	// A fresh lock held by someone else makes us wait, then give up with a clear error.
	os.WriteFile(lp, []byte("1"), 0o600)
	defer func(w time.Duration) { lockWait = w }(lockWait)
	lockWait = 50 * time.Millisecond
	if _, err := l.Add(Entry{State: Held}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("want a lock error, got %v", err)
	}
}

func TestHolds(t *testing.T) {
	t.Setenv("GCOST_HOLD_TTL", "")
	if HoldTTL() != 15*time.Minute {
		t.Fatal("default TTL")
	}
	l, c := newLedger(t)
	lim, _ := ParseBudget("1/day")
	cmd := "gcloud storage cp a gs://b"
	spent := func() float64 {
		es, _ := l.Read()
		return Spend(es, lim[0], c.t, "").Expected
	}
	h, over, err := l.PlaceHold(Entry{Command: cmd, Expected: 0.25, Worst: 0.5, Source: CLI}, lim, false)
	if err != nil || len(over) != 0 || len(h.ID) != 6 || h.State != Held || !h.Expires.Equal(t0.Add(15*time.Minute)) {
		t.Fatalf("%+v %v %v", h, over, err)
	}
	if spent() != 0.25 {
		t.Fatal("a hold counts at once")
	}
	// Confirmed with a different command: warns, still records.
	c.t = t0.Add(time.Minute)
	e, done, warning, err := l.Confirm(h.ID, nil, "gcloud storage cp z gs://b")
	if err != nil || !done || e.State != Ran || !strings.Contains(warning, "differs") {
		t.Fatalf("%+v %v %q %v", e, done, warning, err)
	}
	// Confirming twice does nothing.
	exit := 1
	if e, done, _, err := l.Confirm(h.ID, &exit, cmd); err != nil || done || e.State != Ran {
		t.Errorf("twice: %+v %v %v", e, done, err)
	}
	if _, _, _, err := l.Confirm("nope", nil, ""); err != ErrUnknownHold {
		t.Errorf("unknown: %v", err)
	}
	// Failed counts too.
	f, _, _ := l.PlaceHold(Entry{Command: cmd, Expected: 0.25}, lim, false)
	if e, _, _, err := l.Confirm(f.ID, &exit, ""); err != nil || e.State != Failed {
		t.Errorf("failed: %+v %v", e, err)
	}
	// Cancel releases.
	x, _, _ := l.PlaceHold(Entry{Command: cmd, Expected: 0.25}, lim, false)
	if spent() != 0.75 {
		t.Fatalf("three holds: %v", spent())
	}
	if e, err := l.Cancel(x.ID); err != nil || e.State != Cancelled || spent() != 0.5 {
		t.Errorf("cancel: %+v %v %v", e, err, spent())
	}
	if _, err := l.Cancel(h.ID); err != ErrConfirmed {
		t.Errorf("cancel a confirmed one: %v", err)
	}
	if e, _, _, _ := l.Confirm(x.ID, nil, ""); e.State != Cancelled {
		t.Error("confirming a cancelled hold changes nothing")
	}
	// Over the budget: no hold, unless the person approved it.
	if h, over, _ := l.PlaceHold(Entry{Command: cmd, Expected: 0.75}, lim, false); h.ID != "" || len(over) != 1 {
		t.Errorf("over: %+v %v", h, over)
	}
	a, over, _ := l.PlaceHold(Entry{Command: cmd, Expected: 0.75, Source: MCP}, lim, true)
	if a.ID == "" || len(over) != 0 || !a.OverOK {
		t.Errorf("approved: %+v %v", a, over)
	}
	// Expiry: an unconfirmed hold stops counting after 15 minutes, and is counted as unconfirmed.
	c.t = t0.Add(time.Minute + 15*time.Minute - time.Second)
	if spent() != 1.25 {
		t.Errorf("before expiry %v", spent())
	}
	c.t = t0.Add(16 * time.Minute)
	if spent() != 0.5 {
		t.Errorf("after expiry %v", spent())
	}
	es, _ := l.Read()
	if n := UnconfirmedCount(es, c.t, "", MCP); n != 1 {
		t.Errorf("unconfirmed %d", n)
	}
	if n := UnconfirmedCount(es, c.t.Add(25*time.Hour), "", MCP); n != 0 {
		t.Error("only the last 24 hours")
	}
	// Confirming an expired hold records it (the command ran) and says it had expired.
	if e, done, _, err := l.Confirm(a.ID, nil, ""); err != ErrExpiredHold || !done || e.State != Ran || spent() != 1.25 {
		t.Errorf("expired: %+v %v %v %v", e, done, err, spent())
	}
}

func TestAdoptableAndUniqueIDs(t *testing.T) {
	exp, gone := t0.Add(time.Minute), t0.Add(-time.Minute)
	es := []Entry{
		{ID: "a", Source: MCP, State: Held, Command: "c", Expires: &exp},
		{ID: "b", Source: MCP, State: Held, Command: "c", Expires: &exp, ToolUse: "tu1"}, // taken
		{ID: "d", Source: MCP, State: Held, Command: "c", Expires: &gone},                // expired
		{ID: "e", Source: Hook, State: Held, Command: "c", Expires: &exp},                // not MCP
	}
	if h, ok := FindAdoptable(es, "c", 0, 0, t0); !ok || h.ID != "a" {
		t.Errorf("%v %v", h.ID, ok)
	}
	if _, ok := FindAdoptable(es[1:], "c", 0, 0, t0); ok {
		t.Error("only live, untaken MCP holds")
	}
	// Adopt ties the hold to a tool call.
	l, _ := newLedger(t)
	h, _ := l.Add(Entry{Source: MCP, State: Held, Command: "c"})
	_ = l.Update(func(_ []Entry, tx *Tx) error { tx.Adopt(h.ID, "tu", "s", "k"); return nil })
	got, _ := l.Read()
	if len(got) != 1 || got[0].ToolUse != "tu" || got[0].Session != "s" || got[0].Source != MCP || got[0].State != Held {
		t.Errorf("adopted %+v", got)
	}
	// Ids are unique: a preset id that's taken is replaced.
	seen := map[string]bool{h.ID: true}
	for i := 0; i < 300; i++ {
		e, _ := l.Add(Entry{ID: h.ID, State: Held})
		if seen[e.ID] || len(e.ID) < 6 || len(e.ID) > 8 {
			t.Fatalf("id %q", e.ID)
		}
		seen[e.ID] = true
	}
}

// An older ledger's pending records read as holds placed at their time.
func TestPendingMigratesToHolds(t *testing.T) {
	l, c := newLedger(t)
	old := `{"id":"0123456789abcdef","time":"2026-12-24T12:00:00Z","state":"pending","source":"hook","command":"x","expected":0.5,"toolUse":"tu"}` + "\n"
	if err := os.WriteFile(l.Path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Read()
	if len(got) != 1 || got[0].State != Held || !got[0].Expires.Equal(t0.Add(15*time.Minute)) || !got[0].Counts(t0) {
		t.Fatalf("%+v", got)
	}
	if got[0].Counts(t0.Add(15 * time.Minute)) {
		t.Error("it expires like any hold")
	}
	if _, _, _, err := l.Confirm(got[0].ID, nil, ""); err != nil {
		t.Error(err)
	}
	c.t = t0.Add(time.Hour)
	got, _ = l.Read()
	if got[0].State != Ran || !got[0].Counts(c.t) {
		t.Errorf("confirmed %+v", got[0])
	}
}

// Parallel holds near the limit: the check and the hold are one locked step, so two processes
// never both take the last cent.
func TestParallelHoldsNeverOverspend(t *testing.T) {
	l, _ := newLedger(t)
	lim, _ := ParseBudget("0.10/day")
	var wg sync.WaitGroup
	var mu sync.Mutex
	placed := 0
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := &Ledger{Path: l.Path, Now: l.Now}
			h, _, err := mine.PlaceHold(Entry{Command: "c", Expected: 0.01}, lim, false)
			if err != nil {
				t.Error(err)
			}
			if h.ID != "" {
				mu.Lock()
				placed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	es, _ := l.Read()
	if s := Spend(es, lim[0], t0, ""); placed != 10 || s.Commands != 10 {
		t.Fatalf("placed %d, spend %+v", placed, s)
	}
}

func TestParseBudget(t *testing.T) {
	l, err := ParseBudget("5/day, $20/week,50/months,10/session,1/hour")
	if err != nil || len(l) != 5 {
		t.Fatal(l, err)
	}
	if l[0].Amount != 5 || l[0].Span != 24*time.Hour || l[1].Amount != 20 || l[2].Window != "month" || l[3].Window != "session" {
		t.Errorf("%+v", l)
	}
	for _, bad := range []string{"5", "x/day", "5/fortnight", "-1/day"} {
		if _, err := ParseBudget(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	t.Setenv("GCOST_BUDGET", "nonsense")
	if _, err := LimitsFromEnv(); err == nil {
		t.Error("a broken GCOST_BUDGET must be an error, not no budget")
	}
	t.Setenv("GCOST_BUDGET", "")
	if l, err := LimitsFromEnv(); l != nil || err != nil {
		t.Error("unset budget")
	}
}

func TestBudgetWindowsAndHoldsCount(t *testing.T) {
	live, gone := t0.Add(time.Minute), t0.Add(-45*time.Minute)
	es := []Entry{
		{ID: "1", Time: t0.Add(-48 * time.Hour), State: Ran, Expected: 3, Worst: 4},                   // outside the day, inside the week
		{ID: "2", Time: t0.Add(-2 * time.Hour), State: Ran, Expected: 2, Worst: 2.5},                  // inside the day
		{ID: "3", Time: t0.Add(-1 * time.Hour), State: Held, Expected: 1, Worst: 1.5, Expires: &live}, // a live hold counts
		{ID: "4", Time: t0.Add(-1 * time.Hour), State: Failed, Expected: 0.25},                        // failed counts (partial writes)
		{ID: "5", Time: t0.Add(-1 * time.Hour), State: Declined, Expected: 9},                         // declined never does
		{ID: "6", Time: t0.Add(-1 * time.Hour), State: Held, Expected: 9, Expires: &gone},             // expired unconfirmed
		{ID: "8", Time: t0.Add(-1 * time.Hour), State: Cancelled, Expected: 9},                        // released
		{ID: "7", Time: t0.Add(-1 * time.Hour), State: Ran, Expected: 0.5, Session: "s1"},
	}
	day, _ := ParseBudget("4/day")
	s := Spend(es, day[0], t0, "")
	if s.Expected != 3.75 || s.Worst != 4 || s.Commands != 4 {
		t.Errorf("day: %+v", s)
	}
	week, _ := ParseBudget("10/week")
	if s := Spend(es, week[0], t0, ""); s.Expected != 6.75 {
		t.Errorf("week: %+v", s)
	}
	// 3.75 spent today + 0.20 = 3.95: under 4. + 0.60 = 4.35: over.
	if o := Check(es, day, t0, "", 0.20); len(o) != 0 {
		t.Errorf("under: %v", o)
	}
	o := Check(es, day, t0, "", 0.60)
	if len(o) != 1 || !strings.Contains(o[0].String(), "spent $3.75 in the last 24 hours (worst case $4.00) of the $4/day limit; this adds $0.60, for a total of $4.35") {
		t.Fatalf("over: %v", o)
	}
	sess, _ := ParseBudget("1/session")
	if o := Check(es, sess, t0, "s1", 0.6); len(o) != 1 {
		t.Error("session limit: 0.50 + 0.60 > 1")
	}
	if o := Check(es, sess, t0, "s2", 0.6); len(o) != 0 {
		t.Error("another session starts at zero")
	}
	if o := Check(es, sess, t0, "", 99); len(o) != 0 {
		t.Error("no session id: the session limit doesn't apply")
	}
}

func TestBurst(t *testing.T) {
	live := t0.Add(time.Minute)
	t.Setenv("GCOST_BURST", "")
	if b := BurstFromEnv(); b.N != 20 || b.Window != 10*time.Minute || b.String() != "20/10m" {
		t.Errorf("default %+v %s", b, b)
	}
	t.Setenv("GCOST_BURST", "5/1h")
	if b := BurstFromEnv(); b.N != 5 || b.Window != time.Hour {
		t.Errorf("%+v", b)
	}
	t.Setenv("GCOST_BURST", "off")
	if b := BurstFromEnv(); b.N != 0 {
		t.Error("off")
	}
	es := []Entry{
		{Time: t0.Add(-20 * time.Minute), State: Ran, Expected: 5},
		{Time: t0.Add(-5 * time.Minute), State: Ran, Expected: 0.1},
		{Time: t0.Add(-4 * time.Minute), State: Declined, Expected: 7},
		{Time: t0.Add(-3 * time.Minute), State: Held, Expected: 0.1, Runs: 3, Expires: &live},
		{Time: t0.Add(-3 * time.Minute), State: Cancelled, Expected: 0.1},
	}
	n, tot := BurstCount(es, Burst{N: 3, Window: 10 * time.Minute}, t0)
	if n != 5 || tot.Expected != 0.2 {
		t.Errorf("n %d %+v", n, tot)
	}
}

func TestUnknownCost(t *testing.T) {
	t.Setenv("GCOST_UNKNOWN_COST", "")
	if UnknownCost() != 0.10 {
		t.Error("default")
	}
	t.Setenv("GCOST_UNKNOWN_COST", "$0.5")
	if UnknownCost() != 0.5 {
		t.Error("set")
	}
}

func TestRedact(t *testing.T) {
	// Secret-shaped values are assembled here so secret scanners don't flag this file.
	oauth := "ya" + "29." + "a0AfH6SMBx" + strings.Repeat("q", 20)
	apiKey := "AI" + "za" + "SyA" + strings.Repeat("1234567890", 4)
	long := strings.Repeat("Ab3", 15)
	for _, c := range []struct{ in, want string }{
		{"gcloud storage cp a gs://b/photos/2026/IMG_0001.jpg", "gcloud storage cp a gs://b/photos/2026/IMG_0001.jpg"},
		{"gcloud storage cp -r ./x gs://my-company-production-backups-us-central1/2026/x", "gcloud storage cp -r ./x gs://my-company-production-backups-us-central1/2026/x"},
		{"gcloud storage cp PXL_20261224_123456789012_LongCameraName.jpg gs://b", "gcloud storage cp PXL_20261224_123456789012_LongCameraName.jpg gs://b"},
		{"gcloud --access-token-file /tmp/tok storage ls gs://b", "gcloud --access-token-file [REDACTED] storage ls gs://b"},
		{"gcloud storage cp https://example.com/f?X-Goog-Signature=abc&x=1 gs://b", "gcloud storage cp https://example.com/f?[REDACTED] gs://b"},
		{"CLOUDSDK_AUTH_ACCESS_" + "TOKEN=" + oauth + " gcloud storage ls", "CLOUDSDK_AUTH_ACCESS_TOKEN=[REDACTED] gcloud storage ls"},
		{"gcloud storage ls --billing-project=p " + oauth, "gcloud storage ls --billing-project=p [REDACTED]"},
		{"curl -H Authorization: Bearer abc.def gs://b", "curl -H Authorization: [REDACTED] gs://b"},
		{"gcloud storage hmac create --k" + "ey=" + apiKey, "gcloud storage hmac create --key=[REDACTED]"},
		{"x " + long, "x [REDACTED]"},
		{"X=" + long, "X=[REDACTED]"},
	} {
		if got := Redact(c.in); got != c.want {
			t.Errorf("Redact(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestSummary(t *testing.T) {
	live, gone := t0.Add(5*time.Minute), t0.Add(-5*time.Minute)
	es := []Entry{
		{ID: "1", Time: t0.Add(-40 * 24 * time.Hour), State: Ran, Expected: 100, Command: "old", Bucket: "a"},
		{ID: "2", Time: t0.Add(-2 * time.Hour), State: Ran, Expected: 2, Worst: 3, Command: "cp x gs://a", Bucket: "a"},
		{ID: "3", Time: t0.Add(-30 * time.Hour), State: Ran, Expected: 1, Command: "cp x gs://a", Bucket: "a"},
		{ID: "4", Time: t0.Add(-10 * time.Minute), State: Held, Expected: 0.5, Command: "ls gs://b", Bucket: "b", Source: Hook, Expires: &live},
		{ID: "6", Time: t0.Add(-20 * time.Minute), State: Held, Expected: 7, Command: "rm gs://c/x", Source: Hook, Expires: &gone},
		{ID: "5", Time: t0, State: Declined, Expected: 9},
	}
	lim, _ := ParseBudget("5/day,10/session")
	s := Summarize("/x/ledger.jsonl", es, lim, t0, nil)
	if s.Windows[1].Expected != 2.5 || s.Windows[2].Expected != 3.5 || s.Windows[4].Expected != 103.5 {
		t.Errorf("windows %+v", s.Windows)
	}
	if len(s.Limits) != 1 || s.Limits[0].Left != 2.5 {
		t.Errorf("limits %+v", s.Limits)
	}
	if s.Top[0].Name != "old" || s.Top[1].Name != "cp x gs://a" || s.Top[1].Commands != 2 || s.Buckets[0].Name != "a" {
		t.Errorf("top %+v %+v", s.Top, s.Buckets)
	}
	if len(s.Holds) != 1 || len(s.Unconfirmed) != 1 || s.Declined != 1 {
		t.Errorf("holds %v unconfirmed %v declined %d", s.Holds, s.Unconfirmed, s.Declined)
	}
	txt := s.Text(t0)
	for _, want := range []string{"Last 24 hours:", "$2.50", "$5/day", "Top buckets", "gs://a", "Holds (1", "Unconfirmed (1", "rm gs://c/x", "1 declined"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	since := t0.Add(-24 * time.Hour)
	s = Summarize("", es, nil, t0, &since)
	if last := s.Windows[len(s.Windows)-1]; last.Window != "since 2026-12-23" || last.Expected != 2.5 {
		t.Errorf("since: %+v", last)
	}
}

func TestOverBudgetMode(t *testing.T) {
	t.Setenv("GCOST_OVER_BUDGET", "")
	if OverBudgetMode() != "ask" {
		t.Error("default ask")
	}
	t.Setenv("GCOST_OVER_BUDGET", "Deny")
	if OverBudgetMode() != "deny" {
		t.Error("deny")
	}
}

// $0.01 + $0.01 against $0.02 is within it, even with soft-delete fractions of a cent.
func TestAtTheLimitIsWithin(t *testing.T) {
	lim, _ := ParseBudget("0.02/day")
	es := []Entry{{Time: t0, State: Ran, Expected: 0.0100004}}
	if o := Check(es, lim, t0, "", 0.0100004); len(o) != 0 {
		t.Fatalf("at the limit: %v", o)
	}
	o := Check(es, lim, t0, "", 0.0101)
	if len(o) != 1 {
		t.Fatal("a hundredth of a cent over is over")
	}
	if s := o[0].String(); !strings.Contains(s, "for a total of $0.0201") {
		t.Errorf("an over total must not read as the limit: %s", s)
	}
	if !overLimit(0.03, 0.02) || overLimit(0.02, 0.02) || overLimit(0.020049, 0.02) {
		t.Error("overLimit")
	}
}

// A ledger years long: Read looks back LookBack from the end and gives the same totals as reading
// it all, quickly.
func TestLongLedgerReadsOnlyTheRecentWindow(t *testing.T) {
	l, c := newLedger(t)
	f, err := os.Create(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	const n = 100_000
	start := t0.Add(-2 * 365 * 24 * time.Hour)
	step := (2 * 365 * 24 * time.Hour) / n
	for i := 0; i < n; i++ {
		e := Entry{ID: fmt.Sprintf("%06x", i), Time: start.Add(time.Duration(i) * step), Source: Wrapper, State: Ran,
			Command: "gcloud storage cp a gs://b/", Expected: 0.001, Worst: 0.002, Session: "s"}
		js, _ := json.Marshal(e)
		w.Write(js)
		w.WriteByte('\n')
	}
	w.Flush()
	f.Close()
	// Timed against reading the whole file on the same machine, best of 3 each, so a slow CI
	// runner doesn't fail it but reading everything does.
	best := func(read func() ([]Entry, error)) (es []Entry, d time.Duration, err error) {
		for i := 0; i < 3; i++ {
			t1 := time.Now()
			if es, err = read(); err != nil {
				return nil, 0, err
			}
			if took := time.Since(t1); i == 0 || took < d {
				d = took
			}
		}
		return es, d, nil
	}
	all, whole, err := best(l.ReadAll)
	if err != nil || len(all) != n {
		t.Fatalf("ReadAll: %d %v", len(all), err)
	}
	recent, took, err := best(l.Read)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) >= n/10 {
		t.Errorf("Read returned %d of %d entries; it should stop past %v", len(recent), n, LookBack)
	}
	limits, _ := ParseBudget("1/hour,5/day,20/week,50/month,10/session")
	for _, lim := range limits {
		if lim.Window == "session" {
			continue // a session limit looks back LookBack at most
		}
		a, r := Spend(all, lim, c.now(), "s"), Spend(recent, lim, c.now(), "s")
		if a != r {
			t.Errorf("%s: whole ledger %+v, recent window %+v", lim, a, r)
		}
	}
	if took > whole/4 {
		t.Errorf("reading the recent window of a %d-entry ledger took %v; the whole file takes %v", n, took, whole)
	}
	t.Logf("%d entries, %d KB: Read returned %d in %v (the whole file: %v)", n, func() int64 { st, _ := os.Stat(l.Path); return st.Size() >> 10 }(), len(recent), took, whole)
}

// An id reused long after its first entry (new ids are checked only against the recent window)
// is a new entry, not dropped as a duplicate.
func TestReusedIDLongAfterIsANewEntry(t *testing.T) {
	l, c := newLedger(t)
	old := Entry{ID: "abc123", Time: c.now().Add(-90 * 24 * time.Hour), Source: Wrapper, State: Ran, Expected: 1}
	if _, err := l.Add(old); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Add(Entry{ID: "abc123", Source: Wrapper, State: Ran, Expected: 2}); err != nil {
		t.Fatal(err)
	}
	all, _ := l.ReadAll()
	if len(all) != 2 || all[1].Expected != 2 {
		t.Fatalf("%+v", all)
	}
}

func TestBudgetRejectsNaNAndInfAndPlaceHoldUsesGate(t *testing.T) {
	for _, bad := range []string{"NaN/day", "Inf/day", "-Inf/day"} {
		if _, err := ParseBudget(bad); err == nil {
			t.Errorf("ParseBudget(%q): expected error", bad)
		}
	}
	l, _ := newLedger(t)
	limits, _ := ParseBudget("5/day")
	h, over, err := l.PlaceHold(Entry{Source: CLI, Command: "gcloud storage cp a gs://b", Expected: 1, Worst: 10, Gate: 10}, limits, false)
	if err != nil || h.ID != "" || len(over) == 0 {
		t.Fatalf("PlaceHold must gate on Gate=10 over 5/day limit: hold=%+v over=%v err=%v", h, over, err)
	}
}
