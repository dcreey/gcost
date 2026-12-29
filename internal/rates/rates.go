// Package rates is gcost's price table for everything beyond Cloud Storage requests: BigQuery,
// and the resources gcloud commands create. gcost, the hook, the MCP server and the kill switch
// all read it, so their prices can't drift apart.
//
// data/rates.json holds one row per (key, region). `go run ./tools/fetchprices -rates` rebuilds it
// from the free Cloud Billing Catalog API, keeping only SKUs that match Rules. A key with no row
// for a region has no price: gcost then asks rather than guess.
package rates

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
)

// Rate is one price.
type Rate struct {
	Key       string  `json:"key"`
	Region    string  `json:"region"`         // lower case: "us", "eu", "us-central1", or "global"
	Unit      string  `json:"unit"`           // the catalog's usage unit: TiBy, GiBy.h, h, ...
	Price     float64 `json:"price"`          // per unit, after any free tier
	Free      float64 `json:"free,omitempty"` // units free each month, in Unit (10 GiB-months = 7300 GiBy.h)
	SKU       string  `json:"sku,omitempty"`
	Source    string  `json:"source"`
	Effective string  `json:"effective"`
}

// Table is data/rates.json.
type Table struct {
	Note  string `json:"note"`
	Rates []Rate `json:"rates"`
	by    map[string]Rate
}

// Rule maps catalog SKUs to a key. Match is a regular expression on the SKU's description.
type Rule struct {
	Key, Service, Match, Unit string
}

// Services: Cloud Billing Catalog service ids. (Checked against Google Cloud Billing Catalog
// definitions; the generator has only run on saved samples. A wrong id fails the fetch; it can't
// misprice.)
var Services = map[string]string{
	"bigquery": "24E6-581D-38E5",
	"compute":  "6F81-5844-456A",
	"sql":      "9662-B51E-5089",
	"redis":    "5AF5-2C11-D467",
	"spanner":  "CC63-0873-48FD",
}

