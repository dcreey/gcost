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
	if len(missing) != 1 || missing[0] != "bq.storage.long-term-logical" {
		t.Fatalf("missing %v", missing)
	}
	if _, ok := tbl.Get("bq.analysis", "asia-northeast1"); ok {
		t.Fatal("a price for a region the catalog didn't list")
	}
}

// Every rate in the embedded table names its source and date.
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
	if _, ok := tbl.Get("bq.analysis", "us"); !ok {
		t.Fatal("no US on-demand query price")
	}
}
