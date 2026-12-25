package main

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMonitoring answers timeSeries.list with per-project, per-metric values (per alignment
// period, as one point), and records each query.
type fakeMonitoring struct {
	mu      sync.Mutex
	values  map[string]map[string][]series // project -> metric -> series
	fail    bool
	queries []string
}

type series struct {
	label string
	value float64
}

func (m *fakeMonitoring) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		http.Error(w, "no token", 401)
		return
	}
	p := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/projects/"), "/timeSeries")
	q := r.URL.Query()
	mt := strings.TrimSuffix(strings.TrimPrefix(q.Get("filter"), `metric.type="`), `"`)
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
	if q.Get("aggregation.alignmentPeriod") != "3600s" {
		http.Error(w, "the check reads hourly points", 400)
		return
	}
	label := strings.TrimPrefix(q.Get("aggregation.groupByFields"), "metric.label.")
	var out []string
	for _, s := range m.values[p][mt] {
		// One point per whole hour, ending at the interval's end (newest first), each the
		// series' hourly value.
		var pts []string
		for z := end; !z.Add(-time.Hour).Before(start); z = z.Add(-time.Hour) {
			pts = append(pts, fmt.Sprintf(`{"interval":{"startTime":%q,"endTime":%q},"value":{"doubleValue":%g}}`,
				z.Add(-time.Hour).Format(time.RFC3339), z.Format(time.RFC3339), s.value))
		}
		out = append(out, fmt.Sprintf(`{"metric":{"labels":{%q:%q}},"points":[%s]}`, label, s.label, strings.Join(pts, ",")))
	}
	fmt.Fprintf(w, `{"timeSeries":[%s]}`, strings.Join(out, ","))
}

func setupCheck(t *testing.T, mode string, at time.Time) (*Handler, *fakeGoogle, *fakeMonitoring, *strings.Builder) {
	t.Helper()
	h, g, _ := setup(t, mode)
	mon := &fakeMonitoring{values: map[string]map[string][]series{}}
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Now = func() time.Time { return at }
	h.Checks = &CheckConfig{Monitoring: srv.URL, Burn: 5, Factor: 2, Interval: 15 * time.Minute, RunVCPU: 1, RunGiB: 1,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10, "guard": 10}}
	return h, g, mon, &logs
}

var checkAt = time.Date(2026, 12, 24, 18, 5, 0, 0, time.UTC)

func TestQuietUsageDoesNothing(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	mon.values["p1"] = map[string][]series{"storage.googleapis.com/api/request_count": {{"ReadObject", 200}, {"WriteObject", 5}},
		"run.googleapis.com/request_count": {{"", 500}}}
	if err := h.Check(); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 0 || strings.Count(logs.String(), "within limits") != 3 {
		t.Fatalf("calls %v\n%s", g.calls, logs)
	}
	// 3 projects (not the guard) × 8 metrics, one month-to-now query each.
	if len(mon.queries) != 3*len(metrics) {
		t.Errorf("%d Monitoring queries", len(mon.queries))
	}
	for _, q := range mon.queries {
		if strings.HasPrefix(q, "guard ") {
			t.Errorf("the guard project was queried: %s", q)
		}
	}
}

func TestStorageWriteBurstUnlinks(t *testing.T) {
	for _, mode := range []string{"dry-run", "armed"} {
		h, g, mon, logs := setupCheck(t, mode, checkAt.Add(20*time.Minute))
		// 200,000 writes in the hour, priced as the dearest Class A (Archive multi-region): $10+.
		mon.values["p2"] = map[string][]series{"storage.googleapis.com/api/request_count": {{"WriteObject", 200_000}, {"DeleteObject", 1e6}}}
		mon.values["guard"] = mon.values["p2"]
		h.Check()
		switch mode {
		case "dry-run":
			if fmt.Sprint(g.calls) != "[GET p2]" || !strings.Contains(logs.String(), "would unlink") {
				t.Fatalf("dry-run: %v\n%s", g.calls, logs)
			}
		case "armed":
			if fmt.Sprint(g.calls) != "[GET p2 PUT p2]" || g.enabled["p2"] || !g.enabled["guard"] {
				t.Fatalf("armed: %v %v", g.calls, g.enabled)
			}
		}
		if !strings.Contains(logs.String(), "over the burn limit") {
			t.Fatalf("logs:\n%s", logs)
		}
	}
}

func TestMonitoringErrorsTriggerNothing(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	mon.fail = true
	if err := h.Check(); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 0 || !strings.Contains(logs.String(), "HTTP 500") {
		t.Fatalf("calls %v\n%s", g.calls, logs)
	}
}

