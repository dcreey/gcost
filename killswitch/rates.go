package main

import (
	"strconv"
	"strings"

	"github.com/dcreey/gcost/internal/rates"
)

// The check prices usage outside Cloud Storage from gcost's own rates table (data/rates.json,
// internal/rates), so gcost and the check never disagree. Each rate names its page and the date it
// was read. The check prices on the high side and applies no discount (sustained use, committed
// use, free tiers):
//   - Compute Engine, persistent disks, Cloud Run and BigQuery at us-central1 / US prices times
//     regionMargin, to stay above other regions;
//   - Cloud SQL as highly available (twice zonal) with SSD storage.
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

// rate is a us-central1 (else global, else US) rate.
func rate(key string) (float64, bool) {
	for _, region := range []string{"us-central1", "global", "us"} {
		if r, ok := table.Get(key, region); ok {
			return r.Price, true
		}
	}
	return 0, false
}

// machineHour prices one hour of a machine type ("e2-standard-4", "n2-custom-8-32768",
// ".../machineTypes/c3-highmem-8"), high side. Custom types use their family's predefined rates:
// the region margin is far above the custom premium. ok is false for a type it can't price.
func machineHour(mt string) (float64, bool) {
	if i := strings.LastIndex(mt, "/"); i >= 0 {
		mt = mt[i+1:]
	}
	if p, ok := rate("gce.shared." + mt); ok {
		return p * regionMargin, true
	}
	parts := strings.Split(mt, "-")
	if len(parts) < 3 {
		return 0, false
	}
	core, ok1 := rate("gce." + parts[0] + ".core")
	ram, ok2 := rate("gce." + parts[0] + ".ram")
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
		cpu, gb = c, m/1024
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
	return (cpu*core + gb*ram) * regionMargin, true
}

// priced is a rate times regionMargin (or false).
func priced(key string, margin float64) (float64, bool) {
	p, ok := rate(key)
	return p * margin, ok
}
