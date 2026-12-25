package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/pricing"
)

// The scheduled check (/check, called by Cloud Scheduler) estimates each listed project's spend
// from Cloud Monitoring usage metrics, which lag minutes where budget data lags hours, and unlinks
// billing on a runaway project before the budget notices. It is an extra tripwire: the budgets
// stay the backstop, since the check sees only the services in metrics below.

// CheckConfig is the check's settings.
type CheckConfig struct {
	Monitoring string             // Cloud Monitoring API base URL
	Budget     map[string]float64 // each project's monthly budget
	Total      float64            // the total budget, against the listed projects' sum
	Percents   []float64          // alert when month to date first crosses these percentages (below 100)
	MaxBuckets int                // storage buckets priced by their own class, per project (the rest: the dearest)
	Interval   time.Duration      // how often Scheduler calls /check
	RunVCPU    float64            // Cloud Run vCPUs per instance (the metrics don't say)
	RunGiB     float64            // Cloud Run memory per instance, GiB
}

// checkFromEnv reads PROJECT_BUDGET (default 10, or "p1=10,p2=20"), TOTAL_BUDGET (default 25),
// ALERT_PERCENTS (default "50"; empty for none), MAX_BUCKETS (default 25), CHECK_INTERVAL
// (default 15m), RUN_VCPU (1), RUN_GIB (1).
// maxBuckets is MaxBuckets, 25 when unset.
func (c *CheckConfig) maxBuckets() int {
	if c.MaxBuckets <= 0 {
		return 25
	}
	return c.MaxBuckets
}

func checkFromEnv(projects []string) (*CheckConfig, error) {
	c := &CheckConfig{Monitoring: "https://monitoring.googleapis.com", Total: 25, Percents: []float64{50}, Interval: 15 * time.Minute,
		RunVCPU: 1, RunGiB: 1, Budget: map[string]float64{}}
	num := func(k string, dst *float64) error {
		if v := os.Getenv(k); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f <= 0 {
				return fmt.Errorf("%s: not a positive number: %q", k, v)
			}
			*dst = f
		}
		return nil
	}
	for k, d := range map[string]*float64{"TOTAL_BUDGET": &c.Total, "RUN_VCPU": &c.RunVCPU, "RUN_GIB": &c.RunGiB} {
		if err := num(k, d); err != nil {
			return nil, err
		}
	}
	if v, ok := os.LookupEnv("ALERT_PERCENTS"); ok {
		c.Percents = nil
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(part), "%"))
			if part == "" {
				continue
			}
			f, err := strconv.ParseFloat(part, 64)
			if err != nil || f <= 0 || f >= 100 {
				return nil, fmt.Errorf("ALERT_PERCENTS: %q isn't a percentage between 0 and 100 (100%% switches off)", part)
			}
			c.Percents = append(c.Percents, f)
		}
		sort.Float64s(c.Percents)
	}
	if v := os.Getenv("MAX_BUCKETS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("MAX_BUCKETS: %q", v)
		}
		c.MaxBuckets = n
	}
	if v := os.Getenv("CHECK_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("CHECK_INTERVAL: %q", v)
		}
		c.Interval = d
	}
	def := 10.0
	for _, part := range strings.Split(os.Getenv("PROJECT_BUDGET"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, v, ok := strings.Cut(part, "=")
		if !ok {
			v = p
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("PROJECT_BUDGET: %q", part)
		}
		if ok {
			c.Budget[strings.TrimSpace(p)] = f
		} else {
			def = f
		}
	}
	for _, p := range projects {
		if _, ok := c.Budget[p]; !ok {
			c.Budget[p] = def
		}
	}
	return c, nil
}

// metric is one usage metric the check reads and prices. Every one is documented on Google's
// public metrics list (docs.cloud.google.com/monitoring/api/metrics_gcp_*): kind, unit and labels
// are noted beside it.
type metric struct {
	Type    string
	Aligner string // ALIGN_SUM for counters, ALIGN_MEAN for gauges
	GroupBy string // a label to keep apart (priced differently), or ""
	// price turns one aligned point (value over period, label value) into dollars, or reports
	// that it has no rate for it (then the point is listed as unpriced, never counted as $0).
	price func(c *checker, v, periodHours float64, label string) (float64, bool)
}

