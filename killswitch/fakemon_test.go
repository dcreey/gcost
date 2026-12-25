package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// fakeMonitoring answers timeSeries.list the way Monitoring does, for what the check asks: hourly
// points ending at the interval's end, summed across resources but kept apart by the requested
// groupByFields. It records each query.
//   - values: per project and metric type, series with a label value and a per-hour value.
//   - buckets: per project, Cloud Storage buckets with requests per hour by method, and the
//     classes they hold bytes in (storage/v2/total_bytes).
type fakeMonitoring struct {
	mu       sync.Mutex
	values   map[string]map[string][]series // project -> metric -> series
	labelled map[string][]lseries           // project -> series with any labels
	buckets  map[string][]fakeBucket
	fail     bool
	failOn   string // a filter to fail (HTTP 500), alone
	queries  []string
	filters  []string
}

type series struct {
	label string
	value float64
}

// lseries is one series with its labels (by short name) for one metric: perHour for counters (a
// rate), level for gauges, while active in [from, to) (zero times: always).
type lseries struct {
	metric   string
	labels   map[string]string
	perHour  float64
	level    float64
	from, to time.Time
}

type fakeBucket struct {
	name, location string
	classes        []string           // classes with bytes in total_bytes; none: unknown
	perHour        map[string]float64 // requests an hour by Monitoring method name
	// between, if set, replaces perHour: the requests of a method in [a, z].
	between func(method string, a, z time.Time) float64
}

func (b fakeBucket) requests(method string, a, z time.Time) float64 {
	if b.between != nil {
		return b.between(method, a, z)
	}
	return b.perHour[method] * z.Sub(a).Hours()
}

var (
	metricType = regexp.MustCompile(`metric\.type = "([^"]+)"`)
	methodEq   = regexp.MustCompile(`metric\.labels\.method (=|!=) "([^"]+)"`)
	labelCond  = regexp.MustCompile(`(?:metric|resource)\.labels\.(\w+) (=|!=) "([^"]+)"`)
)

