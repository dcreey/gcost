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
	if len(missing) != 11 || missing[0] != "bq.storage.long-term-logical" || missing[1] != "gce.e2.core" {
		t.Fatalf("missing %v", missing) // and every compute key: no compute sample given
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
