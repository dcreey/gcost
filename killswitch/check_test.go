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
	label := strings.TrimPrefix(q.Get("aggregation.groupByFields"), "metric.label.")
	var out []string
	for _, s := range m.values[p][mt] {
		v := s.value
		if q.Get("interval.startTime") != "" && end.Sub(start) > 2*time.Hour {
			v *= end.Sub(start).Hours() // the fake's month to date: the hourly value every hour
		}
		out = append(out, fmt.Sprintf(`{"metric":{"labels":{%q:%q}},"points":[{"interval":{"startTime":%q,"endTime":%q},"value":{"doubleValue":%g}}]}`,
			label, s.label, start.Format(time.RFC3339), end.Format(time.RFC3339), v))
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

var checkAt = time.Date(2026, 12, 24, 18, 5, 0, 0, time.UTC) // first check of the hour: month to date read too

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
	// 3 projects (not the guard) × 8 metrics × 2 windows.
	if len(mon.queries) != 3*len(metrics)*2 {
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
		h, g, mon, logs := setupCheck(t, mode, checkAt.Add(20*time.Minute)) // not the first check: burn rate only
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
		if !strings.Contains(logs.String(), "over the burn limit") || !strings.Contains(logs.String(), `"monthToDateRead":false`) {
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
	if err != nil || c.Budget["p1"] != 20 || c.Budget["p2"] != 50 || c.Interval != 30*time.Minute || c.Burn != 5 {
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