// Rules are the SKUs gcost needs. A key no SKU matches is left out, and commands needing it ask.
// Keys with no rule (typed in from a pricing page) are kept as they are when the table is rebuilt.
// The descriptions are as the Catalog is believed to name them; check the generator's "no SKU
// matched" list after the first real run.
var Rules = []Rule{
	// BigQuery
	{"bq.analysis", "bigquery", `^Analysis$`, "TiBy"},
	{"bq.storage.active-logical", "bigquery", `^Active Logical Storage$`, "GiBy.h"},
	{"bq.storage.long-term-logical", "bigquery", `^Long Term Logical Storage$`, "GiBy.h"},
	// Compute Engine VMs
	{"gce.e2.core", "compute", `^E2 Instance Core running in `, "h"},
	{"gce.e2.ram", "compute", `^E2 Instance Ram running in `, "GiBy.h"},
	{"gce.n2.core", "compute", `^N2 Instance Core running in `, "h"},
	{"gce.n2.ram", "compute", `^N2 Instance Ram running in `, "GiBy.h"},
	{"gce.n2d.core", "compute", `^N2D AMD Instance Core running in `, "h"},
	{"gce.n2d.ram", "compute", `^N2D AMD Instance Ram running in `, "GiBy.h"},
	{"gce.n1.core", "compute", `^N1 Predefined Instance Core running in `, "h"},
	{"gce.n1.ram", "compute", `^N1 Predefined Instance Ram running in `, "GiBy.h"},
	{"gce.t2d.core", "compute", `^T2D AMD Instance Core running in `, "h"},
	{"gce.t2d.ram", "compute", `^T2D AMD Instance Ram running in `, "GiBy.h"},
	{"gce.c3.core", "compute", `^C3 Instance Core running in `, "h"},
	{"gce.c3.ram", "compute", `^C3 Instance Ram running in `, "GiBy.h"},
	{"gce.c3d.core", "compute", `^C3D Instance Core running in `, "h"},
	{"gce.c3d.ram", "compute", `^C3D Instance Ram running in `, "GiBy.h"},
	{"gce.c4.core", "compute", `^C4 Instance Core running in `, "h"},
	{"gce.c4.ram", "compute", `^C4 Instance Ram running in `, "GiBy.h"},
	{"gce.e2.custom-core", "compute", `^E2 Custom Instance Core running in `, "h"},
	{"gce.e2.custom-ram", "compute", `^E2 Custom Instance Ram running in `, "GiBy.h"},
	{"gce.n1.custom-core", "compute", `^Custom Instance Core running in `, "h"},
	{"gce.n1.custom-ram", "compute", `^Custom Instance Ram running in `, "GiBy.h"},
	{"gce.n2.custom-core", "compute", `^N2 Custom Instance Core running in `, "h"},
	{"gce.n2.custom-ram", "compute", `^N2 Custom Instance Ram running in `, "GiBy.h"},
	{"gce.n2d.custom-core", "compute", `^N2D AMD Custom Instance Core running in `, "h"},
	{"gce.n2d.custom-ram", "compute", `^N2D AMD Custom Instance Ram running in `, "GiBy.h"},
	// Compute Engine Disks
	{"gce.pd-standard", "compute", `^Storage PD Capacity`, "GiBy.mo"},
	{"gce.pd-balanced", "compute", `^Balanced PD Capacity`, "GiBy.mo"},
	{"gce.pd-ssd", "compute", `^SSD backed PD Capacity`, "GiBy.mo"},
	{"gce.local-ssd", "compute", `^SSD backed Local Storage running in `, "GiBy.mo"},
	// Compute Engine GPUs
	{"gce.gpu.nvidia-tesla-t4", "compute", `^Nvidia Tesla T4 GPU running in `, "h"},
	{"gce.gpu.nvidia-tesla-p4", "compute", `^Nvidia Tesla P4 GPU running in `, "h"},
	{"gce.gpu.nvidia-tesla-p100", "compute", `^Nvidia Tesla P100 GPU running in `, "h"},
	{"gce.gpu.nvidia-tesla-v100", "compute", `^Nvidia Tesla V100 GPU running in `, "h"},
	{"gce.gpu.nvidia-l4", "compute", `^Nvidia L4 GPU running in `, "h"},
	{"gce.gpu.nvidia-tesla-a100", "compute", `^Nvidia Tesla A100 GPU running in `, "h"},
	{"gce.gpu.nvidia-a100-80gb", "compute", `^Nvidia Tesla A100 80GB GPU running in `, "h"},
	{"gce.gpu.nvidia-h100-80gb", "compute", `^Nvidia H100 80GB GPU running in `, "h"},
	// Cloud SQL (Enterprise)
	{"sql.enterprise.core", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - vCPU in `, "h"},
	{"sql.enterprise.core.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - vCPU in `, "h"},
	{"sql.enterprise.ram", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - RAM in `, "GiBy.h"},
	{"sql.enterprise.ram.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - RAM in `, "GiBy.h"},
	{"sql.ssd", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - Standard storage in `, "GiBy.mo"},
	{"sql.ssd.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - Standard storage in `, "GiBy.mo"},
	{"sql.hdd", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - Low cost storage in `, "GiBy.mo"},
	{"sql.hdd.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - Low cost storage in `, "GiBy.mo"},
	// Memorystore for Redis
	{"redis.basic.m1", "redis", `^Redis Capacity Basic M1`, "GiBy.h"},
	{"redis.basic.m2", "redis", `^Redis Capacity Basic M2`, "GiBy.h"},
	{"redis.basic.m3", "redis", `^Redis Capacity Basic M3`, "GiBy.h"},
	{"redis.basic.m4", "redis", `^Redis Capacity Basic M4`, "GiBy.h"},
	{"redis.basic.m5", "redis", `^Redis Capacity Basic M5`, "GiBy.h"},
	{"redis.standard.m1", "redis", `^Redis Capacity Standard M1`, "GiBy.h"},
	{"redis.standard.m2", "redis", `^Redis Capacity Standard M2`, "GiBy.h"},
	{"redis.standard.m3", "redis", `^Redis Capacity Standard M3`, "GiBy.h"},
	{"redis.standard.m4", "redis", `^Redis Capacity Standard M4`, "GiBy.h"},
	{"redis.standard.m5", "redis", `^Redis Capacity Standard M5`, "GiBy.h"},
	// Cloud Spanner
	{"spanner.node.standard", "spanner", `^Standard Edition Regional Compute Capacity`, "h"},
	{"spanner.node.enterprise", "spanner", `^Enterprise Edition Regional Compute Capacity`, "h"},
	{"spanner.node.enterprise-plus", "spanner", `^Enterprise Plus Edition (Regional|Multi-Region) Compute Capacity`, "h"},
}

