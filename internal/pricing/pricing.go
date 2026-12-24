// Package pricing looks up Cloud Storage rates in a catalog.File.
//
// Units: the catalog prices data in GiB (2^30 bytes); gcost converts bytes to GiB
// at the end. Free-tier (zero-priced leading) tiers are reported separately and never
// subtracted: gcost can't see how much of the free tier this month has already used.
package pricing

import (
	"fmt"
	"sort"
	"strings"

	"github.com/dcreey/gcost/internal/catalog"
)

// GiB is the catalog's data unit.
const GiB = 1 << 30

// Prices wraps a catalog file with lookups.
type Prices struct {
	File *catalog.File
	byID map[string]catalog.SKU
}

// New indexes a catalog file.
func New(f *catalog.File) *Prices {
	p := &Prices{File: f, byID: map[string]catalog.SKU{}}
	for _, s := range f.SKUs {
		p.byID[s.ID] = s
	}
	return p
}

// Rate is one SKU's price for gcost's purposes.
type Rate struct {
	SKU         string         `json:"sku"`
	Description string         `json:"description"`
	Unit        string         `json:"unit"`
	Price       float64        `json:"price"`               // marginal price per unit once any free tier is used up
	FreeUnits   float64        `json:"freeUnits,omitempty"` // units per month that are free (catalog's zero-priced first tier)
	Tiers       []catalog.Tier `json:"-"`
	Effective   string         `json:"effective"`
}

func rateOf(s catalog.SKU) Rate {
	r := Rate{SKU: s.ID, Description: s.Description, Unit: s.Unit, Effective: s.Effective}
	for _, t := range s.Tiers {
		if t.Price == 0 && len(r.Tiers) == 0 {
			r.FreeUnits = nextStart(s.Tiers, t.Start)
			continue
		}
		r.Tiers = append(r.Tiers, t)
	}
	if len(r.Tiers) > 0 {
		r.Price = r.Tiers[0].Price
		// Count the paid tiers from zero: the free tier is assumed used up.
		shift := r.Tiers[0].Start
		for i := range r.Tiers {
			r.Tiers[i].Start -= shift
		}
	}
	return r
}

func nextStart(ts []catalog.Tier, after float64) float64 {
	for _, t := range ts {
		if t.Start > after {
			return t.Start
		}
	}
	return 0
}

// Charge prices amount units through the rate's paid tiers.
func (r Rate) Charge(amount float64) float64 {
	if len(r.Tiers) <= 1 {
		return amount * r.Price
	}
	total := 0.0
	for i, t := range r.Tiers {
		end := amount
		if i+1 < len(r.Tiers) && r.Tiers[i+1].Start < end {
			end = r.Tiers[i+1].Start
		}
		if end > t.Start {
			total += (end - t.Start) * t.Price
		}
	}
	return total
}

// Location is a bucket location as the catalog names it.
type Location struct {
	Name string // catalog region: us-central1, nam4, us, europe, asia
	Type string // region, dual-region, multi-region
}

var multiRegions = map[string]string{"us": "us", "eu": "europe", "europe": "europe", "asia": "asia"}
var dualRegions = map[string]bool{"nam4": true, "eur4": true, "eur5": true, "eur7": true, "eur8": true, "asia1": true}

// ParseLocation normalizes a bucket's location ("US-CENTRAL1", "EU", "NAM4").
// locType may be empty; it is inferred from the name.
func ParseLocation(name, locType string) Location {
	n := strings.ToLower(strings.TrimSpace(name))
	t := strings.ToLower(strings.TrimSpace(locType))
	if m, ok := multiRegions[n]; ok {
		return Location{Name: m, Type: "multi-region"}
	}
	if dualRegions[n] {
		return Location{Name: n, Type: "dual-region"}
	}
	if t == "" {
		t = "region"
	}
	return Location{Name: n, Type: t}
}

// ClassName maps an API storage class to the catalog's words.
func ClassName(class string) (string, error) {
	switch strings.ToUpper(class) {
	case "STANDARD", "MULTI_REGIONAL", "REGIONAL", "":
		return "Standard", nil
	case "NEARLINE":
		return "Nearline", nil
	case "COLDLINE":
		return "Coldline", nil
	case "ARCHIVE":
		return "Archive", nil
	case "DURABLE_REDUCED_AVAILABILITY", "DRA":
		return "Durable Reduced Availability", nil
	}
	return "", fmt.Errorf("unknown storage class %q", class)
}

