package ledger

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Summary is what `gcost spend` prints.
type Summary struct {
	Ledger      string        `json:"ledger"`
	Since       *time.Time    `json:"since,omitempty"`
	Windows     []WindowSpend `json:"windows"`
	Limits      []LimitSpend  `json:"limits"`
	Top         []Group       `json:"topCommands"`
	Buckets     []Group       `json:"topBuckets"`
	Holds       []Entry       `json:"holds"`       // live holds: counted until confirmed, cancelled or expired
	Unconfirmed []Entry       `json:"unconfirmed"` // holds that expired unconfirmed (not counted)
	Failed      int           `json:"failed"`
	Declined    int           `json:"declined"`
	Running     []Up          `json:"running"` // resources gcost recorded that no delete through gcost has ended
}

// WindowSpend is spend in one window.
type WindowSpend struct {
	Window string `json:"window"`
	Totals
}

// LimitSpend is one configured limit and what's been spent against it.
type LimitSpend struct {
	Limit string  `json:"limit"`
	Spent Totals  `json:"spent"`
	Left  float64 `json:"left"`
}

// Group is spend by command or bucket.
type Group struct {
	Name string `json:"name"`
	Totals
}

// Summarize builds the summary. With since set, only entries from then on are looked at, and an
// extra "since" window is added.
func Summarize(path string, entries []Entry, limits []Limit, now time.Time, since *time.Time) Summary {
	if since != nil {
		var kept []Entry
		for _, e := range entries {
			if !e.Time.Before(*since) {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	s := Summary{Ledger: path, Since: since, Holds: []Entry{}, Unconfirmed: []Entry{}, Limits: []LimitSpend{}}
	for _, w := range []string{"hour", "day", "week", "month"} {
		s.Windows = append(s.Windows, WindowSpend{Window: w, Totals: Spend(entries, Limit{Window: w, Span: spans[w]}, now, "")})
	}
	var all Totals
	ended := Ended(entries)
	s.Running = RunningNow(entries, now)
	if s.Running == nil {
		s.Running = []Up{}
	}
	cmds, buckets := map[string]*Totals{}, map[string]*Totals{}
	for _, e := range entries {
		switch e.State {
		case Failed:
			s.Failed++
		case Declined:
			s.Declined++
		case Held:
			if e.Live(now) {
				s.Holds = append(s.Holds, e)
			} else {
				s.Unconfirmed = append(s.Unconfirmed, e)
			}
		}
		if !e.Counts(now) {
			continue
		}
		if e.Running != nil && e.Running.Rate > 0 {
			c, _ := runningCost(e, time.Time{}, now, ended)
			all.Expected += c
			all.Worst += max(c, e.Worst)
		} else {
			all.Expected += e.Expected
			all.Worst += e.Worst
		}
		all.Commands += e.N()
		add(cmds, e.Command, e)
		for _, b := range strings.Split(e.Bucket, ",") {
			if b != "" {
				add(buckets, b, e)
			}
		}
	}
	name := "all"
	if since != nil {
		name = "since " + since.Format("2006-01-02")
	}
	s.Windows = append(s.Windows, WindowSpend{Window: name, Totals: all})
	for _, l := range limits {
		if l.Window == "session" {
			continue // per Claude Code session; the hook checks it
		}
		sp := Spend(entries, l, now, "")
		left := l.Amount - sp.Expected
		if left < 0 {
			left = 0
		}
		s.Limits = append(s.Limits, LimitSpend{Limit: l.String(), Spent: sp, Left: left})
	}
	s.Top, s.Buckets = top(cmds, 5), top(buckets, 5)
	return s
}

func add(m map[string]*Totals, k string, e Entry) {
	t := m[k]
	if t == nil {
		t = &Totals{}
		m[k] = t
	}
	t.Expected += e.Expected
	t.Worst += e.Worst
	t.Commands += e.N()
}

func top(m map[string]*Totals, n int) []Group {
	out := []Group{}
	for k, t := range m {
		out = append(out, Group{Name: k, Totals: *t})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Expected != out[j].Expected {
			return out[i].Expected > out[j].Expected
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Text is the summary for people.
func (s Summary) Text(now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "gcost spend (ledger %s)\n", s.Ledger)
	fmt.Fprintln(&b, "  Counted: commands that ran, failed (they may have written part) or are still pending, by expected cost (worst case in brackets).")
	for _, w := range s.Windows {
		label := map[string]string{"hour": "Last hour", "day": "Last 24 hours", "week": "Last 7 days", "month": "Last 30 days", "all": "All time"}[w.Window]
		if label == "" {
			label = strings.ToUpper(w.Window[:1]) + w.Window[1:]
		}
		fmt.Fprintf(&b, "  %-16s %10s  (worst %s)  %d commands\n", label+":", money(w.Expected), money(w.Worst), w.Commands)
	}
	if len(s.Running) > 0 {
		var day float64
		for _, r := range s.Running {
			day += r.PerHour * 24
		}
		fmt.Fprintf(&b, "\nRunning (billed by the hour until deleted through gcost; `gcost gone NAME` if you deleted it elsewhere): %s a day\n", money(day))
		for _, r := range s.Running {
			fmt.Fprintf(&b, "  %s  since %s, %s/hour (%s a day)\n", r.Name, r.Since.Local().Format("2006-01-02 15:04"), money(r.PerHour), money(r.PerHour*24))
		}
	}
	if len(s.Limits) > 0 {
		fmt.Fprintln(&b, "\nLimits (GCOST_BUDGET):")
		for _, l := range s.Limits {
			fmt.Fprintf(&b, "  %-12s spent %s, %s left\n", l.Limit, money(l.Spent.Expected), money(l.Left))
		}
	}
	if len(s.Top) > 0 {
		fmt.Fprintln(&b, "\nTop commands:")
		for _, g := range s.Top {
			fmt.Fprintf(&b, "  %10s  ×%-4d %s\n", money(g.Expected), g.Commands, g.Name)
		}
	}
	if len(s.Buckets) > 0 {
		fmt.Fprintln(&b, "\nTop buckets:")
		for _, g := range s.Buckets {
			fmt.Fprintf(&b, "  %10s  ×%-4d gs://%s\n", money(g.Expected), g.Commands, g.Name)
		}
	}
	if len(s.Holds) > 0 {
		fmt.Fprintf(&b, "\nHolds (%d; counted until confirmed with `gcost confirmed <id>`, cancelled with `gcost cancel <id>`, or expired):\n", len(s.Holds))
		for _, e := range s.Holds {
			fmt.Fprintf(&b, "  %s  %s ago  %s  %s  %s\n", e.ID, now.Sub(e.Time).Round(time.Minute), e.Source, money(e.Expected), e.Command)
		}
	}
	if len(s.Unconfirmed) > 0 {
		fmt.Fprintf(&b, "\nUnconfirmed (%d; holds that expired without being confirmed, so not counted: denied, never run, or run without `gcost confirmed`):\n", len(s.Unconfirmed))
		for _, e := range s.Unconfirmed {
			fmt.Fprintf(&b, "  %s  %s ago  %s  %s  %s\n", e.ID, now.Sub(e.Time).Round(time.Minute), e.Source, money(e.Expected), e.Command)
		}
	}
	if s.Failed > 0 {
		fmt.Fprintf(&b, "\n%d failed (counted).\n", s.Failed)
	}
	if s.Declined > 0 {
		fmt.Fprintf(&b, "Not counted: %d declined.\n", s.Declined)
	}
	return b.String()
}
