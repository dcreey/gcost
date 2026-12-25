package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// Each kind the check prices, at checkAt (562 hours into the month): VM uptime by machine type,
// attached disks by storage type, Cloud SQL storage. Prices come from gcost's rates table.
func TestEveryKindPriced(t *testing.T) {
	h, _, mon, _ := setupCheck(t, "dry-run", checkAt)
	c, err := newChecker(h, h.Checks)
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := machineHour("n2-standard-8", "")
	ssd, _ := regional("gce.pd-ssd", "")
	sqlDisk, _ := regional("sql.ssd.ha", "")
	mon.values["p1"] = map[string][]series{
		"compute.googleapis.com/instance/uptime":                 {{"n2-standard-8", 3600}}, // one VM, all month
		"compute.googleapis.com/instance/disk/provisioning/size": {{"pd-ssd", 100 * gib}},
		"cloudsql.googleapis.com/database/disk/quota":            {{"", 10 * gib}},
	}
	s := c.month("p1", checkAt.Add(-562*time.Hour), checkAt)
	want := map[string]float64{
		"compute.googleapis.com/instance/uptime":                 562 * n2,
		"compute.googleapis.com/instance/disk/provisioning/size": 562 * 100 * ssd,
		"cloudsql.googleapis.com/database/disk/quota":            562 * 10 * sqlDisk,
	}
	for k, v := range want {
		if math.Abs(s.ByMetric[k]-v) > 1e-6 {
			t.Errorf("%s: %v, want %v", k, s.ByMetric[k], v)
		}
	}
	if len(s.Unpriced) != 0 || len(s.Failed) != 0 {
		t.Errorf("%v %v", s.Unpriced, s.Failed)
	}
	// GKE and Dataproc nodes are VMs: the check reads no GKE or Dataproc metric, so a node is
	// counted once, through uptime.
	for _, m := range metrics {
		if strings.Contains(m.Type, "container.googleapis.com") || strings.Contains(m.Type, "kubernetes.io") || strings.Contains(m.Type, "dataproc") {
			t.Errorf("double counting: %s", m.Type)
		}
	}
}

// Usage with no rate (a GPU machine, a hyperdisk, a VM whose machine type Monitoring didn't
// return) is listed as unpriced with a warning, never counted, never a reason to switch off.
func TestUnpricedNeverTriggers(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	mon.values["p1"] = map[string][]series{
		"compute.googleapis.com/instance/uptime":                 {{"a2-highgpu-8g", 3600 * 1000}, {"", 3600}},
		"compute.googleapis.com/instance/disk/provisioning/size": {{"hyperdisk-extreme", 1e15}},
	}
	if err := h.Check(); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 0 || !strings.Contains(logs.String(), "usage with no rate") || !strings.Contains(logs.String(), "a2-highgpu-8g") ||
		!strings.Contains(logs.String(), "(no label)") || !strings.Contains(logs.String(), "hyperdisk-extreme") {
		t.Fatalf("calls %v\n%s", g.calls, logs)
	}
}

// Series a check bills: per project, one per metric and one per storage or egress query (at
// least one a call; machine, disk and service labels add a handful at most), plus 3 per bucket
// with traffic (Class A, Class B, one class of data). For 8 projects with 20 such buckets, every
// 15 minutes through a 31-day month, this stays under the 1,000,000 free series.
func TestSeriesPerMonth(t *testing.T) {
	const projects, buckets, checks = 8, 20, 31 * 24 * 4
	perProject := len(metrics) + 7 // data stored, Class A, Class B, other methods, 3 egress: at least 1 each
	perCheck := projects*perProject + 3*buckets
	if month := perCheck * checks; month > 1_000_000 {
		t.Fatalf("%d series a month", month)
	} else {
		t.Logf("%d series a check, %d a month (free allowance: 1,000,000)", perCheck, month)
	}
}

