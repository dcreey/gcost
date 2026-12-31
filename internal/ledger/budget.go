package ledger

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Limit is one spending limit, such as 5/day.
type Limit struct {
	Amount float64       `json:"amount"`
	Window string        `json:"window"` // hour, day, week, month or session
	Span   time.Duration `json:"-"`      // 0 for session
}

func (l Limit) String() string { return fmt.Sprintf("%s/%s", trimMoney(l.Amount), l.Window) }

// Label says which window it is in words.
func (l Limit) Label() string {
	switch l.Window {
	case "hour":
		return "in the last hour"
	case "day":
		return "in the last 24 hours"
	case "week":
		return "in the last 7 days"
	case "month":
		return "in the last 30 days"
	}
	return "in this session"
}

// Windows are rolling: a day is the last 24 hours, not since midnight, so nothing resets at a
// boundary and lets twice the limit through.
var spans = map[string]time.Duration{
	"hour": time.Hour, "day": 24 * time.Hour, "week": 7 * 24 * time.Hour, "month": 30 * 24 * time.Hour, "session": 0,
}

// ParseBudget reads "5/day", "$20/week,50/month", "10/session".
func ParseBudget(s string) ([]Limit, error) {
	var out []Limit
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		amt, win, ok := strings.Cut(part, "/")
		if !ok {
			return nil, fmt.Errorf("budget %q: write it as amount/window, e.g. 5/day", part)
		}
		n, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(amt), "$"), 64)
		if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("budget %q: %q is not an amount", part, amt)
		}
		win = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(win)), "s")
		span, ok := spans[win]
		if !ok {
			return nil, fmt.Errorf("budget %q: the window must be hour, day, week, month or session", part)
		}
		out = append(out, Limit{Amount: n, Window: win, Span: span})
	}
	return out, nil
}

// LimitsFromEnv reads GCOST_BUDGET. A broken value is an error, not "no budget": the person
// meant to set one.
func LimitsFromEnv() ([]Limit, error) {
	v := os.Getenv("GCOST_BUDGET")
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	l, err := ParseBudget(v)
	if err != nil {
		return nil, fmt.Errorf("GCOST_BUDGET: %w", err)
	}
	return l, nil
}

// UnknownCost is what a command gcost can't price counts as: GCOST_UNKNOWN_COST, default $0.10.
func UnknownCost() float64 {
	if v := os.Getenv("GCOST_UNKNOWN_COST"); v != "" {
		if n, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64); err == nil && n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) {
			return n
		}
	}
	return 0.10
}

// Burst is how many cloud commands may run in a window before the hook asks.
type Burst struct {
	N      int
	Window time.Duration
}

func (b Burst) String() string { return fmt.Sprintf("%d/%s", b.N, shortDur(b.Window)) }

// BurstFromEnv reads GCOST_BURST ("20/10m", the default; "0" turns it off).
func BurstFromEnv() Burst {
	def := Burst{N: 20, Window: 10 * time.Minute}
	v := strings.TrimSpace(os.Getenv("GCOST_BURST"))
	if v == "" {
		return def
	}
	if v == "0" || v == "off" {
		return Burst{}
	}
	n, w, ok := strings.Cut(v, "/")
	cnt, err := strconv.Atoi(strings.TrimSpace(n))
	if err != nil || cnt < 0 {
		return def
	}
	b := Burst{N: cnt, Window: def.Window}
	if ok {
		if d, err := time.ParseDuration(strings.TrimSpace(w)); err == nil && d > 0 {
			b.Window = d
		}
	}
	return b
}

// Totals is spend in a window.
type Totals struct {
	Expected float64 `json:"expected"`
	Worst    float64 `json:"worst"`
	Commands int     `json:"commands"`
}

// in reports whether e falls in the window ending now.
func in(e Entry, l Limit, now time.Time, session string) bool {
	if l.Window == "session" {
		return session != "" && e.Session == session
	}
	return !e.Time.Before(now.Add(-l.Span))
}

