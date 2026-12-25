package main

import (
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
	n2, _ := machineHour("n2-standard-8")
	ssd, _ := priced("gce.pd-ssd", regionMargin)
	sqlDisk, _ := priced("sql.ssd.ha", regionMargin)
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

// Series a check bills, with the new metrics: per project, one per metric (at least one a call),
// one more per extra machine type or disk type, plus storage's. For the owner's 8 projects with
// 20 buckets of traffic, at a check every 15 minutes, this stays under ~700,000 a month.
func TestSeriesPerMonth(t *testing.T) {
	const projects, buckets, checks = 8, 20, 2920
	perProject := len(metrics) + 1 // + storage's "other methods" query
	perCheck := projects*perProject + 3*buckets
	if month := perCheck * checks; month > 700_000 {
		t.Fatalf("%d series a month", month)
	} else {
		t.Logf("%d series a check, %d a month (free allowance: 1,000,000)", perCheck, month)
	}
}
