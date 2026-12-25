package main

import (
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
	mu      sync.Mutex
	values  map[string]map[string][]series // project -> metric -> series
	buckets map[string][]fakeBucket
	fail    bool
	queries []string
}

type series struct {
	label string
	value float64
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
	if m.fail {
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
	hourly := func(v func(a, z time.Time) float64) (string, bool) {
		var pts []string
		any := false
		for z := end; !z.Add(-time.Hour).Before(start); z = z.Add(-time.Hour) {
			x := v(z.Add(-time.Hour), z)
			any = any || x > 0
			pts = append(pts, point(z.Add(-time.Hour), z, x))
		}
		return strings.Join(pts, ","), any
	}
	var out []string
	switch mt {
	case bytesMetric:
		if q.Get("aggregation.alignmentPeriod") != "7200s" || strings.Join(groupBy, ",") != "resource.label.bucket_name,metric.label.storage_class" {
			http.Error(w, "unexpected total_bytes query", 400)
			return
		}
		for _, b := range m.buckets[p] {
			for _, cl := range b.classes {
				out = append(out, fmt.Sprintf(`{"metric":{"labels":{"storage_class":%q}},"resource":{"labels":{"bucket_name":%q}},"points":[%s]}`,
					cl, b.name, point(start, end, 1e9)))
			}
		}
	case requestMetric:
		if q.Get("aggregation.alignmentPeriod") != "3600s" || !strings.Contains(filter, `resource.type = "gcs_bucket"`) {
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
		sum := func(bs []fakeBucket) func(a, z time.Time) float64 {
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
		if strings.Join(groupBy, ",") == "resource.label.bucket_name,resource.label.location" {
			for _, b := range m.buckets[p] {
				if pts, any := hourly(sum([]fakeBucket{b})); any {
					out = append(out, fmt.Sprintf(`{"metric":{"labels":{}},"resource":{"labels":{"bucket_name":%q,"location":%q}},"points":[%s]}`, b.name, b.location, pts))
				}
			}
		} else if len(groupBy) == 0 {
			if pts, any := hourly(sum(m.buckets[p])); any {
				out = append(out, fmt.Sprintf(`{"metric":{"labels":{}},"resource":{"labels":{}},"points":[%s]}`, pts))
			}
		} else {
			http.Error(w, "unexpected grouping", 400)
			return
		}
	default:
		if q.Get("aggregation.alignmentPeriod") != "3600s" {
			http.Error(w, "the check reads hourly points", 400)
			return
		}
		label := ""
		if len(groupBy) > 0 {
			label = groupBy[0]
		}
		for _, s := range m.values[p][mt] {
			pts, _ := hourly(func(a, z time.Time) float64 { return s.value })
			if k, ok := strings.CutPrefix(label, "metadata.system_labels."); ok {
				out = append(out, fmt.Sprintf(`{"metric":{"labels":{}},"metadata":{"systemLabels":{%q:%q}},"points":[%s]}`, k, s.label, pts))
			} else {
				out = append(out, fmt.Sprintf(`{"metric":{"labels":{%q:%q}},"points":[%s]}`, strings.TrimPrefix(label, "metric.label."), s.label, pts))
			}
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
