// Package estimate turns a parsed gcloud storage command into a line-item bill.
package estimate

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/pricing"
)

// Line is one row of the bill: Count × UnitPrice = Cost.
type Line struct {
	What       string  `json:"what"`
	Count      float64 `json:"count"`
	WorstCount float64 `json:"worstCount"`
	Unit       string  `json:"unit"` // operations, GiB, GiB-days
	UnitPrice  float64 `json:"unitPrice"`
	Cost       float64 `json:"cost"`
	WorstCost  float64 `json:"worstCost"`
	SKU        string  `json:"sku,omitempty"`
	SKUName    string  `json:"skuDescription,omitempty"`
	Committed  bool    `json:"committed,omitempty"` // minimum-duration storage: owed even if deleted early
	Lookup     bool    `json:"lookup,omitempty"`    // gcost's own lookups
	Rule       string  `json:"rule,omitempty"`
	Source     string  `json:"source,omitempty"`
	Note       string  `json:"note,omitempty"`
}

// Permission is an IAM permission gcost lacked, and what it would have told.
type Permission struct {
	Permission string `json:"permission"`
	Why        string `json:"why"`
}

// Confidence levels.
const (
	High   = "high"
	Medium = "medium"
	Low    = "low"
)

// Bill is gcost's answer.
type Bill struct {
	Command        string  `json:"command"`
	Kind           string  `json:"kind"` // estimated, trivial, not-estimated, not-storage
	Reason         string  `json:"reason,omitempty"`
	Currency       string  `json:"currency"`
	Confidence     string  `json:"confidence"`
	Lines          []Line  `json:"lines"`
	Now            float64 `json:"now"`            // charged as the command runs (operations, retrieval, network)
	Committed      float64 `json:"committed"`      // minimum-duration storage the command commits to
	Min            float64 `json:"min"`            // the cheapest case consistent with what gcost knows
	Expected       float64 `json:"expected"`       // Now + Committed
	Worst          float64 `json:"max"`            // the worst case gcost can see
	MonthlyStorage float64 `json:"monthlyStorage"` // what the written data costs per month while kept
	BigGap         bool    `json:"bigGap"`         // see bigGap
	// Unresolved lists inputs gcost can't see: shell variables or commands, stdin, local sources
	// that don't exist (yet). The expected total can't be known, so gcost gates on the worst case.
	Unresolved []string `json:"unresolved,omitempty"`
	// CountUnknown: the expected total leaves out a volume gcost couldn't count (objects under a
	// prefix, an object's size), and the worst case assumes the most it can be.
	CountUnknown       bool            `json:"countUnknown,omitempty"`
	Unknowns           []string        `json:"unknowns"`
	Assumptions        []string        `json:"assumptions"`
	Warnings           []string        `json:"warnings,omitempty"`
	MissingPermissions []Permission    `json:"missingPermissions,omitempty"`
	NotEstimated       []string        `json:"notEstimated,omitempty"` // parts of the command gcost didn't price
	Buckets            []*facts.Bucket `json:"buckets,omitempty"`
	Local              *facts.Local    `json:"local,omitempty"`
	PricesFetched      string          `json:"pricesFetched"`
	PricesSource       string          `json:"pricesSource"`
	// Key is what an approval or hold must also match beyond the command's words: for a query, the
	// project, location and (from a file) the query text's hash.
	Key string `json:"key,omitempty"`
	// Lasts is how long the command may run, when that's long (a build's timeout): its hold
	// lasts that much longer than GCOST_HOLD_TTL, so it counts until the command ends.
	Lasts time.Duration `json:"-"`
	// Resource: what keeps running (and billing) after the command, or what a delete ends.
	Resource *Resource `json:"resource,omitempty"`
	Running  string    `json:"running,omitempty"` // "$X/hour, about $Y/month while it runs"
	Missing  []string  `json:"missingPrices,omitempty"`

	conf string // worst confidence seen while building
}

// Estimated reports whether gcost priced the command.
func (b *Bill) Estimated() bool { return b.Kind == "estimated" }

// GateOnWorst reports when the expected total can't be trusted, so budget checks and limits use
// the worst case: confidence is low, an input is unresolved, or an uncounted volume leaves a big
// gap between expected and worst.
func (b *Bill) GateOnWorst() bool {
	return b.Confidence == Low || len(b.Unresolved) > 0 || b.CountUnknown && b.BigGap
}

