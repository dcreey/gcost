package ledger

import (
	"math"
	"testing"
	"time"
)

// A resource left running is counted by the hour in every window, never less than its hold; a
// successful delete ends it, a failed one doesn't.
func TestRunningCounts(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	vm := Entry{ID: "a", Time: t0, Updated: t0, State: Ran, Source: Wrapper, Command: "gcloud compute instances create vm",
		Expected: 24, Worst: 24, Running: &Running{Rate: 1, Names: []string{"instance|p|z|vm"}}}
	day, month := Limit{Window: "day", Span: 24 * time.Hour}, Limit{Window: "month", Span: 30 * 24 * time.Hour}
	spend := func(es []Entry, l Limit, at time.Time) float64 { return Spend(es, l, at, "").Expected }
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	es := []Entry{vm}
	if got := spend(es, day, t0.Add(time.Hour)); !near(got, 24) {
		t.Errorf("first hour: the hold, %v", got)
	}
	if got := spend(es, day, t0.Add(72*time.Hour)); !near(got, 24) {
		t.Errorf("day 3, daily: %v", got)
	}
	if got := spend(es, month, t0.Add(72*time.Hour)); !near(got, 72) {
		t.Errorf("day 3, monthly: %v", got)
	}
	// A failed delete ends nothing; a successful one does.
	failed := Entry{ID: "b", Time: t0.Add(72 * time.Hour), Updated: t0.Add(72 * time.Hour), State: Failed, Source: Wrapper,
		Running: &Running{Ends: []string{"instance|p|z|vm"}}}
	es = append(es, failed)
	if got := spend(es, month, t0.Add(96*time.Hour)); !near(got, 96) {
		t.Errorf("after a failed delete: %v", got)
	}
	del := Entry{ID: "c", Time: t0.Add(96 * time.Hour), Updated: t0.Add(96 * time.Hour), State: Ran, Source: Wrapper,
		Running: &Running{Ends: []string{"instance|p|z|vm"}}}
	es = append(es, del)
	if got := spend(es, day, t0.Add(240*time.Hour)); !near(got, 0) {
		t.Errorf("deleted, a week later, daily: %v", got)
	}
	if got := spend(es, month, t0.Add(240*time.Hour)); !near(got, 96) {
		t.Errorf("deleted, monthly: %v", got)
	}
	if up := RunningNow(es, t0.Add(240*time.Hour)); len(up) != 0 {
		t.Errorf("still running: %+v", up)
	}
	if up := RunningNow([]Entry{vm}, t0.Add(time.Hour)); len(up) != 1 || up[0].PerHour != 1 {
		t.Errorf("%+v", up)
	}
	// A create that failed may still exist: it counts too. Two names: deleting one halves the rate.
	two := Entry{ID: "d", Time: t0, Updated: t0, State: Failed, Source: Hook, Expected: 48, Worst: 48,
		Running: &Running{Rate: 2, Names: []string{"x", "y"}}}
	delx := Entry{ID: "e", Time: t0.Add(24 * time.Hour), Updated: t0.Add(24 * time.Hour), State: Ran, Source: Hook, Running: &Running{Ends: []string{"x"}}}
	if got := spend([]Entry{two, delx}, month, t0.Add(48*time.Hour)); !near(got, 24+48) {
		t.Errorf("two VMs, one deleted after a day: %v", got)
	}
	// Summary: the all-time window and the running list.
	s := Summarize("", []Entry{vm}, nil, t0.Add(72*time.Hour), nil)
	if all := s.Windows[len(s.Windows)-1]; !near(all.Expected, 72) || len(s.Running) != 1 {
		t.Errorf("%+v %+v", all, s.Running)
	}
}

// Create, delete, create again, delete again: each create is ended by the first delete after it.
// And a cluster's delete ends its node pools (a name ending in *).
func TestRunningRecreateAndPools(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	mk := func(id string, h int, names ...string) Entry {
		return Entry{ID: id, Time: at(h), Updated: at(h), State: Ran, Source: Wrapper, Expected: 1, Worst: 1, Running: &Running{Rate: 1, Names: names}}
	}
	del := func(id string, h int, names ...string) Entry {
		return Entry{ID: id, Time: at(h), Updated: at(h), State: Ran, Source: Wrapper, Running: &Running{Ends: names}}
	}
	es := []Entry{mk("a", 0, "vm"), del("b", 2, "vm"), mk("c", 5, "vm"), del("d", 7, "vm")}
	if up := RunningNow(es, at(10)); len(up) != 0 {
		t.Errorf("recreated and deleted again, still running: %+v", up)
	}
	month := Limit{Window: "month", Span: 30 * 24 * time.Hour}
	if got := Spend(es, month, at(10), "").Expected; math.Abs(got-4) > 1e-9 {
		t.Errorf("two 2-hour runs: %v", got)
	}
	pools := []Entry{mk("e", 0, "node-pool|p|z|c1/np"), del("f", 3, "cluster|p|z|c1", "node-pool|p|z|c1/*")}
	if up := RunningNow(pools, at(5)); len(up) != 0 {
		t.Errorf("pool outlived its cluster: %+v", up)
	}
}

// A resource created long ago keeps counting, though Read looks back only LookBack: its records
// are also kept in a small side file that Read always reads.
func TestRunningOutlivesLookBack(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	l := &Ledger{Path: t.TempDir() + "/ledger.jsonl", Now: func() time.Time { return now }}
	e, err := l.Add(Entry{Source: Wrapper, State: Held, Command: "gcloud compute instances create vm", Expected: 24, Worst: 24,
		Running: &Running{Rate: 1, Names: []string{"instance|p|z|vm"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Finish(e.ID, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ { // two months of other commands
		now = now.Add(30 * time.Hour)
		l.Add(Entry{Source: Wrapper, State: Ran, Command: "gcloud storage ls", Expected: 0.0001, Worst: 0.0001})
	}
	es, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	if up := RunningNow(es, now); len(up) != 1 {
		t.Fatalf("the VM fell out of the ledger: %+v", up)
	}
	day := Limit{Window: "day", Span: 24 * time.Hour}
	if got := Spend(es, day, now, "").Expected; got < 24 {
		t.Fatalf("daily spend %v, want at least 24", got)
	}
}
