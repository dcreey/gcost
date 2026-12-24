package catalog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const page1 = `{"skus":[{"skuId":"B","description":"Regional Archive Class A Operations","category":{"resourceGroup":"ArchiveOps","usageType":"OnDemand"},"serviceRegions":["global"],"pricingInfo":[{"effectiveTime":"2026-12-24T08:00:00Z","pricingExpression":{"usageUnit":"count","tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":50000}}]}}]},
{"skuId":"C","description":"Commit","category":{"usageType":"Commit1Yr"},"pricingInfo":[{}]}],"nextPageToken":"p2"}`
const page2 = `{"skus":[{"skuId":"A","description":"Download Worldwide","category":{"resourceGroup":"PremiumInternetEgress","usageType":"OnDemand"},"serviceRegions":["global"],"pricingInfo":[{"effectiveTime":"2026-12-24T08:00:00Z","pricingExpression":{"usageUnit":"GiBy","tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":0}},{"startUsageAmount":100,"unitPrice":{"units":"0","nanos":120000000}},{"startUsageAmount":1024,"unitPrice":{"units":"1","nanos":0}}]}}]}]}`

func TestFetchAPIPagesConvertsAndSorts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || !strings.Contains(r.URL.Path, StorageServiceID) {
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Get("pageToken") == "p2" {
			w.Write([]byte(page2))
			return
		}
		w.Write([]byte(page1))
	}))
	defer srv.Close()
	_, err := FetchAPI(srv.Client(), srv.URL, "test-token")
	if err == nil || !strings.Contains(err.Error(), "only 2 SKUs") {
		t.Fatalf("a tiny catalog must be refused, got %v", err)
	}
	f := Convert([]apiPage{mustPage(t, page1), mustPage(t, page2)}, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
	if len(f.SKUs) != 2 {
		t.Fatalf("commitment SKUs must be dropped: %d", len(f.SKUs))
	}
	b, _ := Marshal(f)
	g, err := Parse(b)
	if err != nil || g.SKUs[0].ID != "A" || g.SKUs[1].Tiers[0].Price != 0.00005 || g.SKUs[0].Tiers[2].Price != 1 {
		t.Fatalf("round trip: %+v %v", g, err)
	}
}

func TestCarryForwardKeepsDatesOfUnchangedPrices(t *testing.T) {
	old := &File{SKUs: []SKU{{ID: "A", Unit: "count", Tiers: []Tier{{0, 1}}, Effective: "old"}}}
	same := &File{SKUs: []SKU{{ID: "A", Unit: "count", Tiers: []Tier{{0, 1}}, Effective: "new"}}}
	if CarryForward(old, same) || same.SKUs[0].Effective != "old" {
		t.Error("unchanged price reported as a change")
	}
	moved := &File{SKUs: []SKU{{ID: "A", Unit: "count", Tiers: []Tier{{0, 2}}, Effective: "new"}}}
	if !CarryForward(old, moved) || moved.SKUs[0].Effective != "new" {
		t.Error("price change not reported")
	}
}

func TestPublishedFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"fetched":"2026-12-24T00:00:00Z","skus":[{"id":"A"}]}`))
	}))
	defer srv.Close()
	f, err := FetchPublished(srv.Client(), srv.URL)
	if err != nil || f.FetchedTime().Year() != 2026 {
		t.Fatal(f, err)
	}
}

func mustPage(t *testing.T, s string) apiPage {
	t.Helper()
	var p apiPage
	if err := jsonUnmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return p
}
