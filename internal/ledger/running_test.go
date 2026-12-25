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