// Spend sums confirmed runs (ran, failed) and live holds in the limit's window, and what
// resources gcost recorded cost while they ran in it (see Running).
func Spend(entries []Entry, l Limit, now time.Time, session string) Totals {
	var t Totals
	var ended Ends
	for _, e := range entries {
		if e.Running != nil && e.Running.Rate > 0 && e.Counts(now) && l.Window != "session" {
			if ended == nil {
				ended = Ended(entries)
			}
			c, _ := runningCost(e, now.Add(-l.Span), now, ended)
			if c > 0 {
				t.Expected += c
				t.Worst += max(c, c*e.Worst/max(e.Expected, 1e-12))
				if in(e, l, now, session) {
					t.Commands += e.N()
				}
			}
			continue
		}
		if e.Counts(now) && in(e, l, now, session) {
			t.Expected += e.Expected
			t.Worst += e.Worst
			t.Commands += e.N()
		}
	}
	return t
}

// Over is a limit a command would break.
type Over struct {
	Limit Limit
	Spent Totals
	Adds  float64
}

func (o Over) String() string {
	total := o.Spent.Expected + o.Adds
	m := money
	if money(total) == money(o.Limit.Amount) {
		m = money4 // never show an over-limit total that reads the same as the limit
	}
	return fmt.Sprintf("spent %s %s (worst case %s) of the %s limit; this adds %s, for a total of %s",
		m(o.Spent.Expected), o.Limit.Label(), m(o.Spent.Worst), o.Limit, m(o.Adds), m(total))
}

// overLimit compares at the precision a person sees, a hundredth of a cent: soft-delete
// fractions of a cent don't tip $0.01 + $0.01 over a $0.02 limit, and reaching the limit exactly
// is within it.
func overLimit(total, limit float64) bool {
	return math.Round(total*1e4) > math.Round(limit*1e4)
}

func money4(v float64) string { return "$" + strconv.FormatFloat(v, 'f', 4, 64) }

// OverBudgetMode is GCOST_OVER_BUDGET: "ask" (the default: the person decides) or "deny".
func OverBudgetMode() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("GCOST_OVER_BUDGET")), "deny") {
		return "deny"
	}
	return "ask"
}

// Check returns the limits that spending `adds` more (expected cost) would break. A session limit
// is skipped when there is no session id (outside the Claude Code hook).
func Check(entries []Entry, limits []Limit, now time.Time, session string, adds float64) []Over {
	if adds <= 0 {
		return nil // adding nothing (a delete that ends a running resource) can't go over
	}
	var out []Over
	for _, l := range limits {
		if l.Window == "session" && session == "" {
			continue
		}
		s := Spend(entries, l, now, session)
		if overLimit(s.Expected+adds, l.Amount) {
			out = append(out, Over{Limit: l, Spent: s, Adds: adds})
		}
	}
	return out
}

// BurstCount counts commands in the burst window, in every state, declined and expired holds
// included: an agent that keeps asking is repeating itself too. Cancelled holds aren't counted.
func BurstCount(entries []Entry, b Burst, now time.Time) (n int, t Totals) {
	cut := now.Add(-b.Window)
	for _, e := range entries {
		if e.Time.Before(cut) || e.State == Cancelled {
			continue
		}
		n += e.N()
		if e.Counts(now) {
			t.Expected += e.Expected
			t.Worst += e.Worst
		}
	}
	t.Commands = n
	return n, t
}

// RaiseHint tells the person (not the agent) how to raise a limit.
const RaiseHint = "Only the person can approve going over or raise the limit: change GCOST_BUDGET where gcost gets its environment " +
	"(the shell profile, or \"env\" in Claude Code's user settings), e.g. GCOST_BUDGET=10/day. " +
	"An agent must not change it. Run `gcost spend` to see what was spent."

func money(v float64) string {
	switch {
	case v == 0:
		return "$0"
	case v < 0.01:
		return "$" + strconv.FormatFloat(v, 'f', 4, 64)
	}
	return "$" + strconv.FormatFloat(v, 'f', 2, 64)
}

func trimMoney(v float64) string {
	return "$" + strconv.FormatFloat(v, 'f', -1, 64)
}

func shortDur(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
