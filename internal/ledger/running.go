package ledger

import (
	"sort"
	"time"
)

// Running is what an entry leaves running (Rate and Names), or what it ends (Ends: a delete).
//
// How it's counted, so it can never be under-counted:
//   - The create's hold is Rate × GCOST_RUNNING_HORIZON (default 24 hours): its Expected.
//   - In every budget window, a resource still running counts the larger of that hold (in the
//     window the create falls in) and Rate × the hours it ran inside the window. So a VM left on
//     for a week counts 24 hours in every daily window and 7 days in a monthly one, not just the
//     first day's hold.
//   - A failed or uncertain create counts too: it may exist.
//   - Only a delete through gcost that exits 0, naming the same kind, project, location and
//     name, ends it (the delete is recorded with a $0 hold for that). Deleted another way (the
//     console), it keeps counting until you run `gcost gone <resource>`.
type Running struct {
	Rate  float64  `json:"rate,omitempty"` // $/hour, all of Names together
	Names []string `json:"names,omitempty"`
	Ends  []string `json:"ends,omitempty"`
}

// Ended maps each resource name to when a successful delete ended it.
func Ended(entries []Entry) map[string]time.Time {
	m := map[string]time.Time{}
	for _, e := range entries {
		if e.Running == nil || e.State != Ran {
			continue
		}
		for _, n := range e.Running.Ends {
			if t, ok := m[n]; !ok || e.Updated.Before(t) {
				m[n] = e.Updated
			}
		}
	}
	return m
}

// runningCost is what a running entry costs in [start, now]: the larger of its hold (if made in
// the window) and its rate over the hours each of its resources was alive in the window.
func runningCost(e Entry, start, now time.Time, ended map[string]time.Time) (float64, bool) {
	var run float64
	alive := false
	per := e.Running.Rate / float64(max(len(e.Running.Names), 1))
	for _, n := range e.Running.Names {
		end := now
		if t, ok := ended[n]; ok && !t.Before(e.Time) && !t.After(now) {
			end = t
		} else {
			alive = true
		}
		from := e.Time
		if from.Before(start) {
			from = start
		}
		if end.After(from) {
			run += per * end.Sub(from).Hours()
		}
	}
	hold := 0.0
	if !e.Time.Before(start) {
		hold = e.Expected
	}
	if run > hold {
		return run, alive
	}
	return hold, alive
}

// RunningNow lists resources gcost recorded that no successful delete has ended, with their
// $/hour, oldest first.
type Up struct {
	Name    string    `json:"name"`
	Since   time.Time `json:"since"`
	PerHour float64   `json:"perHour"`
}

func RunningNow(entries []Entry, now time.Time) []Up {
	ended := Ended(entries)
	var out []Up
	for _, e := range entries {
		if e.Running == nil || e.Running.Rate == 0 || !e.Counts(now) {
			continue
		}
		per := e.Running.Rate / float64(max(len(e.Running.Names), 1))
		for _, n := range e.Running.Names {
			if t, ok := ended[n]; ok && !t.Before(e.Time) {
				continue
			}
			out = append(out, Up{Name: n, Since: e.Time, PerHour: per})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
