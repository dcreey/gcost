package main

import (
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// December 2026, replayed: each project's usage as Monitoring reported it on the 26th (made-up
// names), against what the budget messages said it had been billed so far, before credits. The
// estimate must come within max($0.05, 5%) of the bill, with no constant tuned to fit.
func TestDecemberBills(t *testing.T) {
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC) // 25 days into December, Pacific
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	const G = 1 << 30
	month := now.Sub(start).Hours()
	per := func(counts map[string]float64) map[string]float64 { // month counts -> per hour
		out := map[string]float64{}
		for k, v := range counts {
			out[k] = v / month
		}
		return out
	}
	stored := func(bucket, loc, class string, gib float64, from time.Time) lseries {
		return lseries{metric: bytesMetric, labels: map[string]string{"bucket_name": bucket, "location": loc, "storage_class": class}, level: gib * G, from: from}
	}
	until := func(l lseries, to time.Time) lseries { l.to = to; return l }
	count := func(metric string, labels map[string]string, total float64) lseries {
		return lseries{metric: metric, labels: labels, perHour: total / month}
	}
	loc := func(l string) map[string]string { return map[string]string{"location": l} }
	kind := func(l, k string) map[string]string { return map[string]string{"location": l, "kind": k} }
	mon := &fakeMonitoring{values: map[string]map[string][]series{}, labelled: map[string][]lseries{
		// Archive writes (the incident), its archive data, and the responses to the owner's machine.
		"alpha": {
			stored("alpha-archive", "us-central1", "ARCHIVE", 57.2, start),
			count(sentMetric, loc("us-central1"), 1.151*G+0.618*G),
		},
		// A site on Cloud Run reading a Standard bucket in the same region.
		"bravo": {
			stored("bravo-site", "us-central1", "REGIONAL", 14.0, start),
			stored("bravo-site", "us-central1", "REGIONAL", 2.27, days(8)), // soft-deleted
			stored("bravo-site", "us-central1", "REGIONAL", 0.05, start),   // noncurrent
			count(sentMetric, loc("us-central1"), 1.65*G),
			count(runReceived, kind("us-central1", "google"), 1.599*G),
			count(runSent, kind("us-central1", "internet"), 2.66*G),
			count(runSent, kind("us-central1", "google"), 0.0095*G),
			count("run.googleapis.com/container/cpu/allocation_time", loc("us-central1"), 1980.35),
			count("run.googleapis.com/container/memory/allocation_time", loc("us-central1"), 435.17),
			count("run.googleapis.com/request_count", loc("us-central1"), 2006),
		},
		"charlie": {
			stored("charlie-site", "us-central1", "REGIONAL", 0.41, start),
			stored("charlie-site", "us-central1", "REGIONAL", 0.34, days(8)),
			count(sentMetric, loc("us-central1"), 1.36*G),
			count(runReceived, kind("us-central1", "google"), 1.319*G),
			count(runSent, kind("us-central1", "internet"), 2.26*G),
			count("run.googleapis.com/container/cpu/allocation_time", loc("us-central1"), 1512.42),
			count("run.googleapis.com/container/memory/allocation_time", loc("us-central1"), 275.035),
			count("run.googleapis.com/request_count", loc("us-central1"), 1699),
		},
		// Data in the US multi-region, moved from Coldline to Archive on the 6th, and BigQuery tables.
		"delta": {
			stored("delta-data", "us", "MULTI_REGIONAL", 1.44, start),
			stored("delta-data", "us", "ARCHIVE", 0.16, days(22)),
			until(stored("delta-data", "us", "COLDLINE", 0.08, start), start.Add(6*24*time.Hour)),
			{metric: "bigquery.googleapis.com/storage/stored_bytes", labels: map[string]string{}, level: 3.6 * G},
		},
		"echo": {stored("echo-backup", "us", "NEARLINE", 0.30, start)},
		"foxtrot": {
			stored("foxtrot-maps", "us-central1", "REGIONAL", 0.007, start),
			{metric: "serviceruntime.googleapis.com/api/request_count", labels: map[string]string{"service": "places.googleapis.com"}, perHour: 213 / month},
			{metric: "serviceruntime.googleapis.com/api/request_count", labels: map[string]string{"service": "serviceusage.googleapis.com"}, perHour: 3 / month},
		},
	}, buckets: map[string][]fakeBucket{
		"alpha": {{name: "alpha-archive", location: "us-central1", perHour: per(map[string]float64{
			"WriteObject": 685_682, "ListObjects": 3_917, "GetBucketStorageLayout": 65, "GetBucketMetadata": 4, "GetObjectMetadata": 3})}},
		"bravo": {
			{name: "bravo-site", location: "us-central1", perHour: per(map[string]float64{
				"WriteObject": 4_185 - 1_003, "ListObjects": 2_829, "UpdateObjectMetadata": 783, "RewriteObject.To": 8, "RewriteObject.From": 8,
				"ComposeObject": 1, "GetObjectMetadata": 1_759, "ReadObject": 586, "GetBucketMetadata": 27, "GetIamPolicy": 18,
				"GetBucketStorageLayout": 416, "DeleteObject": 2_141})},
			// Deleted before total_bytes ever measured it: no class known.
			{name: "bravo-tmp", location: "us-central1", perHour: per(map[string]float64{"WriteObject": 1_003})},
		},
		"charlie": {{name: "charlie-site", location: "us-central1", perHour: per(map[string]float64{
			"WriteObject": 15_906, "ListObjects": 2_204, "UpdateObjectMetadata": 842, "GetObjectMetadata": 1_512, "ReadObject": 532,
			"GetBucketStorageLayout": 219, "GetBucketMetadata": 26, "GetIamPolicy": 26, "DeleteObject": 11})}},
		"delta": {{name: "delta-data", location: "us", perHour: per(map[string]float64{"ListObjects": 5})}},
		"foxtrot": {{name: "foxtrot-maps", location: "us-central1", perHour: per(map[string]float64{
			"WriteObject": 170, "GetBucketStorageLayout": 170, "ReadObject": 117, "GetBucketMetadata": 17, "ListObjects": 17})}},
	}}
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, err := newChecker(h, &CheckConfig{Monitoring: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	billed := map[string]float64{"alpha": 34.62, "bravo": 0.20, "charlie": 0.14, "delta": 0.03, "echo": 0, "foxtrot": 0}
	names := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}
	var spends []*spend
	for _, p := range names {
		s := c.month(p, start, now)
		if len(s.Failed) > 0 {
			t.Fatalf("%s: %v", p, s.Failed)
		}
		spends = append(spends, &s)
	}
	settle(spends...)
	for i, p := range names {
		s, bill := spends[i], billed[p]
		tol := math.Max(0.05, 0.05*bill)
		t.Logf("%-8s billed $%6.2f  estimate $%7.4f (before free tiers $%7.4f; uncertain up to $%.4f)  %v", p, bill, s.Total, s.BeforeFree, s.High()-s.Total, s.ByMetric)
		if math.Abs(s.Total-bill) > tol {
			t.Errorf("%s: estimate $%.4f, billed $%.2f: off by more than $%.2f", p, s.Total, bill, tol)
		}
		if s.High() < s.Total {
			t.Errorf("%s: high %v below the estimate %v", p, s.High(), s.Total)
		}
	}
	// What the check can't price is listed, never $0 and never counted.
	if math.Round(spends[5].Unpriced["serviceruntime.googleapis.com/api/request_count places.googleapis.com"]) != 213 || len(spends[5].Unpriced) != 1 {
		t.Errorf("foxtrot's Places calls: %v", spends[5].Unpriced)
	}
	if u := spends[1].Uncertain; u["Cloud Run egress to the internet"].GiB == 0 || u["storage reads by Google services in the same region"].GiB == 0 {
		t.Errorf("bravo's uncertain egress: %v", u)
	}
	if b := spends[1].Buckets; !strings.Contains(topBuckets(b, 5), "bravo-tmp (class unknown, priced as STANDARD") {
		t.Errorf("bravo's deleted bucket: %v", topBuckets(b, 5))
	}
}
