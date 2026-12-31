package main

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func setupCheck(t *testing.T, mode string, at time.Time) (*Handler, *fakeGoogle, *fakeMonitoring, *strings.Builder) {
	t.Helper()
	h, g, _ := setup(t, mode)
	mon := &fakeMonitoring{values: map[string]map[string][]series{}, buckets: map[string][]fakeBucket{}}
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Now = func() time.Time { return at }
	h.Checks = &CheckConfig{Monitoring: srv.URL, Total: 25, Percents: []float64{50}, Interval: 15 * time.Minute,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10, "guard": 10}}
	return h, g, mon, &logs
}

// checkAt is 10:05 Pacific on 24 December: 562 whole hours into the month.
var checkAt = time.Date(2026, 12, 24, 18, 5, 0, 0, time.UTC)

// perHour is Cloud Run requests worth `dollars` by checkAt, spread evenly over the month's hours.
func perHour(dollars float64) map[string][]series {
	p, _ := regional("run.request", "")
	return map[string][]series{"run.googleapis.com/request_count": {{"", dollars / 562 / p}}}
}

func TestQuietUsageDoesNothing(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	mon.values["p1"] = map[string][]series{"run.googleapis.com/request_count": {{"", 50}}}
	mon.buckets["p1"] = []fakeBucket{{name: "b1", location: "us-central1", classes: []string{"STANDARD"}, perHour: map[string]float64{"ReadObject": 20, "WriteObject": 1}}}
	if err := h.Check(); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 0 || strings.Count(logs.String(), "under budget") != 4 || len(alerts(t, logs.String())) != 0 {
		t.Fatalf("calls %v\n%s", g.calls, logs)
	}
	// 3 projects (not the guard) × the metrics, one month-to-now query each, plus 4 storage
	// queries (data stored, Class A, Class B, other) and 3 egress queries each.
	if len(mon.queries) != 3*(len(metrics)+7) {
		t.Errorf("%d Monitoring queries", len(mon.queries))
	}
	for _, q := range mon.queries {
		if strings.HasPrefix(q, "guard ") {
			t.Errorf("the guard project was queried: %s", q)
		}
	}
}

func TestOverBudgetSwitchesOff(t *testing.T) {
	for _, mode := range []string{"dry-run", "armed"} {
		h, g, mon, logs := setupCheck(t, mode, checkAt)
		h.Checks.Total = 1e9
		mon.values["p2"] = perHour(10.01)
		mon.values["guard"] = perHour(1000)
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
	}
}