// NormalizeClass returns the API name of a class (STANDARD, NEARLINE, COLDLINE, ARCHIVE).
func NormalizeClass(class string) string {
	c := strings.ToUpper(strings.TrimSpace(class))
	switch c {
	case "", "MULTI_REGIONAL", "REGIONAL":
		return "STANDARD"
	case "DRA":
		return "DURABLE_REDUCED_AVAILABILITY"
	}
	return c
}

func (p *Prices) find(match func(catalog.SKU) bool) (Rate, bool) {
	var hits []catalog.SKU
	for _, s := range p.File.SKUs {
		if match(s) {
			hits = append(hits, s)
		}
	}
	if len(hits) == 0 {
		return Rate{}, false
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].ID < hits[j].ID })
	return rateOf(hits[0]), true
}

// Op returns the price of one Class A or Class B operation.
// Operation SKUs are global; the location type and class are in the description,
// e.g. "Regional Archive Class A Operations", "Dual-Region HNS Standard Class B Operations".
func (p *Prices) Op(loc Location, class, opClass string, hns, autoclass bool) (Rate, error) {
	cn, err := ClassName(class)
	if err != nil {
		return Rate{}, err
	}
	prefix := map[string]string{"region": "Regional", "dual-region": "Dual-Region", "multi-region": "Multi-Region"}[loc.Type]
	if prefix == "" {
		return Rate{}, fmt.Errorf("unknown location type %q", loc.Type)
	}
	mid := cn
	switch {
	case autoclass:
		mid = "Autoclass Standard" // Autoclass buckets: operations always at the Standard rate
	case hns:
		mid = "HNS " + cn
	}
	want := fmt.Sprintf("%s %s Class %s Operations", prefix, mid, strings.ToUpper(opClass))
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want && s.Unit == "count" }); ok {
		return r, nil
	}
	return Rate{}, fmt.Errorf("no SKU %q in the price file", want)
}

func storageMatch(s catalog.SKU, loc Location, cn string, early bool) bool {
	d := s.Description
	if !strings.HasPrefix(d, cn+" Storage ") || strings.Contains(d, "Autoclass") || !contains(s.Regions, loc.Name) {
		return false
	}
	if strings.Contains(d, "(Early Delete)") != early {
		return false
	}
	dual, multi := strings.Contains(d, "Dual-region"), strings.Contains(d, "Multi-region")
	switch loc.Type {
	case "dual-region":
		return dual
	case "multi-region":
		return multi
	default:
		return !dual && !multi
	}
}

// Storage returns the at-rest price per GiB-month.
func (p *Prices) Storage(loc Location, class string) (Rate, error) {
	cn, err := ClassName(class)
	if err != nil {
		return Rate{}, err
	}
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Unit == "GiBy.mo" && storageMatch(s, loc, cn, false) }); ok {
		return r, nil
	}
	return Rate{}, fmt.Errorf("no %s storage SKU for %s (%s)", cn, loc.Name, loc.Type)
}

// EarlyDelete returns the early-delete price per GiB-day (the catalog's "(Early Delete)" SKUs).
func (p *Prices) EarlyDelete(loc Location, class string) (Rate, error) {
	cn, err := ClassName(class)
	if err != nil {
		return Rate{}, err
	}
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Unit == "GiBy.d" && storageMatch(s, loc, cn, true) }); ok {
		return r, nil
	}
	// Fall back to the monthly rate spread over an average month.
	st, err := p.Storage(loc, class)
	if err != nil {
		return Rate{}, err
	}
	st.Price = st.Price * 12 / 365
	st.Unit = "GiBy.d"
	st.Description += " (per day, derived)"
	st.Tiers = nil
	return st, nil
}