// Limit is the figure --max-cost, GCOST_MAX and the budget compare: the worst case when
// GateOnWorst, else the expected total.
func (b *Bill) Limit() float64 {
	if b.GateOnWorst() {
		return b.Worst
	}
	return b.Expected
}

// UnresolvedText says what gcost can't see, for a prompt: "gcost can't see what `gs://$B/` and
// `files` (not found) are". Empty when everything was resolved.
func (b *Bill) UnresolvedText() string {
	n := len(b.Unresolved)
	switch n {
	case 0:
		return ""
	case 1:
		return "gcost can't see what " + b.Unresolved[0] + " is"
	}
	return "gcost can't see what " + strings.Join(b.Unresolved[:n-1], ", ") + " and " + b.Unresolved[n-1] + " are"
}

func (b *Bill) unresolved(s string) {
	for _, u := range b.Unresolved {
		if u == s {
			return
		}
	}
	b.Unresolved = append(b.Unresolved, s)
}

func (b *Bill) add(l Line) {
	l.Cost = l.Count * l.UnitPrice
	if l.WorstCount < l.Count {
		l.WorstCount = l.Count
	}
	if l.WorstCost == 0 {
		l.WorstCost = l.WorstCount * l.UnitPrice
	}
	b.Lines = append(b.Lines, l)
}

func (b *Bill) total() {
	b.Now, b.Committed, b.Worst = 0, 0, 0
	for _, l := range b.Lines {
		if l.Committed {
			b.Committed += l.Cost
		} else {
			b.Now += l.Cost
		}
		b.Worst += l.WorstCost
	}
	b.Expected = b.Now + b.Committed
	if b.Min == 0 || b.Min > b.Expected {
		b.Min = b.Expected
	}
}

// bigGap reports a worst case far above the expected total: more than 5 times it (and above a
// cent), or more than $1 above it while also more than 1.5 times it. A $1 gap alone isn't enough:
// $35.10 expected with a $39.34 worst case is 12% apart, not a surprise worth shouting about.
func bigGap(expected, worst float64) bool {
	return worst > 5*expected+1e-9 && worst > 0.01 || worst-expected > 1 && worst > 1.5*expected
}

// lower lowers the bill's confidence (never raises it).
func (b *Bill) lower(c string) {
	rank := map[string]int{"": 0, High: 1, Medium: 2, Low: 3}
	if rank[c] > rank[b.conf] {
		b.conf = c
	}
}

func (b *Bill) finish() {
	b.sortLines()
	b.total()
	if b.conf == "" {
		b.conf = High
	}
	b.Confidence = b.conf
	b.BigGap = bigGap(b.Expected, b.Worst)
	if b.BigGap {
		b.warn(fmt.Sprintf("BIG GAP: the worst case (%s) is far above the expected total (%s). Read the assumptions below before running this.", Money(b.Worst), Money(b.Expected)))
	}
	if len(b.Unresolved) > 0 {
		b.lower(Low)
		b.Confidence = Low
		b.Warnings = append([]string{b.UnresolvedText() + ", so the expected total is unknown: gcost counts this command at its worst case."}, b.Warnings...)
	}
	if b.Unknowns == nil {
		b.Unknowns = []string{}
	}
	if b.Assumptions == nil {
		b.Assumptions = []string{}
	}
}

func (b *Bill) unknown(s string) {
	for _, u := range b.Unknowns {
		if u == s {
			return
		}
	}
	b.Unknowns = append(b.Unknowns, s)
}

func (b *Bill) assume(s string) {
	for _, u := range b.Assumptions {
		if u == s {
			return
		}
	}
	b.Assumptions = append(b.Assumptions, s)
}

func (b *Bill) warn(s string) {
	for _, u := range b.Warnings {
		if u == s {
			return
		}
	}
	b.Warnings = append(b.Warnings, s)
}

func (b *Bill) missing(perm, why string) {
	for _, p := range b.MissingPermissions {
		if p.Permission == perm {
			return
		}
	}
	b.MissingPermissions = append(b.MissingPermissions, Permission{perm, why})
}

