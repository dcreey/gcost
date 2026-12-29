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
// Scale multiplies the SKU's unit price when a logical resource comprises multiple SKU units
// (e.g. a regional Cloud Spanner node = 3 Read-Write Replicas); zero means 1.
type Rule struct {
	Key, Service, Match, Unit string
	Scale                     float64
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
	{"bq.analysis", "bigquery", `^Analysis( \([^)]+\))?$`, "TiBy", 0},
	{"bq.storage.active-logical", "bigquery", `^Active Logical Storage( \([^)]+\))?$`, "GiBy.h", 0},
	{"bq.storage.long-term-logical", "bigquery", `^Long Term Logical Storage( \([^)]+\))?$`, "GiBy.h", 0},
	// Compute Engine VMs
	{"gce.e2.core", "compute", `^E2 Instance Core running in `, "h", 0},
	{"gce.e2.ram", "compute", `^E2 Instance Ram running in `, "GiBy.h", 0},
	{"gce.n2.core", "compute", `^N2 Instance Core running in `, "h", 0},
	{"gce.n2.ram", "compute", `^N2 Instance Ram running in `, "GiBy.h", 0},
	{"gce.n2d.core", "compute", `^N2D AMD Instance Core running in `, "h", 0},
	{"gce.n2d.ram", "compute", `^N2D AMD Instance Ram running in `, "GiBy.h", 0},
	{"gce.n1.core", "compute", `^N1 Predefined Instance Core running in `, "h", 0},
	{"gce.n1.ram", "compute", `^N1 Predefined Instance Ram running in `, "GiBy.h", 0},
	{"gce.n4.core", "compute", `^N4 Instance Core running in `, "h", 0},
	{"gce.n4.ram", "compute", `^N4 Instance Ram running in `, "GiBy.h", 0},
	{"gce.t2d.core", "compute", `^T2D AMD Instance Core running in `, "h", 0},
	{"gce.t2d.ram", "compute", `^T2D AMD Instance Ram running in `, "GiBy.h", 0},
	{"gce.c3.core", "compute", `^C3 Instance Core running in `, "h", 0},
	{"gce.c3.ram", "compute", `^C3 Instance Ram running in `, "GiBy.h", 0},
	{"gce.c3d.core", "compute", `^C3D Instance Core running in `, "h", 0},
	{"gce.c3d.ram", "compute", `^C3D Instance Ram running in `, "GiBy.h", 0},
	{"gce.c4.core", "compute", `^C4 Instance Core running in `, "h", 0},
	{"gce.c4.ram", "compute", `^C4 Instance Ram running in `, "GiBy.h", 0},
	{"gce.f1-micro", "compute", `^Micro Instance with burstable CPU running in `, "h", 0},
	{"gce.g1-small", "compute", `^Small Instance with 1 VCPU running in `, "h", 0},
	{"gce.e2.custom-core", "compute", `^E2 Custom Instance Core running in `, "h", 0},
	{"gce.e2.custom-ram", "compute", `^E2 Custom Instance Ram running in `, "GiBy.h", 0},
	{"gce.n1.custom-core", "compute", `^Custom Instance Core running in `, "h", 0},
	{"gce.n1.custom-ram", "compute", `^Custom Instance Ram running in `, "GiBy.h", 0},
	{"gce.n2.custom-core", "compute", `^N2 Custom Instance Core running in `, "h", 0},
	{"gce.n2.custom-ram", "compute", `^N2 Custom Instance Ram running in `, "GiBy.h", 0},
	{"gce.n2d.custom-core", "compute", `^N2D AMD Custom Instance Core running in `, "h", 0},
	{"gce.n2d.custom-ram", "compute", `^N2D AMD Custom Instance Ram running in `, "GiBy.h", 0},
	// Compute Engine Disks
	{"gce.pd-standard", "compute", `^Storage PD Capacity`, "GiBy.mo", 0},
	{"gce.pd-balanced", "compute", `^Balanced PD Capacity`, "GiBy.mo", 0},
	{"gce.pd-ssd", "compute", `^SSD backed PD Capacity`, "GiBy.mo", 0},
	{"gce.local-ssd", "compute", `^SSD backed Local Storage($| in )`, "GiBy.mo", 0},
	// Compute Engine GPUs
	{"gce.gpu.nvidia-tesla-t4", "compute", `^Nvidia Tesla T4 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-tesla-p4", "compute", `^Nvidia Tesla P4 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-tesla-p100", "compute", `^Nvidia Tesla P100 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-tesla-v100", "compute", `^Nvidia Tesla V100 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-l4", "compute", `^Nvidia L4 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-tesla-a100", "compute", `^Nvidia Tesla A100 GPU running in `, "h", 0},
	{"gce.gpu.nvidia-a100-80gb", "compute", `^Nvidia Tesla A100 80GB GPU running in `, "h", 0},
	{"gce.gpu.nvidia-h100-80gb", "compute", `^Nvidia H100 80GB GPU running in `, "h", 0},
	// Cloud SQL (Enterprise)
	{"sql.enterprise.core", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - vCPU in `, "h", 0},
	{"sql.enterprise.core.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - vCPU in `, "h", 0},
	{"sql.enterprise.ram", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - RAM in `, "GiBy.h", 0},
	{"sql.enterprise.ram.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - RAM in `, "GiBy.h", 0},
	{"sql.ssd", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - Standard storage in `, "GiBy.mo", 0},
	{"sql.ssd.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - Standard storage in `, "GiBy.mo", 0},
	{"sql.hdd", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Zonal - Low cost storage in `, "GiBy.mo", 0},
	{"sql.hdd.ha", "sql", `^Cloud SQL for (PostgreSQL|MySQL): Regional - Low cost storage in `, "GiBy.mo", 0},
	// Memorystore for Redis
	{"redis.basic.m1", "redis", `^Redis Capacity Basic M1`, "GiBy.h", 0},
	{"redis.basic.m2", "redis", `^Redis Capacity Basic M2`, "GiBy.h", 0},
	{"redis.basic.m3", "redis", `^Redis Capacity Basic M3`, "GiBy.h", 0},
	{"redis.basic.m4", "redis", `^Redis Capacity Basic M4`, "GiBy.h", 0},
	{"redis.basic.m5", "redis", `^Redis Capacity Basic M5`, "GiBy.h", 0},
	{"redis.standard.m1", "redis", `^Redis Capacity Standard M1`, "GiBy.h", 0},
	{"redis.standard.m2", "redis", `^Redis Capacity Standard M2`, "GiBy.h", 0},
	{"redis.standard.m3", "redis", `^Redis Capacity Standard M3`, "GiBy.h", 0},
	{"redis.standard.m4", "redis", `^Redis Capacity Standard M4`, "GiBy.h", 0},
	{"redis.standard.m5", "redis", `^Redis Capacity Standard M5`, "GiBy.h", 0},
	// Cloud Spanner (each regional node is billed as 3 Read-Write Replicas in the Catalog)
	{"spanner.node.standard", "spanner", `^Read-Write Replica for Standard Edition in `, "h", 3},
	{"spanner.node.enterprise", "spanner", `^Read-Write Replica for Enterprise Edition in `, "h", 3},
	{"spanner.node.enterprise-plus", "spanner", `^Read-Write Replica for Enterprise Plus Edition in `, "h", 3},
}

// Keep returns old's rates whose key has no rule, that no SKU matched this time, or that are
// page-verified multi-region Spanner configs (which are composites of replicas across regions
// and have no single regional Catalog SKU).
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
		if !ruled[r.Key] || (r.Key == "spanner.node.enterprise-plus" && r.SKU == "" && (!strings.Contains(r.Region, "-") || r.Region == "nam-eur-asia1")) {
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
			unitMatch := s.Unit == rule.Unit || (rule.Unit == "GiBy.h" && s.Unit == "GiBy.mo")
			if !re.MatchString(s.Description) || !unitMatch || len(s.Tiers) == 0 {
				continue
			}
			unit := s.Unit
			div := 1.0
			if unit == "GiBy.mo" {
				unit = "GiBy.h"
				div = hoursPerMonth
			}
			scale := rule.Scale
			if scale == 0 {
				scale = 1
			}
			r := Rate{Key: rule.Key, Unit: unit, SKU: s.ID, Source: f.Source + ", fetched " + f.Fetched, Effective: s.Effective}
			for i, tier := range s.Tiers {
				if tier.Price == 0 && i == 0 && len(s.Tiers) > 1 {
					r.Free = s.Tiers[1].Start * div
					continue
				}
				if r.Price == 0 {
					r.Price = (tier.Price / div) * scale
				}
			}
			// Never emit a $0 placeholder SKU (e.g. a GPU listed at $0 in a region where it
			// isn't offered): omitting it makes gcost ask rather than price it as free.
			if r.Price <= 0 {
				continue
			}
			addRegion := func(reg string) {
				r.Region = reg
				kr := r.Key + "\x00" + r.Region
				if seen[kr] {
					return
				}
				seen[kr] = true
				t.Rates = append(t.Rates, r)
				n++
			}
			for _, reg := range s.Regions {
				rl := strings.ToLower(reg)
				addRegion(rl)
				if rule.Service == "bigquery" && rl == "europe" {
					addRegion("eu")
				}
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