const (
	gib = 1 << 30
	tib = 1 << 40
)

var metrics = []metric{
	// DELTA INT64 By, labels response_code, method; gcs_bucket.
	{"storage.googleapis.com/network/sent_bytes_count", "ALIGN_SUM", "", func(c *checker, v, _ float64, _ string) (float64, bool) {
		return v / gib * c.egress, true
	}},
	// DELTA DOUBLE s, no labels; cloud_run_revision and others. Priced at the configured vCPU and memory.
	{"run.googleapis.com/container/billable_instance_time", "ALIGN_SUM", "", func(c *checker, v, _ float64, _ string) (float64, bool) {
		cpu, ok1 := priced("run.cpu-second", regionMargin)
		mem, ok2 := priced("run.gib-second", regionMargin)
		return v * (c.cfg.RunVCPU*cpu + c.cfg.RunGiB*mem), ok1 && ok2
	}},
	// DELTA INT64 1, labels response_code, response_code_class, route; cloud_run_revision.
	{"run.googleapis.com/request_count", "ALIGN_SUM", "", func(_ *checker, v, _ float64, _ string) (float64, bool) {
		p, ok := priced("run.request", regionMargin)
		return v * p, ok
	}},
	// DELTA INT64 By, label priority; global. Visible up to 21,720 s (6 h) after sampling.
	{"bigquery.googleapis.com/query/scanned_bytes_billed", "ALIGN_SUM", "", func(_ *checker, v, _ float64, _ string) (float64, bool) {
		p, ok := priced("bq.analysis", regionMargin)
		return v / tib * p, ok
	}},
	// DELTA DOUBLE s{uptime}, metric label instance_name only; gce_instance. The machine type is a
	// metadata system label (metadata.system_labels.machine_type), which Google documents for
	// filters; that groupByFields takes it isn't stated on a public page. If the answer lacks it,
	// the hours are unpriced (a warning), never $0. GKE and Dataproc nodes are VMs: counted here
	// only.
	{"compute.googleapis.com/instance/uptime", "ALIGN_SUM", "metadata.system_labels.machine_type", func(_ *checker, v, _ float64, mt string) (float64, bool) {
		h, ok := machineHour(mt)
		return v / 3600 * h, ok
	}},
	// GAUGE INT64 By, labels device_name, storage_type; gce_instance. Disks attached to VMs
	// (GKE nodes' too); detached disks aren't seen.
	{"compute.googleapis.com/instance/disk/provisioning/size", "ALIGN_MEAN", "metric.label.storage_type", func(_ *checker, v, hours float64, st string) (float64, bool) {
		p, ok := priced("gce."+st, regionMargin)
		return v / gib * hours * p, ok
	}},
	// GAUGE DOUBLE 1, no labels; cloudsql_database. Priced as highly available, × the region margin.
	{"cloudsql.googleapis.com/database/cpu/reserved_cores", "ALIGN_MEAN", "", func(_ *checker, v, hours float64, _ string) (float64, bool) {
		p, ok := priced("sql.enterprise.core.ha", regionMargin)
		return v * hours * p, ok
	}},
	// GAUGE INT64 By, no labels; cloudsql_database.
	{"cloudsql.googleapis.com/database/memory/quota", "ALIGN_MEAN", "", func(_ *checker, v, hours float64, _ string) (float64, bool) {
		p, ok := priced("sql.enterprise.ram.ha", regionMargin)
		return v / gib * hours * p, ok
	}},
	// GAUGE INT64 By, no labels; cloudsql_database. Priced as SSD, highly available.
	{"cloudsql.googleapis.com/database/disk/quota", "ALIGN_MEAN", "", func(_ *checker, v, hours float64, _ string) (float64, bool) {
		p, ok := priced("sql.ssd.ha", regionMargin)
		return v / gib * hours * p, ok
	}},
}

type checker struct {
	h       *Handler
	cfg     *CheckConfig
	p       *pricing.Prices
	methods map[string][]string // Monitoring's storage method names by class: A, B, free
	classA  float64             // per operation, dearest location type, Archive (the dearest class)
	classB  float64
	egress  float64 // per GiB to the internet, worldwide
	queries int     // Monitoring requests this check
	series  int     // time series returned (what Monitoring's read API is billed by)
}