// Money formats a dollar amount with enough digits to see small charges.
func Money(v float64) string {
	switch {
	case v == 0:
		return "$0"
	case v < 0.01:
		return fmt.Sprintf("$%.6f", v)
	case v < 1:
		return fmt.Sprintf("$%.4f", v)
	case v < 1000:
		return fmt.Sprintf("$%.2f", v)
	}
	return "$" + commas(int64(math.Round(v)))
}

func price(v float64) string {
	if v == 0 {
		return "$0"
	}
	s := fmt.Sprintf("$%.9f", v)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

func commas(n int64) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var out []string
	for len(s) > 3 {
		out = append([]string{s[len(s)-3:]}, out...)
		s = s[:len(s)-3]
	}
	out = append([]string{s}, out...)
	r := strings.Join(out, ",")
	if neg {
		r = "-" + r
	}
	return r
}

func qty(v float64, unit string) string {
	if unit == "operations" || v >= 100 {
		return commas(int64(math.Round(v)))
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.3f", v), "0"), ".")
}

// HumanBytes shows bytes in decimal units (1 GB = 10^9 bytes) and GiB.
func HumanBytes(n int64) string {
	f := float64(n)
	switch {
	case f >= 1e12:
		return fmt.Sprintf("%.2f TB (%.1f GiB)", f/1e12, f/pricing.GiB)
	case f >= 1e9:
		return fmt.Sprintf("%.2f GB (%.2f GiB)", f/1e9, f/pricing.GiB)
	case f >= 1e6:
		return fmt.Sprintf("%.1f MB", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.1f KB", f/1e3)
	}
	return fmt.Sprintf("%d bytes", n)
}

// Text renders the bill for people.
func (b *Bill) Text() string {
	var s strings.Builder
	fmt.Fprintf(&s, "gcost: %s\n", b.Command)
	switch b.Kind {
	case "not-storage":
		fmt.Fprintf(&s, "  Not estimated: %s.\n", b.Reason)
		return s.String()
	case "trivial":
		fmt.Fprintf(&s, "  Trivial: %s. Well under $0.01.\n", b.Reason)
		return s.String()
	case "free":
		fmt.Fprintf(&s, "  Free: %s.\n", b.Reason)
		return s.String()
	case "unpriced":
		fmt.Fprintf(&s, "  Cost unknown: %s. It runs with this note, and isn't counted.\n", b.Reason)
		return s.String()
	case "not-estimated":
		page := "https://cloud.google.com/storage/pricing"
		if strings.HasPrefix(b.Command, "bq ") {
			page = "https://cloud.google.com/bigquery/pricing"
		} else if !strings.Contains(b.Command, " storage ") {
			page = "https://cloud.google.com/pricing/list"
		}
		fmt.Fprintf(&s, "  NOT ESTIMATED: %s.\n  gcost can't tell you what this costs. Check the pricing page before running it:\n  %s\n", b.Reason, page)
		for _, w := range b.Warnings {
			fmt.Fprintf(&s, "  ! %s\n", w)
		}
		return s.String()
	}
	for _, bk := range b.Buckets {
		cnt := "object count unknown"
		if bk.Objects >= 0 {
			size := "size unknown"
			if bk.Bytes >= 0 {
				size = HumanBytes(bk.Bytes)
			}
			cnt = fmt.Sprintf("%s objects, %s", commas(bk.Objects), size)
			if bk.CountsAsOf != "" {
				cnt += " as of " + bk.CountsAsOf
			}
		}
		extra := ""
		if bk.HNS {
			extra += ", hierarchical namespace"
		}
		if bk.Autoclass {
			extra += ", Autoclass"
		}
		if bk.Turbo {
			extra += ", turbo replication"
		}
		class := bk.Class
		if !bk.ClassKnown {
			class += " (assumed)"
		}
		loc := bk.Location.Name + " " + bk.Location.Type
		if !bk.LocationKnown {
			loc += " (assumed)"
		}
		fmt.Fprintf(&s, "  Bucket gs://%s: %s, %s%s, soft delete %s; %s\n    from: %s\n", bk.Name, class, loc, extra,
			softDays(bk.SoftDeleteDays), cnt, bk.Source)
	}
	if b.Local != nil {
		src := "walked on disk, free"
		if b.Local.Assumed {
			src = "as given"
		}
		fmt.Fprintf(&s, "  Local: %s files, %s (%s)\n", commas(b.Local.Files), HumanBytes(b.Local.Bytes), src)
	}
	s.WriteString("\n")
	w := 0
	for _, l := range b.Lines {
		if len(l.What) > w {
			w = len(l.What)
		}
	}
	if w > 58 {
		w = 58
	}
	for _, l := range b.Lines {
		what := l.What
		if len(what) > w {
			what = what[:w-3] + "..."
		}
		tag := ""
		if l.Committed {
			tag = "  [committed]"
		}
		if l.Lookup {
			tag = "  [gcost's lookup]"
		}
		calc := fmt.Sprintf("%s %s × %s", qty(l.Count, l.Unit), l.Unit, price(l.UnitPrice))
		if l.UnitPrice == 0 {
			calc = fmt.Sprintf("%s %s, free", qty(l.Count, l.Unit), l.Unit)
		}
		worst := ""
		if l.WorstCost > l.Cost+1e-12 {
			worst = fmt.Sprintf("  (worst %s)", Money(l.WorstCost))
		}
		fmt.Fprintf(&s, "  %-*s  %-36s = %10s%s%s\n", w, what, calc, Money(l.Cost), worst, tag)
		if l.Note != "" {
			fmt.Fprintf(&s, "  %-*s    %s\n", w, "", l.Note)
		}
	}
	s.WriteString("\n")
	if b.Running != "" {
		fmt.Fprintf(&s, "  While it runs:             %s\n", b.Running)
	}
	fmt.Fprintf(&s, "  Charged as it runs:        %s\n", Money(b.Now))
	if b.Committed > 0 {
		fmt.Fprintf(&s, "  Committed minimum storage: %s  (owed even if the data is deleted early)\n", Money(b.Committed))
	}
	if b.Min < b.Expected-1e-9 {
		fmt.Fprintf(&s, "  Lowest plausible:          %s\n", Money(b.Min))
	}
	fmt.Fprintf(&s, "  Expected total:            %s\n", Money(b.Expected))
	fmt.Fprintf(&s, "  Worst case:                %s\n", Money(b.Worst))
	if b.MonthlyStorage > 0 {
		fmt.Fprintf(&s, "  Then storage, while kept:  %s per month\n", Money(b.MonthlyStorage))
	}
	fmt.Fprintf(&s, "  Confidence:                %s\n", b.Confidence)
	if len(b.Warnings) > 0 {
		s.WriteString("\n")
		for _, x := range b.Warnings {
			fmt.Fprintf(&s, "  ! %s\n", x)
		}
	}
	if len(b.MissingPermissions) > 0 {
		s.WriteString("\n  Missing permissions (granting them makes the estimate exact):\n")
		for _, p := range b.MissingPermissions {
			fmt.Fprintf(&s, "  - %s: %s\n", p.Permission, p.Why)
		}
	}
	if len(b.NotEstimated) > 0 {
		s.WriteString("\n  Not estimated:\n")
		for _, x := range b.NotEstimated {
			fmt.Fprintf(&s, "  - %s\n", x)
		}
	}
	if len(b.Assumptions) > 0 {
		s.WriteString("\n  Assumed:\n")
		for _, x := range b.Assumptions {
			fmt.Fprintf(&s, "  - %s\n", x)
		}
	}
	if len(b.Unknowns) > 0 {
		s.WriteString("\n  Can't know:\n")
	}
	for _, x := range b.Unknowns {
		fmt.Fprintf(&s, "  - %s\n", x)
	}
	if strings.HasPrefix(b.Command, "bq ") || b.Resource != nil {
		fmt.Fprintf(&s, "\n  Prices: %s.\n", b.PricesSource)
	} else {
		fmt.Fprintf(&s, "\n  Prices: %s, fetched %s. Rules: data/ops.yaml.\n", b.PricesSource, b.PricesFetched)
	}
	return s.String()
}

func softDays(d float64) string {
	switch {
	case d < 0:
		return "unknown"
	case d == 0:
		return "off"
	}
	return fmt.Sprintf("%g days", math.Round(d*10)/10)
}

// sortLines keeps gcost's own lookups last.
func (b *Bill) sortLines() {
	sort.SliceStable(b.Lines, func(i, j int) bool { return !b.Lines[i].Lookup && b.Lines[j].Lookup })
}
