package main

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// December 2026, replayed: each project's usage as Monitoring reported it on the 25th (made-up
// names; the replay's clock is a day on), against what the budget messages said it had been billed so far, before credits. The
// estimate must come within max($0.05, 5%) of the bill, with no constant tuned to fit.
func TestDecemberBills(t *testing.T) {
	mon, start, now := december()
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, err := newChecker(h, &CheckConfig{Monitoring: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	billed := map[string]float64{"alpha": 34.62, "bravo": 0.20, "charlie": 0.14, "delta": 0.03, "echo": 0, "foxtrot": 0}
	spends := decemberSpends(t, c, start, now)
	for i, p := range decemberProjects {
		s, bill := spends[i], billed[p]
		tol := math.Max(0.05, 0.05*bill)
		t.Logf("%-8s billed $%6.2f  estimate $%7.4f (before free tiers $%7.4f; switch figure $%.4f)  %v", p, bill, s.Total, s.BeforeFree, s.High(), s.ByMetric)
		if math.Abs(s.Total-bill) > tol {
			t.Errorf("%s: estimate $%.4f, billed $%.2f: off by more than $%.2f", p, s.Total, bill, tol)
		}
		if s.High() < s.Total {
			t.Errorf("%s: high %v below the estimate %v", p, s.High(), s.Total)
		}
	}
	// delta is all stored data in the US multi-region, which takes no free tier: at the price
	// file's GiB-month prices / 730, per GiB-hour.
	hours := now.Sub(start).Hours()
	want := (1.44*hours*0.026 + 0.16*22*24*0.0024 + 0.08*6*24*0.007) / hoursPerMonth
	near(t, "delta's stored data", spends[3].ByMetric[bytesMetric], want)
	// What the check can't price is listed, never $0 and never counted.
	if math.Round(spends[5].Unpriced["serviceruntime.googleapis.com/api/request_count places.googleapis.com"]) != 213 || len(spends[5].Unpriced) != 1 {
		t.Errorf("foxtrot's Places calls: %v", spends[5].Unpriced)
	}
	u := spends[1].Uncertain
	if x := u["Cloud Run egress to the internet"]; x.Qty == 0 || x.Switch {
		t.Errorf("bravo's Cloud Run egress: %+v (logged, never counted)", x)
	}
	if x := u["storage reads by Google services in the same region"]; x.Qty == 0 || !x.Switch {
		t.Errorf("bravo's in-region reads: %+v (counted for switching off)", x)
	}
	if x := u["requests to buckets with no measured class"]; !x.Switch || math.Abs(x.High-1003*(0.00005-0.000005)) > 1e-9 {
		t.Errorf("bravo's unmeasured bucket: %+v", x)
	}
	if b := spends[1].Buckets; !strings.Contains(topBuckets(b, 5), "bravo-tmp (class unknown, priced as STANDARD") {
		t.Errorf("bravo's deleted bucket: %v", topBuckets(b, 5))
	}
}

var decemberProjects = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}

func decemberSpends(t *testing.T, c *checker, start, now time.Time) []*spend {
	t.Helper()
	var spends []*spend
	for _, p := range decemberProjects {
		s := c.month(p, start, now)
		spends = append(spends, &s)
	}
	settle(spends...)
	return spends
}

// december is the fake Monitoring for TestDecemberBills, and the month's start and the check's time.
func december() (*fakeMonitoring, time.Time, time.Time) {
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
	return mon, start, now
}

// A failed query never raises what the switch compares, for any project: fail each distinct query
// alone and compare with the check that had them all.
func TestNoFailureRaisesTheFigure(t *testing.T) {
	mon, start, now := december()
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, _ := newChecker(h, &CheckConfig{Monitoring: srv.URL})
	base := decemberSpends(t, c, start, now)
	seen := map[string]bool{}
	var filters []string
	for _, f := range mon.filters {
		if !seen[f] {
			seen[f] = true
			filters = append(filters, f)
		}
	}
	if len(filters) < 15 {
		t.Fatalf("only %d distinct queries", len(filters))
	}
	for _, f := range filters {
		mon.failOn = f
		c, _ := newChecker(h, &CheckConfig{Monitoring: srv.URL})
		c.retryWait = 0
		got := decemberSpends(t, c, start, now)
		for i, p := range decemberProjects {
			if got[i].High() > base[i].High()+1e-12 {
				t.Errorf("failing %.90s raised %s from %v to %v", f, p, base[i].High(), got[i].High())
			}
		}
	}
}

// The real flood: the bucket was new, so total_bytes hadn't measured it while it was written
// (its first measurement came the next day). Beside Archive buckets it's priced as Archive; in a
// project with only Standard buckets it's priced as Standard, and the gap to the dearest class
// there counts for switching off, so the check fires as it would have at Archive.
func TestIncidentUnmeasuredBucket(t *testing.T) {
	for _, neighbour := range []string{"ARCHIVE", "STANDARD"} {
		mon := &fakeMonitoring{values: map[string]map[string][]series{}, buckets: map[string][]fakeBucket{"p1": {
			{name: "new", location: "us-central1", perHour: map[string]float64{"WriteObject": 85_000}},
			{name: "old", location: "us-central1", classes: []string{neighbour}},
		}}}
		srv := httptest.NewServer(mon)
		t.Cleanup(srv.Close)
		h, _, _ := setup(t, "dry-run")
		c, _ := newChecker(h, &CheckConfig{Monitoring: srv.URL})
		s := c.month("p1", checkAt.Add(-3*time.Hour), checkAt)
		settle(&s)
		near(t, neighbour+": requests in the switch figure", s.High()-s.ByMetric[bytesMetric], 3*85_000*0.00005)
		if !strings.Contains(topBuckets(s.Buckets, 3), "new (class unknown, priced as "+neighbour) {
			t.Errorf("%s: %v", neighbour, topBuckets(s.Buckets, 3))
		}
	}
}

// Monitoring's HTTP 429 (too many queries a minute) is retried once.
func TestRetries429Once(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			http.Error(w, `{"error":{"code":429}}`, 429)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, _ := newChecker(h, &CheckConfig{Monitoring: srv.URL})
	c.retryWait = 0
	if _, err := c.raw("p1", `metric.type = "x"`, "ALIGN_SUM", nil, checkAt.Add(-time.Hour), checkAt, time.Hour); err != nil || n != 2 {
		t.Fatalf("%v after %d requests", err, n)
	}
}
