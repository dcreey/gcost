package main

import (
	"strconv"
	"strings"
)

// Rates the scheduled check uses for services outside gcost's Cloud Storage price file. They are
// us-central1 on-demand list prices, rounded up, and deliberately high: the check should switch
// off too early rather than too late. No discount is applied (sustained use, committed use, free
// tiers). They are not fetched at run time. RatesChecked is when they were last compared with
// Google's pricing pages; refresh.yml asks for that comparison every year.
const RatesChecked = "2026-12-24 (from Google's public pricing pages; to be re-checked against the Cloud Billing Catalog)"

var (
	// Cloud Run, request-based billing, tier 1 (https://cloud.google.com/run/pricing).
	runVCPUSecond = 0.000024
	runGiBSecond  = 0.0000025
	runRequest    = 0.40 / 1e6
	// BigQuery on-demand queries, per TiB scanned (https://cloud.google.com/bigquery/pricing).
	bqTiB = 6.25
	// Cloud SQL Enterprise edition, per vCPU-hour and GiB-hour (https://cloud.google.com/sql/pricing).
	// The check assumes high availability (twice the price), since the metrics don't say.
	sqlVCPUHour = 0.0413
	sqlGiBHour  = 0.0070
	sqlHA       = 2.0
	// Compute Engine on demand, us-central1, per vCPU-hour and GB-hour by family
	// (https://cloud.google.com/compute/vm-instance-pricing). Other regions cost up to about 1.4x;
	// the check multiplies by computeRegionMargin to stay above them.
	computeFamily = map[string][2]float64{
		"e2":  {0.021811, 0.002923},
		"n1":  {0.031611, 0.004237},
		"n2":  {0.031611, 0.004237},
		"n2d": {0.027502, 0.003686},
		"t2d": {0.027502, 0.003686},
		"c3":  {0.033982, 0.004555},
		"c3d": {0.029563, 0.003963},
		"c4":  {0.035930, 0.004218},
	}
	computeShared = map[string]float64{"e2-micro": 0.008376, "e2-small": 0.016751, "e2-medium": 0.033503,
		"f1-micro": 0.0076, "g1-small": 0.0257}
	computeRegionMargin = 1.4
	// A machine type the check can't read (GPUs, accelerator-optimized, unknown families) is priced
	// at this per hour: high on purpose, so it is noticed in the logs before arming.
	computeUnknownHour = 4.0
)

// machineHour prices one hour of a machine type ("e2-standard-4", "n2-custom-8-32768",
// ".../machineTypes/c3-highmem-8"), high side.
func machineHour(mt string) (float64, bool) {
	if i := strings.LastIndex(mt, "/"); i >= 0 {
		mt = mt[i+1:]
	}
	if p, ok := computeShared[mt]; ok {
		return p * computeRegionMargin, true
	}
	parts := strings.Split(mt, "-")
	if len(parts) < 3 {
		return computeUnknownHour, false
	}
	rate, ok := computeFamily[parts[0]]
	if !ok {
		return computeUnknownHour, false
	}
	var cpu, gb float64
	switch parts[1] {
	case "custom":
		if len(parts) < 4 {
			return computeUnknownHour, false
		}
		c, err1 := strconv.ParseFloat(parts[2], 64)
		m, err2 := strconv.ParseFloat(strings.TrimSuffix(parts[3], "ext"), 64)
		if err1 != nil || err2 != nil {
			return computeUnknownHour, false
		}
		cpu, gb = c, m/1024
	case "standard", "highmem", "highcpu":
		c, err := strconv.ParseFloat(parts[2], 64)
		if err != nil {
			return computeUnknownHour, false
		}
		per := map[string]float64{"standard": 4, "highmem": 8, "highcpu": 1}[parts[1]]
		if parts[0] == "n1" {
			per = map[string]float64{"standard": 3.75, "highmem": 6.5, "highcpu": 0.9}[parts[1]]
		}
		cpu, gb = c, c*per
	default:
		return computeUnknownHour, false
	}
	return (cpu*rate[0] + gb*rate[1]) * computeRegionMargin, true
}
