// Package catalog fetches Cloud Storage prices from the Cloud Billing Catalog API
// (free to call) and stores them as a small JSON file that gcost embeds.
package catalog

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/realbin"
)

// StorageServiceID is Cloud Storage's service id in the Cloud Billing Catalog API.
const StorageServiceID = "95FF-2EF5-5EA1"

// PublishedURL is the copy of data/prices.json on the repo's main branch,
// refreshed weekly by .github/workflows/prices.yml. Used when there is no gcloud login.
const PublishedURL = "https://raw.githubusercontent.com/dcreey/gcost/main/data/prices.json"

// Tier is one step of a tiered rate: from Start units on, each unit costs Price (USD).
type Tier struct {
	Start float64 `json:"start"`
	Price float64 `json:"price"`
}

// SKU is one priced item, trimmed to what gcost uses.
type SKU struct {
	ID            string   `json:"id"`
	Description   string   `json:"description"`
	ResourceGroup string   `json:"resourceGroup"`
	Regions       []string `json:"regions"`
	Unit          string   `json:"unit"` // usageUnit: count, GiBy, GiBy.mo, GiBy.d, GiBy.h
	Tiers         []Tier   `json:"tiers"`
	Effective     string   `json:"effective"`
}

// File is data/prices.json.
type File struct {
	Source   string `json:"source"`
	Service  string `json:"service"`
	Currency string `json:"currency"`
	Fetched  string `json:"fetched"`
	SKUs     []SKU  `json:"skus"`
}

// FetchedTime parses Fetched; zero time if missing.
func (f *File) FetchedTime() time.Time {
	t, _ := time.Parse(time.RFC3339, f.Fetched)
	return t
}

// Parse reads a prices file.
func Parse(b []byte) (*File, error) {
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("prices file: %w", err)
	}
	if len(f.SKUs) == 0 {
		return nil, fmt.Errorf("prices file has no SKUs")
	}
	return &f, nil
}