// Keep returns old's rates whose key has no rule, or that no SKU matched this time: prices typed
// in from a page survive a rebuild (each still names its source and date).
func Keep(old *Table, missing []string) []Rate {
	ruled := map[string]bool{}
	for _, r := range Rules {
		ruled[r.Key] = true
	}
	for _, k := range missing {
		ruled[k] = false
	}
	var out []Rate
	for _, r := range old.Rates {
		if !ruled[r.Key] {
			out = append(out, r)
		}
	}
	return out
}

// Load reads the embedded table.
func Load() (*Table, error) { return Parse(data.Rates) }

// Parse reads a table.
func Parse(b []byte) (*Table, error) {
	var t Table
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("rates: %w", err)
	}
	t.index()
	return &t, nil
}

func (t *Table) index() {
	t.by = map[string]Rate{}
	for _, r := range t.Rates {
		t.by[r.Key+"\x00"+r.Region] = r
	}
}

// Get returns the rate for key in region (lower-cased), or false: no price known there.
func (t *Table) Get(key, region string) (Rate, bool) {
	r, ok := t.by[key+"\x00"+strings.ToLower(region)]
	return r, ok
}

// Regions returns the sorted list of regions in t that have a rate for key.
func (t *Table) Regions(key string) []string {
	var out []string
	for _, r := range t.Rates {
		if r.Key == key {
			out = append(out, r.Region)
		}
	}
	sort.Strings(out)
	return out
}

const hoursPerMonth = 730.0

// FromCatalog builds a table from catalog files (by service name), and lists the keys no SKU
// matched. Monthly disk/storage SKUs (GiBy.mo) are normalized to GiBy.h (price / 730) so every
// resource rate uses per-hour units consistently.
func FromCatalog(files map[string]*catalog.File) (*Table, []string) {
	t := &Table{Note: "Built by go run ./tools/fetchprices -rates from the Cloud Billing Catalog API."}
	seen := map[string]bool{}
	var missing []string
	for _, rule := range Rules {
		re := regexp.MustCompile(rule.Match)
		n := 0
		f := files[rule.Service]
		if f == nil {
			missing = append(missing, rule.Key)
			continue
		}
		for _, s := range f.SKUs {
			if !re.MatchString(s.Description) || s.Unit != rule.Unit || len(s.Tiers) == 0 {
				continue
			}
			unit := s.Unit
			div := 1.0
			if unit == "GiBy.mo" {
				unit = "GiBy.h"
				div = hoursPerMonth
			}
			r := Rate{Key: rule.Key, Unit: unit, SKU: s.ID, Source: f.Source + ", fetched " + f.Fetched, Effective: s.Effective}
			for i, tier := range s.Tiers {
				if tier.Price == 0 && i == 0 && len(s.Tiers) > 1 {
					r.Free = s.Tiers[1].Start * div
					continue
				}
				if r.Price == 0 {
					r.Price = tier.Price / div
				}
			}
			for _, reg := range s.Regions {
				r.Region = strings.ToLower(reg)
				kr := r.Key + "\x00" + r.Region
				if seen[kr] {
					continue
				}
				seen[kr] = true
				t.Rates = append(t.Rates, r)
				n++
			}
		}
		if n == 0 {
			missing = append(missing, rule.Key)
		}
	}
	t.sortIndex()
	return t, missing
}

func (t *Table) sortIndex() {
	sort.Slice(t.Rates, func(i, j int) bool {
		a, b := t.Rates[i], t.Rates[j]
		return a.Key < b.Key || a.Key == b.Key && a.Region < b.Region
	})
	t.index()
}

// Add merges rates into t (replacing any existing row with the same key and region) and re-sorts.
func (t *Table) Add(rs []Rate) {
	if t.by == nil {
		t.index()
	}
	for _, r := range rs {
		r.Region = strings.ToLower(r.Region)
		t.by[r.Key+"\x00"+r.Region] = r
	}
	t.Rates = t.Rates[:0]
	for _, r := range t.by {
		t.Rates = append(t.Rates, r)
	}
	t.sortIndex()
}
