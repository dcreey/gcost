package rates

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/dcreey/gcost/internal/catalog"
)

// The generator, on a saved sample (never run against Google here): matched SKUs become rates
// with their source, a key nothing matches is left out and listed, commitments are dropped.
func TestFromCatalogSample(t *testing.T) {
	page, err := os.ReadFile("testdata/catalog-bigquery.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/services/"+Services["bigquery"]+"/skus") {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.Write(page)
	}))
	defer srv.Close()
	f, err := catalog.FetchService(srv.Client(), srv.URL, "test", Services["bigquery"], 1)
	if err != nil {
		t.Fatal(err)
	}
	tbl, missing := FromCatalog(map[string]*catalog.File{"bigquery": f})
	r, ok := tbl.Get("bq.analysis", "US")
	if !ok || r.Price != 6.25 || r.Free != 1 || r.SKU != "SAMPLE-ANALYSIS-US" || !strings.Contains(r.Source, Services["bigquery"]) {
		t.Fatalf("%+v %v", r, ok)
	}
	if r, ok := tbl.Get("bq.storage.active-logical", "us"); !ok || r.Price != 0.000031507 {
		t.Fatalf("%+v", r)
	}
	miss := map[string]bool{}
	for _, k := range missing {
		miss[k] = true
	}
	if !miss["bq.storage.long-term-logical"] || !miss["gce.e2.core"] || miss["bq.analysis"] || miss["bq.storage.active-logical"] {
		t.Fatalf("missing %v", missing)
	}
	// A rebuild keeps the prices typed in from pages (keys with no rule) and replaces the rest.
	old, _ := Load()
	tbl.Add(Keep(old, missing))
	if _, ok := tbl.Get("bq.storage.long-term-logical", "us"); !ok {
		t.Fatal("a page price no SKU matched was lost")
	}
	if _, ok := tbl.Get("sql.enterprise.core.ha", "us-central1"); !ok {
		t.Fatal("a typed-in price was lost")
	}
	if r, _ := tbl.Get("bq.analysis", "us"); r.SKU != "SAMPLE-ANALYSIS-US" {
		t.Fatal("a ruled key kept its old row")
	}
	if _, ok := tbl.Get("bq.analysis", "asia-northeast1"); ok {
		t.Fatal("a price for a region the catalog didn't list")
	}
}

