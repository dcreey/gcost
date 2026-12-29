package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dcreey/gcost/internal/rates"
)

// TestFetchRatesFixtures verifies `fetchprices -rates` end-to-end against a mock Cloud Billing
// Catalog API server serving multi-region SKUs across BigQuery, Compute (VMs, disks, GPUs),
// Cloud SQL, Memorystore for Redis, and Cloud Spanner, without any network or gcloud calls.
func TestFetchRatesFixtures(t *testing.T) {
	fixtures := map[string]string{
		rates.Services["bigquery"]: `{"skus":[
			{"skuId":"BQ-US","description":"Analysis","category":{"usageType":"OnDemand"},"serviceRegions":["US","EU"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"TiBy",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":0}},{"startUsageAmount":1,"unitPrice":{"units":"6","nanos":250000000}}]}}]},
			{"skuId":"BQ-COMMIT","description":"Analysis","category":{"usageType":"Commit1Yr"},"serviceRegions":["US"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"TiBy",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"1","nanos":0}}]}}]}
		]}`,
		rates.Services["compute"]: `{"skus":[
			{"skuId":"E2-CORE-EU","description":"E2 Instance Core running in Belgium","category":{"usageType":"OnDemand"},"serviceRegions":["europe-west1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"h",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":23993000}}]}}]},
			{"skuId":"T4-US","description":"Nvidia Tesla T4 GPU running in Americas","category":{"usageType":"OnDemand"},"serviceRegions":["us-central1","us-east1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"h",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":350000000}}]}}]},
			{"skuId":"PD-SSD-US","description":"SSD backed PD Capacity","category":{"usageType":"OnDemand"},"serviceRegions":["us-central1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"GiBy.mo",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":170000000}}]}}]}
		]}`,
		rates.Services["sql"]: `{"skus":[
			{"skuId":"SQL-CPU-EU","description":"Cloud SQL for PostgreSQL: Zonal - vCPU in Belgium","category":{"usageType":"OnDemand"},"serviceRegions":["europe-west1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"h",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":41300000}}]}}]}
		]}`,
		rates.Services["redis"]: `{"skus":[
			{"skuId":"REDIS-M1-US","description":"Redis Capacity Basic M1","category":{"usageType":"OnDemand"},"serviceRegions":["us-central1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"GiBy.h",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":49000000}}]}}]}
		]}`,
		rates.Services["spanner"]: `{"skus":[
			{"skuId":"SPAN-STD-US","description":"Read-Write Replica for Standard Edition in Iowa (us-central1)","category":{"usageType":"OnDemand"},"serviceRegions":["us-central1"],
			 "pricingInfo":[{"effectiveTime":"2026-12-29T00:00:00Z","pricingExpression":{"usageUnit":"h",
			 "tieredRates":[{"startUsageAmount":0,"unitPrice":{"units":"0","nanos":300000000}}]}}]}
		]}`,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-token" {
			http.Error(w, "missing token", 401)
			return
		}
		for sid, body := range fixtures {
			if strings.Contains(r.URL.Path, "/services/"+sid+"/skus") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "rates.json")
	// Seed an existing file with a page-only rate (gke.cluster-fee) and an old ruled rate.
	seed := `{"note":"seed","rates":[
		{"key":"gke.cluster-fee","region":"global","unit":"h","price":0.1,"source":"page","effective":"2026-12-25"},
		{"key":"bq.analysis","region":"us","unit":"TiBy","price":9.99,"source":"old","effective":"2026-12-25"}
	]}`
	if err := os.WriteFile(out, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	n, missing, err := fetchRatesFrom(srv.Client(), srv.URL, out, "fake-token", rates.Services)
	if err != nil {
		t.Fatal(err)
	}
	if n < 8 || len(missing) == 0 {
		t.Fatalf("n=%d missing=%v", n, missing)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := rates.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Ruled key replaced from catalog across both US and EU:
	if r, ok := tbl.Get("bq.analysis", "eu"); !ok || r.Price != 6.25 || r.Free != 1 || r.SKU != "BQ-US" {
		t.Fatalf("bq eu: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.e2.core", "europe-west1"); !ok || r.Price != 0.023993 {
		t.Fatalf("e2 eu: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.gpu.nvidia-tesla-t4", "us-east1"); !ok || r.Price != 0.35 {
		t.Fatalf("t4 us-east1: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("gce.pd-ssd", "us-central1"); !ok || r.Unit != "GiBy.h" || r.Price < 0.000232 || r.Price > 0.000234 {
		t.Fatalf("pd-ssd: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("sql.enterprise.core", "europe-west1"); !ok || r.Price != 0.0413 {
		t.Fatalf("sql eu: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("redis.basic.m1", "us-central1"); !ok || r.Price != 0.049 {
		t.Fatalf("redis: %+v %v", r, ok)
	}
	if r, ok := tbl.Get("spanner.node.standard", "us-central1"); !ok || r.Price < 0.899 || r.Price > 0.901 {
		t.Fatalf("spanner: %+v %v", r, ok)
	}
	// Page-only rate preserved across rebuild:
	if r, ok := tbl.Get("gke.cluster-fee", "global"); !ok || r.Price != 0.1 {
		t.Fatalf("preserved gke fee: %+v %v", r, ok)
	}
}
