package ledger

import (
	"bufio"
	"encoding/json"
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
	e, err := l.Add(Entry{Command: "gcloud storage cp a gs://b", Bucket: "b", Expected: 0.1, Worst: 0.2, State: Pending})
	if err != nil || e.ID == "" || !e.Time.Equal(t0) || e.Source != Wrapper {
		t.Fatalf("%+v %v", e, err)
	}
	c.t = t0.Add(time.Minute)
	if err := l.Finish(e.ID, 0); err != nil {
		t.Fatal(err)
	}
	e2, _ := l.Add(Entry{Command: "x", Source: Hook, State: Pending})
	_ = l.Finish(e2.ID, 3)
	got, err := l.Read()
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if got[0].State != Ran || *got[0].Exit != 0 || got[0].Command != "gcloud storage cp a gs://b" || !got[0].Updated.Equal(t0.Add(time.Minute)) {
		t.Errorf("first: %+v", got[0])
	}
	if got[1].State != Failed || *got[1].Exit != 3 || !got[1].Counts() {
		t.Errorf("second: %+v", got[1])
	}
	// Append-only: four lines, the first never rewritten.
	data, _ := os.ReadFile(l.Path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], `"state":"pending"`) {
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
			e, err := mine.Add(Entry{Command: strings.Repeat("x", 3000), State: Pending, Expected: 0.1})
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
	if _, err := l.Add(Entry{State: Pending}); err != nil {
		t.Fatalf("stale lock not broken: %v", err)
	}
	// A fresh lock held by someone else makes us wait, then give up with a clear error.
	os.WriteFile(lp, []byte("1"), 0o600)
	defer func(w time.Duration) { lockWait = w }(lockWait)
	lockWait = 50 * time.Millisecond
	if _, err := l.Add(Entry{State: Pending}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("want a lock error, got %v", err)
	}
}

func TestClearPending(t *testing.T) {
	l, c := newLedger(t)
	old, _ := l.Add(Entry{State: Pending, Expected: 1})
	c.t = t0.Add(20 * time.Hour)
	fresh, _ := l.Add(Entry{State: Pending, Expected: 1})
	c.t = t0.Add(25 * time.Hour)
	n, err := l.ClearPending(24 * time.Hour)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	got, _ := l.Read()
	for _, e := range got {
		switch e.ID {
		case old.ID:
			if e.State != Unknown || e.Counts() {
				t.Errorf("old: %+v", e)
			}
		case fresh.ID:
			if e.State != Pending {
				t.Errorf("fresh: %+v", e)
			}
		}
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

func TestBudgetWindowsAndPendingCount(t *testing.T) {
	es := []Entry{
		{ID: "1", Time: t0.Add(-48 * time.Hour), State: Ran, Expected: 3, Worst: 4},      // outside the day, inside the week
		{ID: "2", Time: t0.Add(-2 * time.Hour), State: Ran, Expected: 2, Worst: 2.5},     // inside the day
		{ID: "3", Time: t0.Add(-1 * time.Hour), State: Pending, Expected: 1, Worst: 1.5}, // pending counts
		{ID: "4", Time: t0.Add(-1 * time.Hour), State: Failed, Expected: 0.25},           // failed counts (partial writes)
		{ID: "5", Time: t0.Add(-1 * time.Hour), State: Declined, Expected: 9},            // declined never does
		{ID: "6", Time: t0.Add(-1 * time.Hour), State: Unknown, Expected: 9},             // cleared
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
		{Time: t0.Add(-3 * time.Minute), State: Pending, Expected: 0.1, Runs: 3},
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
	es := []Entry{
		{ID: "1", Time: t0.Add(-40 * 24 * time.Hour), State: Ran, Expected: 100, Command: "old", Bucket: "a"},
		{ID: "2", Time: t0.Add(-2 * time.Hour), State: Ran, Expected: 2, Worst: 3, Command: "cp x gs://a", Bucket: "a"},
		{ID: "3", Time: t0.Add(-30 * time.Hour), State: Ran, Expected: 1, Command: "cp x gs://a", Bucket: "a"},
		{ID: "4", Time: t0.Add(-10 * time.Minute), State: Pending, Expected: 0.5, Command: "ls gs://b", Bucket: "b", Source: Hook},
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
	if len(s.Pending) != 1 || s.Declined != 1 {
		t.Errorf("pending %v declined %d", s.Pending, s.Declined)
	}
	txt := s.Text(t0)
	for _, want := range []string{"Last 24 hours:", "$2.50", "$5/day", "Top buckets", "gs://a", "Pending (1", "1 declined"} {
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

func TestApprovals(t *testing.T) {
	exp := t0.Add(time.Hour)
	es := []Entry{
		{ID: "a", State: Approved, Command: "gcloud storage cp a gs://b", Expected: 2, Worst: 2.5, Expires: &exp},
		{ID: "any", State: Approved, Expected: 1, Expires: &exp},
		{ID: "u", State: Used, Command: "gcloud storage cp a gs://b", Expected: 99, Expires: &exp},
	}
	if a, ok := FindApproval(es, "gcloud storage cp a gs://b", 2.4, t0); !ok || a.ID != "a" {
		t.Errorf("covered up to its worst case: %v %v", a.ID, ok)
	}
	if _, ok := FindApproval(es, "gcloud storage cp a gs://b", 3, t0); ok {
		t.Error("more than approved")
	}
	if a, ok := FindApproval(es, "gcloud storage ls gs://b", 0.5, t0); !ok || a.ID != "any" {
		t.Error("an amount approval covers any one command up to it")
	}
	if _, ok := FindApproval(es, "gcloud storage ls gs://b", 1.5, t0); ok {
		t.Error("another command, over the amount")
	}
	if _, ok := FindApproval(es, "gcloud storage cp a gs://b", 1, exp); ok {
		t.Error("expired")
	}
	if n, _ := BurstCount(es, Burst{N: 1, Window: time.Hour}, t0); n != 0 {
		t.Error("approvals aren't commands")
	}
	t.Setenv("GCOST_APPROVAL_TTL", "")
	if ApprovalTTL() != time.Hour {
		t.Error("default TTL")
	}
	t.Setenv("GCOST_APPROVAL_TTL", "5m")
	if ApprovalTTL() != 5*time.Minute {
		t.Error("TTL")
	}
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
