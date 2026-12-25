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
	Interval   time.Duration      // how often Scheduler calls /check (month-to-date is read once an hour)
	RunVCPU    float64            // Cloud Run vCPUs per instance (the metrics don't say)
	RunGiB     float64            // Cloud Run memory per instance, GiB
}

// checkFromEnv reads CHECK_BURN (default 5), PROJECT_BUDGET (default 10, or "p1=10,p2=20"),
// CHECK_FACTOR (default 2), CHECK_INTERVAL (default 15m), RUN_VCPU (1), RUN_GIB (1).
func checkFromEnv(projects []string) (*CheckConfig, error) {
	c := &CheckConfig{Monitoring: "https://monitoring.googleapis.com", Burn: 5, Factor: 2, Interval: 15 * time.Minute,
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

// window queries every metric for a project between start and end, aligned in periods.
func (c *checker) window(project string, start, end time.Time, period time.Duration) spend {
	s := spend{ByMetric: map[string]float64{}}
	for _, m := range metrics {
		v, err := c.query(project, m, start, end, period)
		if err != nil {
			s.Failed = append(s.Failed, m.Type+": "+err.Error())
			continue
		}
		if v > 0 {
			s.ByMetric[m.Type] = v
			s.Total += v
		}
	}
	return s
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

// query reads one metric for one project, summed across resources (kept apart only by GroupBy),
// and prices it. One request; never a list of resources.
func (c *checker) query(project string, m metric, start, end time.Time, period time.Duration) (float64, error) {
	tok, err := c.h.accessToken()
	if err != nil {
		return 0, err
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
	req, _ := http.NewRequest("GET", c.cfg.Monitoring+"/v3/projects/"+url.PathEscape(project)+"/timeSeries?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	c.queries++
	resp, err := c.h.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstLine(b))
	}
	var r tsList
	if err := json.Unmarshal(b, &r); err != nil {
		return 0, err
	}
	c.series += max(len(r.TimeSeries), 1)
	label := ""
	if m.GroupBy != "" {
		label = strings.TrimPrefix(m.GroupBy, "metric.label.")
	}
	total := 0.0
	for _, ts := range r.TimeSeries {
		for _, p := range ts.Points {
			v := 0.0
			if p.Value.Double != nil {
				v = *p.Value.Double
			} else {
				v, _ = strconv.ParseFloat(p.Value.Int64, 64)
			}
			hours := period.Hours()
			if a, e1 := time.Parse(time.RFC3339, p.Interval.Start); e1 == nil {
				if z, e2 := time.Parse(time.RFC3339, p.Interval.End); e2 == nil && z.After(a) {
					hours = z.Sub(a).Hours()
				}
			}
			total += m.price(c, v, hours, ts.Metric.Labels[label])
		}
	}
	return total, nil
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
	// Month to date costs a query per metric per project too, so it's read once an hour (on the
	// first check of the hour); the burn rate is read on every check.
	readMTD := now.Sub(now.Truncate(time.Hour)) < h.Checks.Interval
	var transient bool
	projects := append([]string(nil), h.Projects...)
	sort.Strings(projects)
	for _, p := range projects {
		if p == h.Guard {
			continue
		}
		hour := c.window(p, now.Add(-time.Hour), now, time.Hour)
		f := map[string]any{"project": p, "mode": h.Mode, "lastHour": hour, "budget": h.Checks.Budget[p], "burnLimit": h.Checks.Burn,
			"ratesChecked": RatesChecked}
		if len(hour.Failed) > 0 {
			h.log("WARNING", "check: Monitoring queries failed; the estimate leaves them out", map[string]any{"project": p, "failed": hour.Failed})
		}
		var reasons []string
		if hour.Total > h.Checks.Burn {
			reasons = append(reasons, fmt.Sprintf("last hour $%.2f is over the burn limit $%.2f", hour.Total, h.Checks.Burn))
		}
		if readMTD {
			mtd := c.window(p, monthStart, now, 24*time.Hour)
			proj := Projected(mtd.Total, hour.Total, now)
			f["monthToDate"], f["projectedMonth"] = mtd, proj
			b := h.Checks.Budget[p]
			if mtd.Total > b {
				reasons = append(reasons, fmt.Sprintf("month to date $%.2f is over the budget $%.2f", mtd.Total, b))
			}
			if len(mtd.Failed) == 0 && len(hour.Failed) == 0 && proj > b*h.Checks.Factor {
				reasons = append(reasons, fmt.Sprintf("projected month $%.2f is over %.1f × the budget $%.2f", proj, h.Checks.Factor, b))
			}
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
	h.log("INFO", "check: done", map[string]any{"monitoringQueries": c.queries, "timeSeriesReturned": c.series, "monthToDateRead": readMTD})
	if transient {
		return errTransient
	}
	return nil
}
