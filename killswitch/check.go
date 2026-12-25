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
	"sync"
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
}

// checkFromEnv reads PROJECT_BUDGET (default 10, or "p1=10,p2=20"), TOTAL_BUDGET (default 25),
// ALERT_PERCENTS (default "50"; empty for none), MAX_BUCKETS (default 25), CHECK_INTERVAL
// (default 15m).
// maxBuckets is MaxBuckets, 25 when unset.
func (c *CheckConfig) maxBuckets() int {
	if c.MaxBuckets <= 0 {
		return 25
	}
	return c.MaxBuckets
}

func checkFromEnv(projects []string) (*CheckConfig, error) {
	c := &CheckConfig{Monitoring: "https://monitoring.googleapis.com", Total: 25, Percents: []float64{50}, Interval: 15 * time.Minute,
		Budget: map[string]float64{}}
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
	if err := num("TOTAL_BUDGET", &c.Total); err != nil {
		return nil, err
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

// metric is one usage metric the check reads and prices. Each one's kind, unit and labels are as
// its descriptor gives them (projects.metricDescriptors.get, read 2026-12-25), noted beside it.
type metric struct {
	Type    string
	Filter  string // more filter clauses, or ""
	Aligner string // ALIGN_SUM for counters, ALIGN_MEAN for gauges
	GroupBy []string
	Daily   bool // daily points (gauges measured daily or slower); else hourly
	// price turns one aligned point (its value, the hours it covers, its labels by short name)
	// into a line, or reports that it has no rate for it (then the point is listed as unpriced,
	// never counted as $0).
	price func(v, hours float64, l map[string]string) (line, bool)
}

// line is one priced quantity: Qty units at Price each. Pool names the billing account's free
// first tier it draws on (deducted once, across the listed projects, by usage), with Free the
// pool's size in Qty's unit.
type line struct {
	Metric string
	Qty    float64
	Price  float64
	Pool   string
	Free   float64
	// Rider: a fallback price (after a failed query) that takes the pool's free share but adds no
	// use to it, so a failure never lowers another line's free share.
	Rider bool
}

// span is a range of dollars the check can't narrow: logged apart from the estimate. Switch spans
// count at their High end for alerts and switching off; the others are only logged.
type span struct {
	Qty    float64 `json:"qty"` // GiB, or requests
	Low    float64 `json:"low"`
	High   float64 `json:"high"`
	Switch bool    `json:"countsForSwitch"`
	Why    string  `json:"why"`
}

const (
	gib = 1 << 30
	tib = 1 << 40
	// hoursPerMonth: Google prices storage by the GiB-hour, at the monthly price / 730
	// (cloud.google.com/storage/pricing: "$0.000027397 / 1 gibibyte hour" for $0.02 a GiB-month).
	hoursPerMonth = 730
)

func short(label string) string { return label[strings.LastIndex(label, ".")+1:] }

var metrics = []metric{
	// DELTA DOUBLE s{CPU}, no labels; cloud_run_revision, cloud_run_job, ... The vCPU-seconds
	// allocated, which is what Cloud Run bills (request-based: while starting, shutting down or
	// serving; instance-based: the instance's life). Priced at request-based rates, the higher.
	{Type: "run.googleapis.com/container/cpu/allocation_time", Aligner: "ALIGN_SUM", GroupBy: []string{"resource.label.location"},
		price: func(v, _ float64, l map[string]string) (line, bool) {
			p, ok := regional("run.cpu-second", l["location"])
			return line{Qty: v, Price: p}, ok
		}},
	// DELTA DOUBLE GiBy.s, no labels.
	{Type: "run.googleapis.com/container/memory/allocation_time", Aligner: "ALIGN_SUM", GroupBy: []string{"resource.label.location"},
		price: func(v, _ float64, l map[string]string) (line, bool) {
			p, ok := regional("run.gib-second", l["location"])
			return line{Qty: v, Price: p}, ok
		}},
	// DELTA INT64 1, labels response_code, response_code_class, route; cloud_run_revision.
	{Type: "run.googleapis.com/request_count", Aligner: "ALIGN_SUM", GroupBy: []string{"resource.label.location"},
		price: func(v, _ float64, l map[string]string) (line, bool) {
			p, ok := regional("run.request", l["location"])
			return line{Qty: v, Price: p}, ok
		}},
	// DELTA INT64 By, label priority; global (no location: US rate × margin). Visible up to 6 h late.
	{Type: "bigquery.googleapis.com/query/scanned_bytes_billed", Aligner: "ALIGN_SUM",
		price: func(v, _ float64, _ map[string]string) (line, bool) {
			p, ok := regional("bq.analysis", "")
			return line{Qty: v / tib, Price: p, Pool: "bq.analysis", Free: freeOf("bq.analysis", "us")}, ok
		}},
	// GAUGE INT64 By, label table; bigquery_dataset (no location). Logical bytes, priced as active
	// logical storage (long-term is cheaper; physical billing differs).
	{Type: "bigquery.googleapis.com/storage/stored_bytes", Aligner: "ALIGN_MEAN", Daily: true,
		price: func(v, hours float64, _ map[string]string) (line, bool) {
			p, ok := regional("bq.storage.active-logical", "")
			return line{Qty: v / gib * hours, Price: p, Pool: "bq.storage", Free: freeOf("bq.storage.active-logical", "us")}, ok
		}},
	// DELTA DOUBLE s{uptime}, metric label instance_name only; gce_instance. The machine type is a
	// metadata system label; the TimeSeries reference says metadata labels named in the
	// reduction are returned. GKE and Dataproc nodes are VMs: counted here only.
	{Type: "compute.googleapis.com/instance/uptime", Aligner: "ALIGN_SUM", GroupBy: []string{"metadata.system_labels.machine_type", "resource.label.zone"},
		price: func(v, _ float64, l map[string]string) (line, bool) {
			h, ok := machineHour(l["machine_type"], regionOf(l["zone"]))
			return line{Qty: v / 3600, Price: h}, ok
		}},
	// GAUGE INT64 By, labels device_name, storage_type; gce_instance. Disks attached to VMs
	// (GKE nodes' too); detached disks aren't seen.
	{Type: "compute.googleapis.com/instance/disk/provisioning/size", Aligner: "ALIGN_MEAN", GroupBy: []string{"metric.label.storage_type", "resource.label.zone"},
		price: func(v, hours float64, l map[string]string) (line, bool) {
			p, ok := regional("gce."+l["storage_type"], regionOf(l["zone"]))
			return line{Qty: v / gib * hours, Price: p}, ok
		}},
	// GAUGE DOUBLE 1, no labels; cloudsql_database (labels database_id, region). Edition,
	// availability and disk type aren't in the metrics: priced as Enterprise, highly available, SSD.
	{Type: "cloudsql.googleapis.com/database/cpu/reserved_cores", Aligner: "ALIGN_MEAN", GroupBy: []string{"resource.label.region"},
		price: func(v, hours float64, l map[string]string) (line, bool) {
			p, ok := regional("sql.enterprise.core.ha", l["region"])
			return line{Qty: v * hours, Price: p}, ok
		}},
	// GAUGE INT64 By, no labels; cloudsql_database.
	{Type: "cloudsql.googleapis.com/database/memory/quota", Aligner: "ALIGN_MEAN", GroupBy: []string{"resource.label.region"},
		price: func(v, hours float64, l map[string]string) (line, bool) {
			p, ok := regional("sql.enterprise.ram.ha", l["region"])
			return line{Qty: v / gib * hours, Price: p}, ok
		}},
	// GAUGE INT64 By, no labels; cloudsql_database.
	{Type: "cloudsql.googleapis.com/database/disk/quota", Aligner: "ALIGN_MEAN", GroupBy: []string{"resource.label.region"},
		price: func(v, hours float64, l map[string]string) (line, bool) {
			p, ok := regional("sql.ssd.ha", l["region"])
			return line{Qty: v / gib * hours, Price: p}, ok
		}},
	// DELTA INT64 1, labels protocol, response_code, ...; consumed_api (label service). Calls to
	// Google APIs the project made, less the ones known to cost nothing per call or priced above:
	// anything left (Maps, AI, translation ...) is unpriced, reported, never $0.
	{Type: "serviceruntime.googleapis.com/api/request_count", Filter: `resource.type = "consumed_api" AND ` + noLabel("resource.labels.service", freeAPIs),
		Aligner: "ALIGN_SUM", GroupBy: []string{"resource.label.service"},
		price: func(float64, float64, map[string]string) (line, bool) { return line{}, false }},
}

// freeAPIs cost nothing per call, or are priced by the metrics above (storage, BigQuery, Cloud Run,
// Compute, Cloud SQL). Control-plane APIs: their calls aren't billed.
var freeAPIs = strings.Fields(`storage.googleapis.com bigquery.googleapis.com run.googleapis.com compute.googleapis.com
	sqladmin.googleapis.com container.googleapis.com logging.googleapis.com monitoring.googleapis.com
	iam.googleapis.com iamcredentials.googleapis.com sts.googleapis.com serviceusage.googleapis.com
	servicemanagement.googleapis.com cloudresourcemanager.googleapis.com cloudbilling.googleapis.com
	billingbudgets.googleapis.com clouderrorreporting.googleapis.com cloudscheduler.googleapis.com
	artifactregistry.googleapis.com cloudbuild.googleapis.com oslogin.googleapis.com`)

// noLabel is "L != a AND L != b ...": timeSeries.list filters have no NOT or one_of for labels.
func noLabel(label string, values []string) string {
	q := make([]string, len(values))
	for i, v := range values {
		q[i] = fmt.Sprintf("%s != %q", label, v)
	}
	return strings.Join(q, " AND ")
}

// readProjects is how many projects a check reads at once: Monitoring limits queries per minute
// (HTTP 429), and a check is about 18 queries a project.
const readProjects = 3

type checker struct {
	h       *Handler
	cfg     *CheckConfig
	p       *pricing.Prices
	methods map[string][]string // Monitoring's storage method names by class: A, B, free
	egress  pricing.Rate        // to the internet, worldwide, per GiB
	mu      sync.Mutex
	queries int // Monitoring requests this check
	series  int // time series returned (what Monitoring's read API is billed by)
	// retryWait is how long to wait before retrying a query Monitoring refused with HTTP 429
	// (once); then it fails, and a failed query leaves its usage out.
	retryWait time.Duration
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
	c := &checker{h: h, cfg: cfg, p: p, methods: methods, retryWait: 3 * time.Second}
	if c.egress, err = p.InternetEgress("worldwide"); err != nil || c.egress.Price == 0 {
		return nil, fmt.Errorf("gcost's price file lacks Cloud Storage egress prices")
	}
	if c.dearest(pricing.ParseLocation("us", ""), "A") == 0 {
		return nil, fmt.Errorf("gcost's price file lacks Cloud Storage operation prices")
	}
	return c, nil
}

// spend is one project's month to date: priced lines, totals before and after the free tiers,
// and whatever the check couldn't price or narrow.
type spend struct {
	Total      float64            `json:"total"`      // after the free tiers: the estimate
	BeforeFree float64            `json:"beforeFree"` // before them
	ByMetric   map[string]float64 `json:"byMetric"`   // after them
	Failed     []string           `json:"failed,omitempty"`
	Buckets    []bucketCost       `json:"buckets,omitempty"` // storage requests by bucket, dearest first (before free tiers)
	// Unpriced: usage the check has no rate for, by metric and label, in the metric's own unit
	// summed over the month. Not counted, never $0, never a reason to switch off: a warning.
	Unpriced map[string]float64 `json:"unpriced,omitempty"`
	// Uncertain: usage whose price the metrics can't settle, with its range. Not in Total;
	// switching off counts its High end.
	Uncertain map[string]span `json:"uncertain,omitempty"`
	lines     []line
}

// add records a priced line (zero quantities are dropped).
func (s *spend) add(l line) {
	if l.Qty > 0 && l.Price > 0 {
		s.lines = append(s.lines, l)
	}
}

func (s *spend) unpriced(key string, v float64) {
	if v == 0 {
		return
	}
	if s.Unpriced == nil {
		s.Unpriced = map[string]float64{}
	}
	s.Unpriced[key] += v
}

func (s *spend) uncertain(key string, x span) {
	if x.Qty <= 0 || x.High <= 0 {
		return
	}
	if s.Uncertain == nil {
		s.Uncertain = map[string]span{}
	}
	s.Uncertain[key] = x
}

// High is the estimate plus the high end of the uncertain spans that count: what the alerts and
// switching off compare.
func (s *spend) High() float64 {
	h := s.Total
	for _, x := range s.Uncertain {
		if x.Switch {
			h += x.High
		}
	}
	return h
}

// settle totals the lines, deducting each free tier once across all the spends, shared by usage:
// Google's always-free amounts are per billing account
// (docs.cloud.google.com/free/docs/free-cloud-features, read 2026-12-25).
func settle(spends ...*spend) {
	use, free := map[string]float64{}, map[string]float64{}
	for _, s := range spends {
		for _, l := range s.lines {
			if l.Pool != "" {
				if !l.Rider {
					use[l.Pool] += l.Qty
				}
				free[l.Pool] = l.Free
			}
		}
	}
	for _, s := range spends {
		s.ByMetric, s.Total, s.BeforeFree = map[string]float64{}, 0, 0
		for _, l := range s.lines {
			d := l.Qty * l.Price
			s.BeforeFree += d
			if l.Pool != "" {
				f := 0.0 // a rider in a pool no one else uses: free
				if use[l.Pool] > 0 {
					f = math.Max(0, 1-free[l.Pool]/use[l.Pool])
				}
				d *= f
			}
			if d > 0 {
				s.ByMetric[l.Metric] += d
				s.Total += d
			}
		}
	}
}

// month reads every metric for a project from the start of the month to now and prices it: the
// month-to-date estimate, before free tiers are shared out (settle). Monitoring bills by time
// series returned, not by points, so the month costs the same as an hour: nothing is cached or
// stored.
func (c *checker) month(project string, start, end time.Time) spend {
	s := spend{ByMetric: map[string]float64{}}
	c.storage(project, start, end, &s)
	c.egressBytes(project, start, end, &s)
	for _, m := range metrics {
		if err := c.query(project, m, start, end, &s); err != nil {
			s.Failed = append(s.Failed, m.Type+": "+err.Error())
		}
	}
	settle(&s)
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
	retried := false
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, fmt.Errorf("more than %d pages", maxPages)
		}
		req, _ := http.NewRequest("GET", c.cfg.Monitoring+"/v3/projects/"+url.PathEscape(project)+"/timeSeries?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		c.mu.Lock()
		c.queries++
		c.mu.Unlock()
		resp, err := c.h.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && !retried {
			retried = true
			time.Sleep(c.retryWait)
			page--
			continue
		}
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
				a := z.Add(-period)
				if a2, err := time.Parse(time.RFC3339, p.Interval.Start); err == nil && z.After(a2) {
					a = a2
				}
				if a.Before(start) { // the first window may reach back before the month
					a = start
				}
				hours := math.Max(z.Sub(a).Hours(), 0)
				rs.Points = append(rs.Points, rawPoint{End: z, Hours: hours, Value: v})
			}
			out = append(out, rs)
		}
		if r.NextPageToken == "" {
			break
		}
		q.Set("pageToken", r.NextPageToken)
	}
	c.mu.Lock()
	c.series += max(len(seen), 1) // billed: series returned, at least one a call
	c.mu.Unlock()
	return out, nil
}