func (m *fakeMonitoring) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		http.Error(w, "no token", 401)
		return
	}
	p := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/projects/"), "/timeSeries")
	q := r.URL.Query()
	filter := q.Get("filter")
	mt := ""
	if mm := metricType.FindStringSubmatch(filter); mm != nil {
		mt = mm[1]
	}
	m.queries = append(m.queries, p+" "+mt+" "+q.Get("aggregation.alignmentPeriod"))
	m.filters = append(m.filters, filter)
	if m.fail || filter == m.failOn {
		http.Error(w, `{"error":{"code":500}}`, 500)
		return
	}
	if q.Get("aggregation.crossSeriesReducer") != "REDUCE_SUM" {
		http.Error(w, "the check must reduce across resources", 400)
		return
	}
	start, _ := time.Parse(time.RFC3339, q.Get("interval.startTime"))
	end, _ := time.Parse(time.RFC3339, q.Get("interval.endTime"))
	groupBy := q["aggregation.groupByFields"]
	point := func(a, z time.Time, v float64) string {
		return fmt.Sprintf(`{"interval":{"startTime":%q,"endTime":%q},"value":{"doubleValue":%g}}`, a.Format(time.RFC3339), z.Format(time.RFC3339), v)
	}
	period := time.Hour
	switch q.Get("aggregation.alignmentPeriod") {
	case "3600s":
	case "86400s":
		period = 24 * time.Hour
	default:
		http.Error(w, "the check reads hourly or daily points", 400)
		return
	}
	sum := q.Get("aggregation.perSeriesAligner") == "ALIGN_SUM"
	// windows: aligned periods ending at end, back to the first, which may start before start.
	type window struct{ a, z time.Time }
	var windows []window
	for z := end; z.After(start); z = z.Add(-period) {
		a := z.Add(-period)
		if a.Before(start) {
			a = start
		}
		windows = append(windows, window{a, z})
	}
	var out []string
	emit := func(labels map[string]string, value func(a, z time.Time) float64) {
		var pts []string
		any := false
		for _, wd := range windows {
			x := value(wd.a, wd.z)
			any = any || x != 0
			pts = append(pts, point(wd.z.Add(-period), wd.z, x))
		}
		if !any && !sum {
			return // a gauge with no data in the interval returns no series
		}
		ml, rl, sl := map[string]string{}, map[string]string{}, map[string]string{}
		for _, g := range groupBy {
			k := g[strings.LastIndex(g, ".")+1:]
			switch {
			case strings.HasPrefix(g, "metric.label."):
				ml[k] = labels[k]
			case strings.HasPrefix(g, "resource.label."):
				rl[k] = labels[k]
			case strings.HasPrefix(g, "metadata.system_labels."):
				sl[k] = labels[k]
			}
		}
		j := func(m map[string]string) string { b, _ := json.Marshal(m); return string(b) }
		out = append(out, fmt.Sprintf(`{"metric":{"labels":%s},"resource":{"labels":%s},"metadata":{"systemLabels":%s},"points":[%s]}`, j(ml), j(rl), j(sl), strings.Join(pts, ",")))
	}
	switch mt {
	case requestMetric:
		if period != time.Hour || !strings.Contains(filter, `resource.type = "gcs_bucket"`) {
			http.Error(w, "unexpected request_count query", 400)
			return
		}
		// Either (method = "a" OR method = "b" ...) or method != "a" AND method != "b" ...: the
		// only forms timeSeries.list takes (no NOT, no one_of on metric labels).
		sel := methodEq.FindAllStringSubmatch(filter, -1)
		if len(sel) == 0 || strings.Contains(filter, "NOT ") || strings.Contains(filter, "one_of") {
			http.Error(w, "request_count must select methods with = ... OR or != ... AND", 400)
			return
		}
		listed, negated := map[string]bool{}, sel[0][1] == "!="
		for _, x := range sel {
			if (x[1] == "!=") != negated {
				http.Error(w, "mixed = and !=", 400)
				return
			}
			listed[x[2]] = true
		}
		if !negated && !strings.Contains(filter, "(metric.labels.method = ") {
			http.Error(w, "an OR list must be in parentheses (OR binds tighter than AND)", 400)
			return
		}
		chosen := func(b fakeBucket) []string {
			var ms []string
			for _, mth := range append(keys(b.perHour), "WriteObject", "ReadObject", "ListObjects", "GetObjectAcl") {
				if listed[mth] != negated && !contains(ms, mth) {
					ms = append(ms, mth)
				}
			}
			return ms
		}
		total := func(bs []fakeBucket) func(a, z time.Time) float64 {
			return func(a, z time.Time) float64 {
				t := 0.0
				for _, b := range bs {
					for _, mth := range chosen(b) {
						t += b.requests(mth, a, z)
					}
				}
				return t
			}
		}
		groups := map[string][]fakeBucket{}
		var order []string
		key := strings.Join(groupBy, ",")
		for _, b := range m.buckets[p] {
			var k string
			switch key {
			case "resource.label.bucket_name,resource.label.location":
				k = b.name + "|" + b.location
			case "resource.label.location":
				k = "|" + b.location
			default:
				http.Error(w, "unexpected grouping "+key, 400)
				return
			}
			if _, ok := groups[k]; !ok {
				order = append(order, k)
			}
			groups[k] = append(groups[k], b)
		}
		for _, k := range order {
			name, loc, _ := strings.Cut(k, "|")
			f := total(groups[k])
			has := false
			for _, wd := range windows {
				has = has || f(wd.a, wd.z) > 0
			}
			if has {
				emit(map[string]string{"bucket_name": name, "location": loc}, f)
			}
		}
	default:
		if mt == bytesMetric && (period != 24*time.Hour || strings.Join(groupBy, ",") != "resource.label.bucket_name,resource.label.location,metric.label.storage_class") {
			http.Error(w, "unexpected total_bytes query", 400)
			return
		}
		all := append([]lseries(nil), m.labelled[p]...)
		label := ""
		if len(groupBy) > 0 {
			label = groupBy[0][strings.LastIndex(groupBy[0], ".")+1:]
		}
		for _, s := range m.values[p][mt] {
			ls := lseries{metric: mt, labels: map[string]string{label: s.label}, perHour: s.value, level: s.value}
			all = append(all, ls)
		}
		if mt == bytesMetric { // buckets' classes, 1 GB each, all month
			for _, b := range m.buckets[p] {
				for _, cl := range b.classes {
					all = append(all, lseries{metric: mt, labels: map[string]string{"bucket_name": b.name, "location": b.location, "storage_class": cl}, level: 1e9})
				}
			}
		}
		conds := labelCond.FindAllStringSubmatch(filter, -1)
		groups := map[string][]lseries{}
		var order []string
		for _, s := range all {
			if s.metric != mt {
				continue
			}
			match := true
			for _, c := range conds {
				if (s.labels[c[1]] == c[3]) != (c[2] == "=") {
					match = false
				}
			}
			if !match {
				continue
			}
			var k []string
			for _, g := range groupBy {
				k = append(k, s.labels[g[strings.LastIndex(g, ".")+1:]])
			}
			ks := strings.Join(k, "|")
			if _, ok := groups[ks]; !ok {
				order = append(order, ks)
			}
			groups[ks] = append(groups[ks], s)
		}
		for _, ks := range order {
			ss := groups[ks]
			emit(ss[0].labels, func(a, z time.Time) float64 {
				t := 0.0
				for _, s := range ss {
					from, to := a, z
					if !s.from.IsZero() && s.from.After(from) {
						from = s.from
					}
					if !s.to.IsZero() && s.to.Before(to) {
						to = s.to
					}
					if !to.After(from) {
						continue
					}
					if sum {
						t += s.perHour * to.Sub(from).Hours()
					} else {
						t += s.level
					}
				}
				return t
			})
		}
	}
	fmt.Fprintf(w, `{"timeSeries":[%s]}`, strings.Join(out, ","))
}

func keys(m map[string]float64) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