func newChecker(h *Handler, cfg *CheckConfig) (*checker, error) {
	f, err := catalog.Parse(data.Prices)
	if err != nil {
		return nil, err
	}
	p := pricing.New(f)
	methods, err := methodClasses()
	if err != nil {
		return nil, err
	}
	c := &checker{h: h, cfg: cfg, p: p, methods: methods}
	for _, lt := range []string{"region", "dual-region", "multi-region"} {
		loc := pricing.Location{Name: "us", Type: lt}
		for _, class := range []string{"STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE"} {
			if r, err := p.Op(loc, class, "A", false, false); err == nil {
				c.classA = math.Max(c.classA, r.Price)
			}
			if r, err := p.Op(loc, class, "B", false, false); err == nil {
				c.classB = math.Max(c.classB, r.Price)
			}
		}
	}
	if r, err := p.InternetEgress("worldwide"); err == nil {
		c.egress = r.Price
	}
	if c.classA == 0 || c.classB == 0 || c.egress == 0 {
		return nil, fmt.Errorf("gcost's price file lacks Cloud Storage operation or egress prices")
	}
	return c, nil
}

// spend is what one project cost over a window, by metric, and whether every query succeeded.
type spend struct {
	Total    float64            `json:"total"`
	ByMetric map[string]float64 `json:"byMetric"`
	Failed   []string           `json:"failed,omitempty"`
	Buckets  []bucketCost       `json:"buckets,omitempty"` // storage requests by bucket, dearest first
	// Unpriced: usage the check has no rate for, by metric and label, in the metric's own unit
	// summed over the month. Not counted, never $0, never a reason to switch off: a warning.
	Unpriced map[string]float64 `json:"unpriced,omitempty"`
}

func (s *spend) add(metric string, v float64) {
	if v > 0 {
		s.ByMetric[metric] += v
		s.Total += v
	}
}

// month reads every metric for a project from the start of the month to now, in hourly points,
// and sums them: the month-to-date estimate. One query per metric (storage requests: four, see
// storage.go). Monitoring bills by time series
// returned, not by points, so the month costs the same as an hour: nothing is cached or stored.
func (c *checker) month(project string, start, end time.Time) spend {
	s := spend{ByMetric: map[string]float64{}}
	c.storageRequests(project, start, end, &s)
	for _, m := range metrics {
		pts, err := c.query(project, m, start, end, time.Hour)
		if err != nil {
			s.Failed = append(s.Failed, m.Type+": "+err.Error())
			continue
		}
		for _, v := range pts.dollars {
			s.add(m.Type, v)
		}
		for k, v := range pts.unpriced {
			if s.Unpriced == nil {
				s.Unpriced = map[string]float64{}
			}
			s.Unpriced[k] += v
		}
	}
	return s
}

type tsList struct {
	TimeSeries []struct {
		Metric struct {
			Labels map[string]string `json:"labels"`
		} `json:"metric"`
		Resource struct {
			Labels map[string]string `json:"labels"`
		} `json:"resource"`
		Metadata struct {
			SystemLabels map[string]any `json:"systemLabels"`
		} `json:"metadata"`
		Points []struct {
			Interval struct {
				Start string `json:"startTime"`
				End   string `json:"endTime"`
			} `json:"interval"`
			Value struct {
				Int64  string   `json:"int64Value"`
				Double *float64 `json:"doubleValue"`
			} `json:"value"`
		} `json:"points"`
	} `json:"timeSeries"`
	NextPageToken string `json:"nextPageToken"`
}

// maxPages bounds the pages one query may read. A page holds up to 100,000 points; a month is at
// most 744 hourly points a series, so one page is the norm.
const maxPages = 10

type rawPoint struct {
	End   time.Time
	Hours float64
	Value float64
}

type rawSeries struct {
	Labels map[string]string // metric and resource labels, by short name
	Points []rawPoint
}

