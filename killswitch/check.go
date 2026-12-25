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

// CheckConfig is the check's thresholds.
type CheckConfig struct {
	Monitoring string             // Cloud Monitoring API base URL
	Burn       float64            // trigger: estimated cost in the last hour above this (per project)
	Budget     map[string]float64 // each project's monthly budget
	Factor     float64            // trigger: projected month above budget × Factor
	Interval   time.Duration      // how often Scheduler calls /check
	RunVCPU    float64            // Cloud Run vCPUs per instance (the metrics don't say)
	RunGiB     float64            // Cloud Run memory per instance, GiB
}

// checkFromEnv reads CHECK_BURN (default 5), PROJECT_BUDGET (default 10, or "p1=10,p2=20"),
// CHECK_FACTOR (default 2), CHECK_INTERVAL (default 15m), RUN_VCPU (1), RUN_GIB (1).
func checkFromEnv(projects []string) (*CheckConfig, error) {
	c := &CheckConfig{Monitoring: "https://monitoring.googleapis.com", Burn: 2, Factor: 2, Interval: 15 * time.Minute,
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
	for k, d := range map[string]*float64{"CHECK_BURN": &c.Burn, "CHECK_FACTOR": &c.Factor, "RUN_VCPU": &c.RunVCPU, "RUN_GIB": &c.RunGiB} {
		if err := num(k, d); err != nil {
			return nil, err
		}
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

// metric is one usage metric the check reads and prices.
type metric struct {
	Type    string
	Aligner string // ALIGN_SUM for counters, ALIGN_MEAN for gauges
	GroupBy string // a label to keep apart (priced differently), or ""
	// price turns one aligned point (value over period, label value) into dollars.
	price func(c *checker, v, periodHours float64, label string) float64
}

var metrics = []metric{
	{"storage.googleapis.com/api/request_count", "ALIGN_SUM", "metric.label.method", func(c *checker, v, _ float64, method string) float64 {
		return v * c.storageOp(method)
	}},
	{"storage.googleapis.com/network/sent_bytes_count", "ALIGN_SUM", "", func(c *checker, v, _ float64, _ string) float64 {
		return v / (1 << 30) * c.egress
	}},
	{"run.googleapis.com/container/billable_instance_time", "ALIGN_SUM", "", func(c *checker, v, _ float64, _ string) float64 {
		return v * (c.cfg.RunVCPU*runVCPUSecond + c.cfg.RunGiB*runGiBSecond)
	}},
	{"run.googleapis.com/request_count", "ALIGN_SUM", "", func(_ *checker, v, _ float64, _ string) float64 {
		return v * runRequest
	}},
	{"bigquery.googleapis.com/query/scanned_bytes_billed", "ALIGN_SUM", "", func(_ *checker, v, _ float64, _ string) float64 {
		return v / (1 << 40) * bqTiB
	}},
	{"compute.googleapis.com/instance/uptime", "ALIGN_SUM", "metric.label.machine_type", func(_ *checker, v, _ float64, mt string) float64 {
		h, _ := machineHour(mt)
		return v / 3600 * h
	}},
	{"cloudsql.googleapis.com/database/cpu/reserved_cores", "ALIGN_MEAN", "", func(_ *checker, v, hours float64, _ string) float64 {
		return v * hours * sqlVCPUHour * sqlHA
	}},
	{"cloudsql.googleapis.com/database/memory/quota", "ALIGN_MEAN", "", func(_ *checker, v, hours float64, _ string) float64 {
		return v / (1 << 30) * hours * sqlGiBHour * sqlHA
	}},
}

// classB are Cloud Storage API methods billed as Class B; deletes are free; everything else is
// counted as Class A (the dearer class), so an unknown method is never under-priced.
var classB = map[string]bool{"ReadObject": true, "GetObjectMetadata": true, "GetBucketMetadata": true,
	"GetBucketIamPolicy": true, "GetObjectIamPolicy": true, "GetNotification": true, "GetObjectAcl": true, "GetBucketAcl": true,
	"TestBucketIamPermissions": true, "TestObjectIamPermissions": true, "GetDefaultObjectAcl": true}
var freeOps = map[string]bool{"DeleteObject": true, "DeleteBucket": true, "DeleteNotification": true}

type checker struct {
	h       *Handler
	cfg     *CheckConfig
	classA  float64 // per operation, dearest location type, Archive (the dearest class)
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
	c := &checker{h: h, cfg: cfg}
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

func (c *checker) storageOp(method string) float64 {
	switch {
	case freeOps[method]:
		return 0
	case classB[method]:
		return c.classB
	}
	return c.classA
}

// spend is what one project cost over a window, by metric, and whether every query succeeded.
type spend struct {
	Total    float64            `json:"total"`
	ByMetric map[string]float64 `json:"byMetric"`
	Failed   []string           `json:"failed,omitempty"`
}

func (s *spend) add(metric string, v float64) {
	if v > 0 {
		s.ByMetric[metric] += v
		s.Total += v
	}
}

// usage is one project's month so far, from one query per metric: month to date, the last hour
// (the latest hourly point, ending now), and the dearest hour.
type usage struct {
	MonthToDate spend
	LastHour    spend
	PeakHour    float64
	PeakAt      time.Time
}

// month reads every metric for a project from the start of the month to now, in hourly points.
// Monitoring bills by time series returned, not by points, so the month costs the same as the
// last hour alone: nothing needs caching between checks.
func (c *checker) month(project string, start, end time.Time) usage {
	u := usage{MonthToDate: spend{ByMetric: map[string]float64{}}, LastHour: spend{ByMetric: map[string]float64{}}}
	hourly := map[time.Time]float64{}              // all metrics, by point end time
	byMetric := map[string]map[time.Time]float64{} // per metric, by point end time
	var latest time.Time
	for _, m := range metrics {
		pts, err := c.query(project, m, start, end, time.Hour)
		if err != nil {
			u.MonthToDate.Failed = append(u.MonthToDate.Failed, m.Type+": "+err.Error())
			continue
		}
		byMetric[m.Type] = pts
		for t, v := range pts {
			u.MonthToDate.add(m.Type, v)
			hourly[t] += v
			if t.After(latest) {
				latest = t
			}
		}
	}
	u.LastHour.Failed = u.MonthToDate.Failed
	for mt, pts := range byMetric {
		u.LastHour.add(mt, pts[latest])
	}
	for t, v := range hourly {
		if v > u.PeakHour || v == u.PeakHour && t.After(u.PeakAt) {
			u.PeakHour, u.PeakAt = v, t
		}
	}
	return u
}

type tsList struct {
	TimeSeries []struct {
		Metric struct {
			Labels map[string]string `json:"labels"`
		} `json:"metric"`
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

// query reads one metric for one project, summed across resources (kept apart only by GroupBy),
// and prices each aligned point: dollars by the point's end time. One request (more only if
// Monitoring pages the answer); never a list of resources.
func (c *checker) query(project string, m metric, start, end time.Time, period time.Duration) (map[time.Time]float64, error) {
	tok, err := c.h.accessToken()
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"filter":                         {`metric.type="` + m.Type + `"`},
		"interval.startTime":             {start.UTC().Format(time.RFC3339)},
		"interval.endTime":               {end.UTC().Format(time.RFC3339)},
		"aggregation.alignmentPeriod":    {fmt.Sprintf("%ds", int(period.Seconds()))},
		"aggregation.perSeriesAligner":   {m.Aligner},
		"aggregation.crossSeriesReducer": {"REDUCE_SUM"},
	}
	if m.GroupBy != "" {
		q.Set("aggregation.groupByFields", m.GroupBy)
	}
	label := strings.TrimPrefix(m.GroupBy, "metric.label.")
	out := map[time.Time]float64{}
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
			seen[ts.Metric.Labels[label]] = true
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
				out[z] += m.price(c, v, hours, ts.Metric.Labels[label])
			}
		}
		if r.NextPageToken == "" {
			break
		}
		q.Set("pageToken", r.NextPageToken)
	}
	c.series += max(len(seen), 1) // billed: series returned, at least one a call
	return out, nil
}

// Projected is the month's projected cost: month to date plus the last hour's rate for the hours
// left in the month.
func Projected(mtd, lastHour float64, now time.Time) float64 {
	pt := pacific()
	n := now.In(pt)
	next := time.Date(n.Year(), n.Month()+1, 1, 0, 0, 0, 0, pt)
	return mtd + lastHour*next.Sub(n).Hours()
}

func pacific() *time.Location {
	if pt, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return pt
	}
	return time.UTC
}

// Check runs one scheduled check over every listed project but the guard.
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
	// One query per metric per project: the month so far in hourly points (Check's doc, month()).
	var transient bool
	projects := append([]string(nil), h.Projects...)
	sort.Strings(projects)
	for _, p := range projects {
		if p == h.Guard {
			continue
		}
		u := c.month(p, monthStart, now)
		hour, mtd := u.LastHour, u.MonthToDate
		proj := Projected(mtd.Total, hour.Total, now)
		b := h.Checks.Budget[p]
		f := map[string]any{"project": p, "mode": h.Mode, "lastHour": hour, "monthToDate": mtd, "projectedMonth": proj,
			"peakHour": u.PeakHour, "budget": b, "burnLimit": h.Checks.Burn, "ratesChecked": RatesChecked}
		if !u.PeakAt.IsZero() {
			f["peakHourEnded"] = u.PeakAt.UTC().Format(time.RFC3339)
		}
		if len(mtd.Failed) > 0 {
			h.log("WARNING", "check: Monitoring queries failed; the estimate leaves them out", map[string]any{"project": p, "failed": mtd.Failed})
		}
		var reasons []string
		if hour.Total > h.Checks.Burn {
			reasons = append(reasons, fmt.Sprintf("last hour $%.2f is over the burn limit $%.2f", hour.Total, h.Checks.Burn))
		}
		if mtd.Total > b {
			reasons = append(reasons, fmt.Sprintf("month to date $%.2f is over the budget $%.2f", mtd.Total, b))
		}
		if len(mtd.Failed) == 0 && proj > b*h.Checks.Factor {
			reasons = append(reasons, fmt.Sprintf("projected month $%.2f is over %.1f × the budget $%.2f", proj, h.Checks.Factor, b))
		}
		if len(reasons) == 0 {
			h.log("INFO", "check: within limits", f)
			continue
		}
		f["reasons"] = reasons
		why := fmt.Sprintf("$%.2f in the last hour (%s); %s", hour.Total, breakdown(hour.ByMetric), strings.Join(reasons, "; "))
		if errors.Is(h.unlink(p, ReasonUsage, why, f), errTransient) {
			transient = true
		}
	}
	h.log("INFO", "check: done", map[string]any{"monitoringQueries": c.queries, "timeSeriesReturned": c.series})
	if transient {
		return errTransient
	}
	return nil
}