// Retrieval returns the per-GiB retrieval fee, or a zero Rate for Standard.
func (p *Prices) Retrieval(class string) (Rate, error) {
	cn, err := ClassName(class)
	if err != nil {
		return Rate{}, err
	}
	if cn == "Standard" {
		return Rate{Description: "Standard has no retrieval fee", Unit: "GiBy"}, nil
	}
	want := cn + " Data Retrieval"
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want }); ok {
		return r, nil
	}
	return Rate{}, fmt.Errorf("no SKU %q", want)
}

// Egress destinations for downloads to the internet.
var egressSKU = map[string]string{
	"worldwide": "Download Worldwide Destinations (excluding Asia & Australia)",
	"apac":      "Download APAC",
	"china":     "Download China",
	"australia": "Download Australia",
}

// InternetEgress returns the tiered per-GiB price of downloading to the internet.
func (p *Prices) InternetEgress(dest string) (Rate, error) {
	want, ok := egressSKU[dest]
	if !ok {
		return Rate{}, fmt.Errorf("unknown egress destination %q (worldwide, apac, china, australia)", dest)
	}
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want }); ok {
		return r, nil
	}
	return Rate{}, fmt.Errorf("no SKU %q", want)
}

// Continent groups locations the way the catalog's data-transfer SKUs do.
func Continent(loc string) string {
	l := strings.ToLower(loc)
	switch {
	case l == "asia-southeast2":
		return "Indonesia"
	case l == "us" || l == "nam4" || strings.HasPrefix(l, "us-") || strings.HasPrefix(l, "northamerica-"):
		return "Northern America"
	case l == "europe" || l == "eu" || strings.HasPrefix(l, "eur") || strings.HasPrefix(l, "europe-"):
		return "Europe"
	case l == "asia" || l == "asia1" || strings.HasPrefix(l, "asia-"):
		return "Asia"
	case strings.HasPrefix(l, "australia-"):
		return "Oceania"
	case strings.HasPrefix(l, "southamerica-"):
		return "Latin America"
	case strings.HasPrefix(l, "me-"):
		return "Middle East"
	case strings.HasPrefix(l, "africa-"):
		return "Africa"
	}
	return ""
}

// Transfer returns the per-GiB price of moving data between two bucket locations
// inside Google Cloud, or a zero Rate when both are the same location (free).
func (p *Prices) Transfer(from, to Location) (Rate, error) {
	if from.Name == to.Name {
		return Rate{Description: "same location: free", Unit: "GiBy"}, nil
	}
	a, b := Continent(from.Name), Continent(to.Name)
	if a == "" || b == "" {
		return Rate{}, fmt.Errorf("unknown continent for %s or %s", from.Name, to.Name)
	}
	if a == b {
		kind := "Inter Region"
		if from.Type == "multi-region" || to.Type == "multi-region" {
			kind = "Multi-region"
		}
		want := fmt.Sprintf("Network Data Transfer GCP %s within %s", kind, a)
		if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want }); ok {
			return r, nil
		}
		return Rate{}, fmt.Errorf("no SKU %q", want)
	}
	names := func(c string) []string {
		if c == "Northern America" {
			return []string{"Northern America", "North America"}
		}
		return []string{c}
	}
	for _, x := range names(a) {
		for _, y := range names(b) {
			for _, want := range []string{
				fmt.Sprintf("GCP Storage Data Transfer between %s and %s", x, y),
				fmt.Sprintf("GCP Storage Data Transfer between %s and %s", y, x),
			} {
				if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want }); ok {
					return r, nil
				}
			}
		}
	}
	return Rate{}, fmt.Errorf("no data-transfer SKU between %s and %s", a, b)
}

// Replication returns the per-GiB inter-region replication price for writes to a
// dual- or multi-region bucket, or a zero Rate for a single region.
func (p *Prices) Replication(loc Location, turbo bool) (Rate, error) {
	if loc.Type == "region" {
		return Rate{Description: "single region: no replication", Unit: "GiBy"}, nil
	}
	c := Continent(loc.Name)
	want := "Network Data Transfer GCP Replication within " + c
	if turbo {
		want = "Networking Traffic GCP Turbo Replication within " + c
	}
	if r, ok := p.find(func(s catalog.SKU) bool { return s.Description == want }); ok {
		return r, nil
	}
	return Rate{}, fmt.Errorf("no SKU %q", want)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