// raw runs one timeSeries.list: filter, aligned in periods, summed across series but kept apart
// by groupBy. One request (more only if Monitoring pages the answer); never a list of resources.
func (c *checker) raw(project, filter, aligner string, groupBy []string, start, end time.Time, period time.Duration) ([]rawSeries, error) {
	tok, err := c.h.accessToken()
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"filter":                         {filter},
		"interval.startTime":             {start.UTC().Format(time.RFC3339)},
		"interval.endTime":               {end.UTC().Format(time.RFC3339)},
		"aggregation.alignmentPeriod":    {fmt.Sprintf("%ds", int(period.Seconds()))},
		"aggregation.perSeriesAligner":   {aligner},
		"aggregation.crossSeriesReducer": {"REDUCE_SUM"},
	}
	for _, g := range groupBy {
		q.Add("aggregation.groupByFields", g)
	}
	var out []rawSeries
	seen := map[string]bool{} // distinct series, as Monitoring bills them
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, fmt.Errorf("more than %d pages", maxPages)
		}
		req, _ := http.NewRequest("GET", c.cfg.Monitoring+"/v3/projects/"+url.PathEscape(project)+"/timeSeries?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		c.queries++
		resp, err := c.h.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstLine(b))
		}
		var r tsList
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		for _, ts := range r.TimeSeries {
			rs := rawSeries{Labels: map[string]string{}}
			for k, v := range ts.Resource.Labels {
				rs.Labels[k] = v
			}
			for k, v := range ts.Metric.Labels {
				rs.Labels[k] = v
			}
			for k, v := range ts.Metadata.SystemLabels {
				if s, ok := v.(string); ok {
					rs.Labels[k] = s
				}
			}
			key, _ := json.Marshal(rs.Labels)
			seen[string(key)] = true
			for _, p := range ts.Points {
				v := 0.0
				if p.Value.Double != nil {
					v = *p.Value.Double
				} else {
					v, _ = strconv.ParseFloat(p.Value.Int64, 64)
				}
				z, err := time.Parse(time.RFC3339, p.Interval.End)
				if err != nil {
					continue
				}
				hours := period.Hours()
				if a, err := time.Parse(time.RFC3339, p.Interval.Start); err == nil && z.After(a) {
					hours = z.Sub(a).Hours()
				}
				rs.Points = append(rs.Points, rawPoint{End: z, Hours: hours, Value: v})
			}
			out = append(out, rs)
		}
		if r.NextPageToken == "" {
			break
		}
		q.Set("pageToken", r.NextPageToken)
	}
	c.series += max(len(seen), 1) // billed: series returned, at least one a call
	return out, nil
}

// priced is one metric's month: dollars by point end time, and unpriced quantities by label.
type pricedPoints struct {
	dollars  map[time.Time]float64
	unpriced map[string]float64
}

// query reads one metric for one project and prices each aligned point.
func (c *checker) query(project string, m metric, start, end time.Time, period time.Duration) (pricedPoints, error) {
	var groupBy []string
	if m.GroupBy != "" {
		groupBy = []string{m.GroupBy}
	}
	out := pricedPoints{dollars: map[time.Time]float64{}, unpriced: map[string]float64{}}
	series, err := c.raw(project, `metric.type = "`+m.Type+`"`, m.Aligner, groupBy, start, end, period)
	if err != nil {
		return out, err
	}
	label := m.GroupBy[strings.LastIndex(m.GroupBy, ".")+1:]
	for _, ts := range series {
		for _, p := range ts.Points {
			d, ok := m.price(c, p.Value, p.Hours, ts.Labels[label])
			if !ok {
				if p.Value != 0 {
					out.unpriced[m.Type+" "+orNone(ts.Labels[label])] += p.Value
				}
				continue
			}
			out.dollars[p.End] += d
		}
	}
	return out, nil
}

func orNone(s string) string {
	if s == "" {
		return "(no label)"
	}
	return s
}

func pacific() *time.Location {
	if pt, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return pt
	}
	return time.UTC
}