// query reads one metric for one project and prices each aligned point into s.
func (c *checker) query(project string, m metric, start, end time.Time, s *spend) error {
	filter := `metric.type = "` + m.Type + `"`
	if m.Filter != "" {
		filter += " AND " + m.Filter
	}
	period := time.Hour
	if m.Daily {
		period = 24 * time.Hour
	}
	series, err := c.raw(project, filter, m.Aligner, m.GroupBy, start, end, period)
	if err != nil {
		return err
	}
	for _, ts := range series {
		var names []string
		for _, g := range m.GroupBy {
			names = append(names, orNone(ts.Labels[short(g)]))
		}
		for _, p := range ts.Points {
			l, ok := m.price(p.Value, p.Hours, ts.Labels)
			if !ok {
				s.unpriced(strings.Join(append([]string{m.Type}, names...), " "), p.Value)
				continue
			}
			l.Metric = m.Type
			s.add(l)
		}
	}
	return nil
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
	// The projects' months, readProjects at a time (each is a few sequential queries), then the
	// free tiers shared out across them, then each against its budget.
	spends := make([]*spend, len(targets))
	var wg sync.WaitGroup
	slots := make(chan struct{}, readProjects)
	for i, p := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			s := c.month(p, monthStart, now)
			spends[i] = &s
		}()
	}
	wg.Wait()
	settle(spends...)
	total := spend{ByMetric: map[string]float64{}} // by project, for the total's message
	totalHigh := 0.0
	for i, p := range targets {
		mtd := spends[i]
		total.ByMetric[p] = mtd.Total
		total.Total += mtd.Total
		total.BeforeFree += mtd.BeforeFree
		totalHigh += mtd.High()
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
		if r, ok := h.budgetReported(p); ok {
			f["budgetReported"] = r
		}
		// Messages start with three constant words: Error Reporting groups by the first three
		// tokens and the function name, so the changing percentage must come later.
		desc := fmt.Sprintf("budget alert for %s: %.0f%% of its $%.2f budget ($%.2f this month%s: %s)", p, mtd.High()/b*100, b, mtd.Total, uncertainTail(mtd), details(*mtd))
		if h.overBudget(p, mtd.High(), b, desc, ReasonUsage, []string{p}, f) {
			transient = true
		}
	}
	if h.Checks.Total > 0 && len(targets) > 0 {
		b := h.Checks.Total
		f := map[string]any{"project": "total", "mode": h.Mode, "monthToDate": total, "budget": b, "ratesChecked": RatesChecked}
		if r, ok := h.budgetReported("total"); ok {
			f["budgetReported"] = r
		}
		sort.SliceStable(total.Buckets, func(i, j int) bool { return total.Buckets[i].Cost > total.Buckets[j].Cost })
		desc := fmt.Sprintf("budget alert for the total: %.0f%% of the $%.2f total budget ($%.2f this month: %s%s)", totalHigh/b*100, b, total.Total, projectList(total.ByMetric), bucketTail(total.Buckets))
		if h.overBudget("total", totalHigh, b, desc, ReasonUsageTotal, targets, f) {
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

// uncertainTail is ", plus up to $X uncertain (counted)" and ", and up to $Y not counted" when
// part of the usage can't be priced exactly.
func uncertainTail(s *spend) string {
	out := ""
	if d := s.High() - s.Total; d >= 0.005 {
		out += fmt.Sprintf(", plus up to $%.2f uncertain", d)
	}
	other := 0.0
	for _, x := range s.Uncertain {
		if !x.Switch {
			other += x.High
		}
	}
	if other >= 0.005 {
		out += fmt.Sprintf(", and up to $%.2f of Cloud Run egress not counted", other)
	}
	return out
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