func TestTotalBudgetSwitchesOffEveryListedProject(t *testing.T) {
	h, g, mon, _ := setupCheck(t, "armed", checkAt)
	mon.values["p1"], mon.values["p2"], mon.values["p3"] = perHour(9), perHour(9), perHour(8)
	h.Check()
	if fmt.Sprint(g.calls) != "[GET p1 PUT p1 GET p2 PUT p2 GET p3 PUT p3]" || !g.enabled["guard"] {
		t.Fatalf("%v", g.calls)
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

func TestMachineHour(t *testing.T) {
	usCore, _ := regional("gce.e2.core", "us-central1")
	usRAM, _ := regional("gce.e2.ram", "us-central1")
	euCore, ok1 := regional("gce.e2.core", "europe-west1")
	euRAM, ok2 := regional("gce.e2.ram", "europe-west1")
	n1Core, _ := regional("gce.n1.core", "us-central1")
	n1RAM, _ := regional("gce.n1.ram", "us-central1")
	n2Core, _ := regional("gce.n2.core", "us-central1")
	n2RAM, _ := regional("gce.n2.ram", "us-central1")
	if !ok1 || !ok2 {
		t.Fatal("missing europe-west1 e2 rates")
	}
	for mt, want := range map[string]float64{
		// us-central1 and europe-west1: the table's own verified rates; unpriced region (or no zone): us-central1 × margin.
		"e2-standard-4 us-central1":                             4*usCore + 16*usRAM,
		"e2-standard-4 europe-west1":                            4*euCore + 16*euRAM,
		"e2-standard-4 mars-west1":                              (4*usCore + 16*usRAM) * regionMargin,
		"n1-standard-2 ":                                        (2*n1Core + 7.5*n1RAM) * regionMargin,
		"n2-custom-8-32768 us-central1":                         (8*n2Core + 32*n2RAM) * regionMargin, // custom: always the margin
		"zones/us-central1-a/machineTypes/e2-micro us-central1": 0.008376,
	} {
		name, region, _ := strings.Cut(mt, " ")
		if got, ok := machineHour(name, region); !ok || math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: %v, want %v", mt, got, want)
		}
	}
	for _, mt := range []string{"a2-highgpu-1g", "strange", "m3-ultramem-32", ""} {
		if _, ok := machineHour(mt, "us-central1"); ok {
			t.Errorf("%s: priced a machine type with no rate", mt)
		}
	}
}

func TestCheckFromEnv(t *testing.T) {
	t.Setenv("PROJECT_BUDGET", "20,p2=50")
	t.Setenv("CHECK_INTERVAL", "30m")
	c, err := checkFromEnv([]string{"p1", "p2"})
	if err != nil || c.Budget["p1"] != 20 || c.Budget["p2"] != 50 || c.Interval != 30*time.Minute || c.Total != 25 || fmt.Sprint(c.Percents) != "[50]" {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("ALERT_PERCENTS", "90, 50%,75")
	t.Setenv("TOTAL_BUDGET", "40")
	if c, err = checkFromEnv(nil); err != nil || fmt.Sprint(c.Percents) != "[50 75 90]" || c.Total != 40 {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("ALERT_PERCENTS", "")
	if c, err = checkFromEnv(nil); err != nil || len(c.Percents) != 0 {
		t.Fatalf("empty: %+v %v", c, err)
	}
	for _, bad := range []string{"100", "0", "fifty"} {
		t.Setenv("ALERT_PERCENTS", bad)
		if _, err := checkFromEnv(nil); err == nil {
			t.Errorf("ALERT_PERCENTS=%s accepted", bad)
		}
	}
	t.Setenv("ALERT_PERCENTS", "50")
	t.Setenv("MAX_BUCKETS", "10")
	if c, err = checkFromEnv(nil); err != nil || c.MaxBuckets != 10 || c.maxBuckets() != 10 {
		t.Fatalf("MAX_BUCKETS: %+v %v", c, err)
	}
	for _, bad := range []string{"0", "-3", "x"} {
		t.Setenv("MAX_BUCKETS", bad)
		if _, err := checkFromEnv(nil); err == nil {
			t.Errorf("MAX_BUCKETS=%s accepted", bad)
		}
	}
	t.Setenv("MAX_BUCKETS", "")
	t.Setenv("TOTAL_BUDGET", "-1")
	if _, err := checkFromEnv(nil); err == nil {
		t.Fatal("negative total accepted")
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
		if !strings.Contains(r.URL.Query().Get("filter"), "compute.googleapis.com/instance/uptime") {
			fmt.Fprint(w, `{}`)
			return
		}
		pages++
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{}},"metadata":{"systemLabels":{"machine_type":"e2-micro"}},"points":[%s,%s]}],"nextPageToken":"two"}`, pt(0, 3600), pt(1, 3600))
		case "two":
			fmt.Fprintf(w, `{"timeSeries":[{"metadata":{"systemLabels":{"machine_type":"e2-micro"}},"points":[%s]},{"metadata":{"systemLabels":{"machine_type":"n1-standard-2"}},"points":[%s]}]}`, pt(2, 3600), pt(0, 3600))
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
	// The metrics + 4 storage and 3 egress queries + 1 more page.
	if pages != 2 || c.queries != len(metrics)+7+1 {
		t.Fatalf("pages %d, requests %d", pages, c.queries)
	}
	// compute: 2 series (e2-micro across both pages counts once); every other call: none
	// returned, billed as 1.
	if c.series != 2+(len(metrics)-1)+7 {
		t.Fatalf("series %d", c.series)
	}
	micro, _ := machineHour("e2-micro", "")
	n1, _ := machineHour("n1-standard-2", "")
	if math.Abs(u.Total-(3*micro+n1)) > 1e-9 {
		t.Fatalf("month %v", u.Total)
	}
}

func TestMachineHourShapesAndInvalid(t *testing.T) {
	c3Core, _ := regional("gce.c3.core", "us-central1")
	c3RAM, _ := regional("gce.c3.ram", "us-central1")
	if got, ok := machineHour("c3-highcpu-4", "us-central1"); !ok || math.Abs(got-(4*c3Core+8*c3RAM)) > 1e-9 {
		t.Errorf("c3-highcpu-4: %v %v, want %v", got, ok, 4*c3Core+8*c3RAM)
	}
	for _, bad := range []string{"t2d-highmem-4", "e2-standard-0", "n2-custom-0-4096", "n2-custom-4-0"} {
		if _, ok := machineHour(bad, "us-central1"); ok {
			t.Errorf("machineHour(%q): expected ok=false", bad)
		}
	}
	t.Setenv("TOTAL_BUDGET", "NaN")
	if _, err := checkFromEnv(nil); err == nil {
		t.Error("TOTAL_BUDGET=NaN must be rejected")
	}
}