// Check runs one scheduled check: each listed project's month-to-date estimate (and their sum,
// against the total budget). The first time an estimate crosses one of Percents, it alerts; at
// 100% it switches billing off (armed) or alerts that it would (dry-run).
func (h *Handler) Check() error {
	if h.Checks == nil {
		h.log("WARNING", "check: not configured", nil)
		return nil
	}
	c, err := newChecker(h, h.Checks)
	if err != nil {
		h.log("WARNING", "check: "+err.Error(), nil)
		return nil
	}
	now := h.Now()
	pt := pacific()
	n := now.In(pt)
	monthStart := time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, pt)
	var transient bool
	var targets []string // the listed projects, never the guard
	for _, p := range h.Projects {
		if p != h.Guard {
			targets = append(targets, p)
		}
	}
	sort.Strings(targets)
	total := spend{ByMetric: map[string]float64{}} // by project, for the total's message
	for _, p := range targets {
		mtd := c.month(p, monthStart, now)
		total.add(p, mtd.Total)
		total.Failed = append(total.Failed, mtd.Failed...)
		total.Buckets = append(total.Buckets, mtd.Buckets...)
		if len(mtd.Failed) > 0 {
			h.log("WARNING", "check: Monitoring queries failed; the estimate leaves them out", map[string]any{"project": p, "failed": mtd.Failed})
		}
		if len(mtd.Unpriced) > 0 {
			h.log("WARNING", "check: usage with no rate in gcost's table; not counted, and never a reason to switch off (the budgets still see it)", map[string]any{"project": p, "unpriced": mtd.Unpriced})
		}
		b := h.Checks.Budget[p]
		f := map[string]any{"project": p, "mode": h.Mode, "monthToDate": mtd, "budget": b, "ratesChecked": RatesChecked}
		// Messages start with three constant words: Error Reporting groups by the first three
		// tokens and the function name, so the changing percentage must come later.
		desc := fmt.Sprintf("budget alert for %s: %.0f%% of its $%.2f budget ($%.2f this month: %s)", p, mtd.Total/b*100, b, mtd.Total, details(mtd))
		if h.overBudget(p, mtd.Total, b, desc, ReasonUsage, []string{p}, f) {
			transient = true
		}
	}
	if h.Checks.Total > 0 && len(targets) > 0 {
		b := h.Checks.Total
		f := map[string]any{"project": "total", "mode": h.Mode, "monthToDate": total, "budget": b, "ratesChecked": RatesChecked}
		sort.SliceStable(total.Buckets, func(i, j int) bool { return total.Buckets[i].Cost > total.Buckets[j].Cost })
		desc := fmt.Sprintf("budget alert for the total: %.0f%% of the $%.2f total budget ($%.2f this month: %s%s)", total.Total/b*100, b, total.Total, projectList(total.ByMetric), bucketTail(total.Buckets))
		if h.overBudget("total", total.Total, b, desc, ReasonUsageTotal, targets, f) {
			transient = true
		}
	}
	h.log("INFO", "check: done", map[string]any{"monitoringQueries": c.queries, "timeSeriesReturned": c.series})
	if transient {
		return errTransient
	}
	return nil
}

// overBudget compares one month-to-date estimate with its budget: alerts at each percentage it
// has crossed (once a month: see alert), and at 100% switches off every project in off. It
// reports whether an unlink failed transiently.
func (h *Handler) overBudget(name string, mtd, budget float64, desc, reason string, off []string, f map[string]any) bool {
	pct := mtd / budget * 100
	f["percent"] = math.Round(pct*10) / 10
	if pct < 100 {
		for _, t := range h.Checks.Percents {
			if pct >= t {
				h.alert(name, fmt.Sprintf("at-%gpct", t), desc, f)
			}
		}
		h.log("INFO", "check: under budget", f)
		return false
	}
	transient := false
	for _, p := range off {
		pf := map[string]any{}
		for k, v := range f {
			pf[k] = v
		}
		pf["target"] = p
		if errors.Is(h.unlink(p, reason, desc, pf), errTransient) {
			transient = true
		}
	}
	return transient
}

// details is the breakdown by service, then the dearest buckets.
func details(s spend) string {
	return breakdown(s.ByMetric) + bucketTail(s.Buckets)
}

func bucketTail(bs []bucketCost) string {
	if len(bs) == 0 {
		return ""
	}
	return "; " + topBuckets(bs, 3)
}

// projectList is "p1 $10.20, p2 $3.00", dearest first.
func projectList(by map[string]float64) string {
	type kv struct {
		k string
		v float64
	}
	var xs []kv
	for k, v := range by {
		xs = append(xs, kv{k, v})
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].v > xs[j].v || xs[i].v == xs[j].v && xs[i].k < xs[j].k })
	var parts []string
	for _, x := range xs {
		parts = append(parts, fmt.Sprintf("%s $%.2f", x.k, x.v))
	}
	return strings.Join(parts, ", ")
}
