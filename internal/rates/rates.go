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

// Services: Cloud Billing Catalog service ids. (Not yet checked against the live API: the
// generator has only run on saved samples. A wrong id fails the fetch; it can't misprice.)
var Services = map[string]string{"bigquery": "24E6-581D-38E5", "compute": "6F81-5844-456A"}

// Rules are the SKUs gcost needs. A key no SKU matches is left out, and commands needing it ask.
// Keys with no rule (typed in from a pricing page) are kept as they are when the table is rebuilt.
// The descriptions are as the Catalog is believed to name them; check the generator's "no SKU
// matched" list after the first real run.
var Rules = []Rule{
	{"bq.analysis", "bigquery", `^Analysis$`, "TiBy"},
	{"bq.storage.active-logical", "bigquery", `^Active Logical Storage$`, "GiBy.h"},
	{"bq.storage.long-term-logical", "bigquery", `^Long Term Logical Storage$`, "GiBy.h"},
	{"gce.e2.core", "compute", `^E2 Instance Core running in `, "h"},
	{"gce.e2.ram", "compute", `^E2 Instance Ram running in `, "GiBy.h"},
	{"gce.n2.core", "compute", `^N2 Instance Core running in `, "h"},
	{"gce.n2.ram", "compute", `^N2 Instance Ram running in `, "GiBy.h"},
	{"gce.n2d.core", "compute", `^N2D AMD Instance Core running in `, "h"},
	{"gce.n2d.ram", "compute", `^N2D AMD Instance Ram running in `, "GiBy.h"},
	{"gce.n1.core", "compute", `^N1 Predefined Instance Core running in `, "h"},
	{"gce.n1.ram", "compute", `^N1 Predefined Instance Ram running in `, "GiBy.h"},
	{"gce.n2.custom-core", "compute", `^N2 Custom Instance Core running in `, "h"},
	{"gce.n2.custom-ram", "compute", `^N2 Custom Instance Ram running in `, "GiBy.h"},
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

// FromCatalog builds a table from catalog files (by service name), and lists the keys no SKU
// matched.
func FromCatalog(files map[string]*catalog.File) (*Table, []string) {
	t := &Table{Note: "Built by go run ./tools/fetchprices -rates from the Cloud Billing Catalog API."}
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
			r := Rate{Key: rule.Key, Unit: s.Unit, SKU: s.ID, Source: f.Source + ", fetched " + f.Fetched, Effective: s.Effective}
			for i, tier := range s.Tiers {
				if tier.Price == 0 && i == 0 && len(s.Tiers) > 1 {
					r.Free = s.Tiers[1].Start
					continue
				}
				if r.Price == 0 {
					r.Price = tier.Price
				}
			}
			for _, reg := range s.Regions {
				r.Region = strings.ToLower(reg)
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

// Add appends rates and re-sorts.
func (t *Table) Add(rs []Rate) { t.Rates = append(t.Rates, rs...); t.sortIndex() }