// Marshal writes a prices file with stable ordering, so weekly diffs show only real changes.
func Marshal(f *File) ([]byte, error) {
	sort.Slice(f.SKUs, func(i, j int) bool { return f.SKUs[i].ID < f.SKUs[j].ID })
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// raw API shapes
type money struct {
	Units string `json:"units"`
	Nanos int64  `json:"nanos"`
}
type apiSKU struct {
	SkuID       string `json:"skuId"`
	Description string `json:"description"`
	Category    struct {
		ResourceGroup string `json:"resourceGroup"`
		UsageType     string `json:"usageType"`
	} `json:"category"`
	ServiceRegions []string `json:"serviceRegions"`
	PricingInfo    []struct {
		EffectiveTime     string `json:"effectiveTime"`
		PricingExpression struct {
			UsageUnit   string `json:"usageUnit"`
			TieredRates []struct {
				StartUsageAmount float64 `json:"startUsageAmount"`
				UnitPrice        money   `json:"unitPrice"`
			} `json:"tieredRates"`
		} `json:"pricingExpression"`
	} `json:"pricingInfo"`
}
type apiPage struct {
	SKUs          []apiSKU `json:"skus"`
	NextPageToken string   `json:"nextPageToken"`
}

func (m money) usd() float64 {
	var u float64
	fmt.Sscan(m.Units, &u)
	return u + float64(m.Nanos)/1e9
}

// Convert turns API pages into a File. Only on-demand SKUs are kept (commitments are not gcost's business).
func Convert(pages []apiPage, fetched time.Time) *File {
	f := &File{
		Source:   "Cloud Billing Catalog API v1, services/" + StorageServiceID + "/skus (currencyCode=USD)",
		Service:  "Cloud Storage",
		Currency: "USD",
		Fetched:  fetched.UTC().Format(time.RFC3339),
	}
	for _, p := range pages {
		for _, s := range p.SKUs {
			if s.Category.UsageType != "" && s.Category.UsageType != "OnDemand" {
				continue
			}
			if len(s.PricingInfo) == 0 {
				continue
			}
			pi := s.PricingInfo[0]
			out := SKU{
				ID: s.SkuID, Description: s.Description, ResourceGroup: s.Category.ResourceGroup,
				Regions: s.ServiceRegions, Unit: pi.PricingExpression.UsageUnit, Effective: pi.EffectiveTime,
			}
			for _, t := range pi.PricingExpression.TieredRates {
				out.Tiers = append(out.Tiers, Tier{Start: t.StartUsageAmount, Price: t.UnitPrice.usd()})
			}
			f.SKUs = append(f.SKUs, out)
		}
	}
	return f
}

// Token returns a gcloud access token. `gcloud auth print-access-token` is free: it calls no billed API.
func Token() (string, error) {
	out, err := realbin.Run("gcloud", "auth", "print-access-token") // never gcost's own wrapper
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// FetchAPI pages through the Catalog API for Cloud Storage. The Catalog API is free to call.
func FetchAPI(client *http.Client, base, token string) (*File, error) {
	return FetchService(client, base, token, StorageServiceID, 100)
}

// FetchService pages through one service's SKUs, refusing an answer with fewer than min.
func FetchService(client *http.Client, base, token, service string, min int) (*File, error) {
	if base == "" {
		base = "https://cloudbilling.googleapis.com"
	}
	var pages []apiPage
	pageToken := ""
	for i := 0; i < 50; i++ { // ceiling: the service has ~1,300 SKUs, one or two pages
		q := url.Values{"pageSize": {"5000"}, "currencyCode": {"USD"}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		req, err := http.NewRequest("GET", base+"/v1/services/"+service+"/skus?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if qp := strings.TrimSpace(os.Getenv("GCOST_QUOTA_PROJECT")); qp != "" {
			req.Header.Set("X-Goog-User-Project", qp)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("catalog API: HTTP %d: %.300s", resp.StatusCode, body)
		}
		var p apiPage
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, fmt.Errorf("catalog API: %w", err)
		}
		pages = append(pages, p)
		if p.NextPageToken == "" {
			f := Convert(pages, time.Now())
			f.Source = strings.Replace(f.Source, StorageServiceID, service, 1)
			if len(f.SKUs) < min {
				return nil, fmt.Errorf("catalog API returned only %d SKUs; refusing to use it", len(f.SKUs))
			}
			return f, nil
		}
		pageToken = p.NextPageToken
	}
	return nil, fmt.Errorf("catalog API: too many pages")
}

// FetchPublished downloads the repo's published prices file.
func FetchPublished(client *http.Client, u string) (*File, error) {
	resp, err := client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// WriteFile writes f atomically.
func WriteFile(path string, f *File) error {
	b, err := Marshal(f)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sameSKU(a, b SKU) bool {
	if a.Description != b.Description || a.Unit != b.Unit || a.ResourceGroup != b.ResourceGroup ||
		strings.Join(a.Regions, ",") != strings.Join(b.Regions, ",") || len(a.Tiers) != len(b.Tiers) {
		return false
	}
	for i := range a.Tiers {
		if a.Tiers[i] != b.Tiers[i] {
			return false
		}
	}
	return true
}

// CarryForward copies prev's effective times onto unchanged SKUs in next and
// reports whether anything (a price, a SKU added or removed) changed.
func CarryForward(prev, next *File) bool {
	old := map[string]SKU{}
	for _, s := range prev.SKUs {
		old[s.ID] = s
	}
	changed := len(prev.SKUs) != len(next.SKUs)
	for i, s := range next.SKUs {
		o, ok := old[s.ID]
		if ok && sameSKU(o, s) {
			next.SKUs[i].Effective = o.Effective
		} else {
			changed = true
		}
	}
	return changed
}

var jsonUnmarshal = json.Unmarshal
