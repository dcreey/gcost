package main

import (
	"strconv"
	"strings"

	"github.com/dcreey/gcost/internal/rates"
)

// The check prices usage outside Cloud Storage from gcost's own rates table (data/rates.json,
// internal/rates), so gcost and the check never disagree. Each rate names its page and the date it
// was read. Each regional metric is grouped by its region (zone, location or region label) and
// priced at that region's rate; where the table has no rate for the region (or the metric has no
// region, as BigQuery's don't), at the us-central1 / US rate times regionMargin, to stay above
// other regions. Cloud SQL is priced as highly available (twice zonal) with SSD storage: the
// metrics don't say which. Free tiers are deducted only where Google bills them as a free first
// tier of the price (see freetier in check.go), never where they're a credit, since the budgets
// count cost before credits.
//
// Usage it has no rate for is never counted as $0 and never switches anything off: it's listed
// as unpriced in the log, with a warning.
const RatesChecked = "see data/rates.json: each rate cites its source and date"

const regionMargin = 1.4

var table = mustRates()

func mustRates() *rates.Table {
	t, err := rates.Load()
	if err != nil {
		panic(err)
	}
	return t
}

// rate is a us-central1 (else global, else US) rate, as read: no margin.
func rate(key string) (float64, bool) {
	for _, region := range []string{"us-central1", "global", "us"} {
		if r, ok := table.Get(key, region); ok {
			return r.Price, true
		}
	}
	return 0, false
}

// runTier1 are the regions Cloud Run prices at Tier 1, the rates in the table
// (cloud.google.com/run/pricing, "Subject to Tier 1 pricing", read 2026-12-25).
var runTier1 = set("africa-south1 asia-east1 asia-northeast1 asia-northeast2 asia-south1 asia-southeast3 " +
	"asia-southeast4 europe-north1 europe-north2 europe-southwest1 europe-west1 europe-west4 europe-west8 " +
	"europe-west9 me-west1 northamerica-south1 us-central1 us-east1 us-east4 us-east5 us-south1 us-west1 us-west8")

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// regional is key's rate in region: the region's own row if the table has one (Cloud Run: any
// Tier 1 region), else the us-central1, global or US row times regionMargin. Rows the table keeps
// only as "global" (requests) apply everywhere as they are.
func regional(key, region string) (float64, bool) {
	if region != "" {
		if r, ok := table.Get(key, region); ok {
			return r.Price, true
		}
	}
	if strings.HasPrefix(key, "run.") && key != "run.request" {
		r, ok := table.Get(key, "global")
		if ok && runTier1[region] {
			return r.Price, true
		}
		return r.Price * regionMargin, ok
	}
	if r, ok := table.Get(key, "global"); ok {
		return r.Price, true
	}
	for _, reg := range []string{"us-central1", "us"} {
		if r, ok := table.Get(key, reg); ok {
			return r.Price * regionMargin, true
		}
	}
	return 0, false
}

// freeOf is the table's free amount for key (its free first tier, in the rate's unit), or 0.
func freeOf(key, region string) float64 {
	for _, reg := range []string{region, "global", "us-central1", "us"} {
		if r, ok := table.Get(key, reg); ok {
			return r.Free
		}
	}
	return 0
}

// regionOf is a zone's region ("us-central1-a" -> "us-central1"); a region stays as it is.
func regionOf(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 && len(zone)-i == 2 {
		return zone[:i]
	}
	return zone
}

// machineHour prices one hour of a machine type ("e2-standard-4", "n2-custom-8-32768",
// ".../machineTypes/c3-highmem-8") in a region. Custom types use their family's predefined rates
// times regionMargin, well above the custom premium (not on a page read for this). ok is false for
// a type it can't price.
func machineHour(mt, region string) (float64, bool) {
	if i := strings.LastIndex(mt, "/"); i >= 0 {
		mt = mt[i+1:]
	}
	if p, ok := regional("gce.shared."+mt, region); ok {
		return p, true
	}
	parts := strings.Split(mt, "-")
	if len(parts) < 3 {
		return 0, false
	}
	core, ok1 := regional("gce."+parts[0]+".core", region)
	ram, ok2 := regional("gce."+parts[0]+".ram", region)
	if !ok1 || !ok2 {
		return 0, false
	}
	var cpu, gb float64
	switch parts[1] {
	case "custom":
		if len(parts) < 4 {
			return 0, false
		}
		c, err1 := strconv.ParseFloat(parts[2], 64)
		m, err2 := strconv.ParseFloat(strings.TrimSuffix(parts[3], "ext"), 64)
		if err1 != nil || err2 != nil {
			return 0, false
		}
		return (c*core + m/1024*ram) * regionMargin, true
	case "standard", "highmem", "highcpu":
		c, err := strconv.ParseFloat(parts[2], 64)
		if err != nil {
			return 0, false
		}
		per := map[string]float64{"standard": 4, "highmem": 8, "highcpu": 1}[parts[1]]
		if parts[0] == "n1" {
			per = map[string]float64{"standard": 3.75, "highmem": 6.5, "highcpu": 0.9}[parts[1]]
		}
		cpu, gb = c, c*per
	default:
		return 0, false
	}
	return cpu*core + gb*ram, true
}