func TestMonthToDateAndProjection(t *testing.T) {
	// 562 hours into December on the 24th at 10:05 Pacific, 174 left.
	// p1: $0.01 an hour → $5.62 to date, projected $7.36: under budget and under 2 × $10.
	// p3: $0.05 an hour → over budget by the 24th.
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	run := func(dollarsPerHour float64) map[string][]series {
		return map[string][]series{"run.googleapis.com/request_count": {{"", dollarsPerHour / runRequest}}}
	}
	mon.values["p1"], mon.values["p3"] = run(0.01), run(0.05)
	h.Check()
	if fmt.Sprint(g.calls) != "[GET p3 PUT p3]" || !strings.Contains(logs.String(), "month to date $") {
		t.Fatalf("calls %v\n%s", g.calls, logs)
	}
}

func TestProjected(t *testing.T) {
	now := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC) // 12:00 Pacific on the 31st: 12 hours left
	if got := Projected(3, 0.5, now); math.Abs(got-9) > 1e-9 {
		t.Fatalf("got %v, want 3 + 0.5 × 12 = 9", got)
	}
	now = time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC) // midnight Pacific: the whole of January
	if got := Projected(0, 1, now); got != 31*24 {
		t.Fatalf("got %v", got)
	}
}

func TestMachineHour(t *testing.T) {
	for mt, want := range map[string]float64{
		"e2-standard-4":     (4*0.021811 + 16*0.002923) * 1.4,
		"n1-standard-2":     (2*0.031611 + 7.5*0.004237) * 1.4,
		"n2-custom-8-32768": (8*0.031611 + 32*0.004237) * 1.4,
		"zones/us-central1-a/machineTypes/e2-micro": 0.008376 * 1.4,
		"a2-highgpu-1g": computeUnknownHour,
		"strange":       computeUnknownHour,
	} {
		if got, _ := machineHour(mt); math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: %v, want %v", mt, got, want)
		}
	}
}

func TestCheckFromEnv(t *testing.T) {
	t.Setenv("PROJECT_BUDGET", "20,p2=50")
	t.Setenv("CHECK_INTERVAL", "30m")
	c, err := checkFromEnv([]string{"p1", "p2"})
	if err != nil || c.Budget["p1"] != 20 || c.Budget["p2"] != 50 || c.Interval != 30*time.Minute || c.Burn != 2 {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("CHECK_BURN", "-1")
	if _, err := checkFromEnv(nil); err == nil {
		t.Fatal("negative burn accepted")
	}
}

func TestCheckEndpoint(t *testing.T) {
	h, g, _, _ := setupCheck(t, "armed", checkAt)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/check", nil))
	if rec.Code != 204 || len(g.calls) != 0 {
		t.Fatalf("%d %v", rec.Code, g.calls)
	}
}

// Monitoring may page an answer: the check follows nextPageToken, and counts each series once
// (it's billed per series returned, at least one a call), however many pages its points span.
func TestPagingAndBilledSeries(t *testing.T) {
	end := checkAt
	pt := func(h int, v float64) string {
		z := end.Add(-time.Duration(h) * time.Hour)
		return fmt.Sprintf(`{"interval":{"startTime":%q,"endTime":%q},"value":{"int64Value":"%d"}}`, z.Add(-time.Hour).Format(time.RFC3339), z.Format(time.RFC3339), int64(v))
	}
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("filter"), "storage.googleapis.com/api/request_count") {
			fmt.Fprint(w, `{}`)
			return
		}
		pages++
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{"method":"WriteObject"}},"points":[%s,%s]}],"nextPageToken":"two"}`, pt(0, 1000), pt(1, 30000))
		case "two":
			fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{"method":"WriteObject"}},"points":[%s]},{"metric":{"labels":{"method":"ReadObject"}},"points":[%s]}]}`, pt(2, 1000), pt(0, 1000))
		default:
			http.Error(w, "bad token", 400)
		}
	}))
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, err := newChecker(h, &CheckConfig{Monitoring: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	u := c.month("p1", end.Add(-72*time.Hour), end)
	if pages != 2 || c.queries != len(metrics)+1 {
		t.Fatalf("pages %d, requests %d", pages, c.queries)
	}
	// storage: 2 series (WriteObject, ReadObject); every other metric: none returned, billed as 1.
	if c.series != 2+len(metrics)-1 {
		t.Fatalf("series %d", c.series)
	}
	wantLast := 1000*c.classA + 1000*c.classB
	if math.Abs(u.LastHour.Total-wantLast) > 1e-9 || math.Abs(u.MonthToDate.Total-(32000*c.classA+1000*c.classB)) > 1e-9 {
		t.Fatalf("last %v (want %v), month %v", u.LastHour.Total, wantLast, u.MonthToDate.Total)
	}
	if math.Abs(u.PeakHour-30000*c.classA) > 1e-9 || !u.PeakAt.Equal(end.Add(-time.Hour)) {
		t.Fatalf("peak %v at %v", u.PeakHour, u.PeakAt)
	}
}