// Multi-region and multi-service catalog conversion, including GiBy.mo -> GiBy.h normalization
// and deduplication across regions.
func TestFromCatalogMultiRegionAndServices(t *testing.T) {
	compute := &catalog.File{
		Source:  "test-compute",
		Fetched: "2026-12-29T00:00:00Z",
		SKUs: []catalog.SKU{
			{ID: "N2-CORE-EU", Description: "N2 Instance Core running in Belgium", Regions: []string{"europe-west1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.034773}}, Effective: "2026-12-29"},
			{ID: "N2-CORE-DUP", Description: "N2 Instance Core running in Belgium", Regions: []string{"europe-west1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 9.99}}, Effective: "2026-12-29"},
			{ID: "PD-SSD-MULTI", Description: "SSD backed PD Capacity", Regions: []string{"us-central1", "europe-west1"}, Unit: "GiBy.mo",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.17}}, Effective: "2026-12-29"},
			{ID: "GPU-T4-ASIA", Description: "Nvidia Tesla T4 GPU running in Tokyo", Regions: []string{"asia-northeast1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.37}}, Effective: "2026-12-29"},
			{ID: "GPU-L4-US", Description: "Nvidia L4 GPU running in Americas", Regions: []string{"us-central1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.56}}, Effective: "2026-12-29"},
		},
	}
	redis := &catalog.File{
		Source:  "test-redis",
		Fetched: "2026-12-29T00:00:00Z",
		SKUs: []catalog.SKU{
			{ID: "REDIS-B1", Description: "Redis Capacity Basic M1", Regions: []string{"us-central1", "europe-west1"}, Unit: "GiBy.h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.049}}, Effective: "2026-12-29"},
		},
	}
	spanner := &catalog.File{
		Source:  "test-spanner",
		Fetched: "2026-12-29T00:00:00Z",
		SKUs: []catalog.SKU{
			{ID: "SPAN-STD", Description: "Read-Write Replica for Standard Edition in Iowa (us-central1)", Regions: []string{"us-central1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.30}}, Effective: "2026-12-29"},
			{ID: "SPAN-EP", Description: "Read-Write Replica for Enterprise Plus Edition in Belgium (europe-west1)", Regions: []string{"europe-west1"}, Unit: "h",
				Tiers: []catalog.Tier{{Start: 0, Price: 0.57}}, Effective: "2026-12-29"},
		},
	}
	tbl, _ := FromCatalog(map[string]*catalog.File{"compute": compute, "redis": redis, "spanner": spanner})
	if r, ok := tbl.Get("gce.n2.core", "europe-west1"); !ok || r.Price != 0.034773 || r.SKU != "N2-CORE-EU" {
		t.Fatalf("n2 core dedup: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.pd-ssd", "europe-west1"); !ok || r.Unit != "GiBy.h" || r.Price < 0.000232 || r.Price > 0.000234 {
		t.Fatalf("pd-ssd GiBy.mo -> GiBy.h: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.gpu.nvidia-tesla-t4", "asia-northeast1"); !ok || r.Price != 0.37 {
		t.Fatalf("t4: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.gpu.nvidia-l4", "us-central1"); !ok || r.Price != 0.56 {
		t.Fatalf("l4: %+v %v", r, ok)
	}
	if regs := tbl.Regions("redis.basic.m1"); len(regs) != 2 || regs[0] != "europe-west1" || regs[1] != "us-central1" {
		t.Fatalf("redis regions: %v", regs)
	}
	if r, ok := tbl.Get("spanner.node.standard", "us-central1"); !ok || r.Price < 0.899 || r.Price > 0.901 {
		t.Fatalf("spanner std us-central1 (3x replica): %+v %v", r, ok)
	}
	if r, ok := tbl.Get("spanner.node.enterprise-plus", "europe-west1"); !ok || r.Price < 1.709 || r.Price > 1.711 {
		t.Fatalf("spanner ep europe-west1 (3x replica): %+v %v", r, ok)
	}
	// Add replaces an existing (key, region) without creating duplicates.
	tbl.Add([]Rate{{Key: "spanner.node.standard", Region: "us-central1", Unit: "h", Price: 1.0, Source: "override", Effective: "2026-12-29"}})
	if r, ok := tbl.Get("spanner.node.standard", "us-central1"); !ok || r.Price != 1.0 {
		t.Fatalf("override failed: %+v %v", r, ok)
	}
	if len(tbl.Regions("spanner.node.standard")) != 1 {
		t.Fatalf("duplicate region after Add: %v", tbl.Regions("spanner.node.standard"))
	}
}

// Every rate in the embedded table names its source and date, and covers major US, Europe, and
// Asia regions across services.
func TestEmbeddedRatesCiteSources(t *testing.T) {
	tbl, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range tbl.Rates {
		if r.Source == "" || r.Effective == "" || r.Price <= 0 || r.Unit == "" {
			t.Errorf("%+v", r)
		}
	}
	for _, want := range [][2]string{
		{"bq.analysis", "us"}, {"bq.analysis", "eu"}, {"bq.analysis", "europe-west1"}, {"bq.analysis", "asia-northeast1"},
		{"gce.n2.core", "us-central1"}, {"gce.n2.core", "europe-west4"}, {"gce.n2.core", "asia-southeast1"},
		{"gce.gpu.nvidia-tesla-t4", "us-central1"}, {"gce.gpu.nvidia-tesla-t4", "europe-west1"}, {"gce.gpu.nvidia-tesla-t4", "asia-northeast1"},
		{"redis.basic.m1", "us-central1"}, {"redis.standard.m3", "europe-west1"},
		{"spanner.node.standard", "us-central1"}, {"spanner.node.enterprise-plus", "nam3"}, {"spanner.node.enterprise-plus", "eur3"},
		{"sql.enterprise.core", "us-central1"}, {"sql.enterprise.core", "europe-west1"},
	} {
		if _, ok := tbl.Get(want[0], want[1]); !ok {
			t.Errorf("embedded rates missing %s in %s", want[0], want[1])
		}
	}
}