// Free tiers are the billing account's: deducted once across the projects, shared by usage, only
// for usage in the regions they apply to. The log shows the figure before and after.
func TestFreeTiersOnceAcrossProjects(t *testing.T) {
	h, _, mon, logs := setupCheck(t, "dry-run", checkAt)
	const G = 1 << 30
	std := func(b, loc string, gib float64) lseries {
		return lseries{metric: bytesMetric, labels: map[string]string{"bucket_name": b, "location": loc, "storage_class": "STANDARD"}, level: gib * G}
	}
	// 4 GiB each in us-central1 (a free region) and 10 GiB in Europe (no free tier).
	mon.labelled = map[string][]lseries{"p1": {std("a", "us-central1", 4)}, "p2": {std("b", "us-central1", 4)}, "p3": {std("c", "europe-west1", 10)}}
	c, _ := newChecker(h, h.Checks)
	start := checkAt.Add(-24 * 20 * time.Hour)
	var ss []*spend
	for _, p := range []string{"p1", "p2", "p3"} {
		s := c.month(p, start, checkAt)
		ss = append(ss, &s)
	}
	settle(ss...)
	hours := checkAt.Sub(start).Hours()
	free := 5.0 * hoursPerMonth // 5 GiB-months, shared by p1 and p2
	price := 0.02 / hoursPerMonth
	for i, want := range []float64{(4*hours - free/2) * price, (4*hours - free/2) * price, 10 * hours * price} {
		near(t, []string{"p1", "p2", "p3"}[i], ss[i].Total, want)
	}
	near(t, "p1 before", ss[0].BeforeFree, 4*hours*price)
	h.Check()
	if !strings.Contains(logs.String(), `"beforeFree":`) {
		t.Errorf("no before-free figure in the log:\n%s", logs)
	}
}

// Storage reads that may have gone to a Google service in the same region aren't in the estimate,
// but switching off counts their high end, as the check always counted storage egress. Cloud Run's
// internet egress, whose rate can't be settled, is logged and never switches anything off.
func TestUncertainAndSwitchingOff(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "armed", checkAt)
	h.Checks.Total = 1e9
	mon.labelled = map[string][]lseries{
		"p1": {{metric: runSent, labels: map[string]string{"location": "us-central1", "kind": "internet"}, perHour: 1 << 40}},
		"p2": {{metric: sentMetric, labels: map[string]string{"location": "us-central1"}, perHour: 1 << 30},
			{metric: runReceived, labels: map[string]string{"location": "us-central1", "kind": "google"}, perHour: 1 << 30}},
	}
	h.Check()
	if fmt.Sprint(g.calls) != "[GET p2 PUT p2]" || !strings.Contains(logs.String(), `"countsForSwitch":false`) {
		t.Fatalf("%v\n%s", g.calls, logs)
	}
}

// A daily gauge's gaps: a missing day between days with data, or the latest day before its
// measurement is in, carries the day before; a bucket gone for longer stops counting.
func TestDailyGaps(t *testing.T) {
	end := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	start := end.Add(-10 * 24 * time.Hour)
	pt := func(back int) rawPoint {
		return rawPoint{End: end.Add(-time.Duration(back) * 24 * time.Hour), Hours: 24, Value: gib}
	}
	for name, c := range map[string]struct {
		back []int
		days float64
	}{
		"every day":          {[]int{9, 8, 7, 6, 5, 4, 3, 2, 1, 0}, 10},
		"one day missing":    {[]int{9, 8, 7, 5, 4, 3, 2, 1, 0}, 10},
		"today not in yet":   {[]int{9, 8, 7, 6, 5, 4, 3, 2, 1}, 10},
		"deleted 5 days ago": {[]int{9, 8, 7, 6, 5}, 5},
		"created 3 days ago": {[]int{2, 1, 0}, 3},
		"three days missing": {[]int{9, 8, 7, 3, 2, 1, 0}, 7},
	} {
		var pts []rawPoint
		for _, b := range c.back {
			pts = append(pts, pt(b))
		}
		near(t, name, dailyGiBHours(pts, start, end), c.days*24)
	}
}

// Each regional metric at its region's rate: the table's own row where it has one (Cloud Run: any
// Tier 1 region), else us-central1's times the margin.
func TestRegionalRates(t *testing.T) {
	base, _ := regional("run.cpu-second", "us-central1")
	for region, want := range map[string]float64{"us-central1": base, "europe-west1": base, "europe-west2": base * regionMargin, "": base * regionMargin} {
		if got, _ := regional("run.cpu-second", region); math.Abs(got-want) > 1e-12 {
			t.Errorf("Cloud Run in %q: %v, want %v", region, got, want)
		}
	}
	sql, _ := regional("sql.enterprise.core.ha", "us-central1")
	if p, _ := regional("sql.enterprise.core.ha", "asia-south1"); math.Abs(p-sql*regionMargin) > 1e-12 || sql != 0.0826 {
		t.Errorf("Cloud SQL: %v in us-central1, %v elsewhere", sql, p)
	}
}

// The last cost each budget message gave is logged beside the estimate, to track accuracy.
func TestBudgetReportedBesideEstimate(t *testing.T) {
	h, _, _, logs := setupCheck(t, "dry-run", checkAt)
	if c := push(t, h, note("gcost-killswitch: p1", 3.21, 10)); c != 204 {
		t.Fatal(c)
	}
	h.Check()
	if !strings.Contains(logs.String(), `"budgetReported":{"cost":3.21`) {
		t.Errorf("%s", logs)
	}
}
