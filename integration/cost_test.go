package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/estimate"
)

// gcost's own lookups are a fixed number whatever the size of the job: the same calls to the
// fake gcloud and the same Monitoring requests for 1, 100 or 10,000 local files, and for 1, 10 or
// 100 named objects. Never a listing, never one call per file or object.
func TestLookupsAreConstant(t *testing.T) {
	type calls struct {
		gcloud     []string
		monitoring int
	}
	measure := func(e *env, args ...string) calls {
		before, hits := len(e.log()), e.hits.Load()
		e.estimate(args...)
		e.lookupsOnly()
		var c calls
		for _, l := range e.log()[before:] {
			f := strings.Fields(l)
			c.gcloud = append(c.gcloud, strings.Join(f[:min(3, len(f))], " "))
		}
		c.monitoring = int(e.hits.Load() - hits)
		return c
	}
	check := func(name string, got []calls, maxGcloud int) {
		t.Helper()
		for i, c := range got {
			if fmt.Sprint(c) != fmt.Sprint(got[0]) {
				t.Errorf("%s: run %d made %v, run 0 made %v", name, i, c, got[0])
			}
			for _, g := range c.gcloud {
				if strings.HasPrefix(g, "config") {
					t.Errorf("%s: ran gcloud %s; gcloud's settings are read from its files", name, g)
				}
			}
			if len(c.gcloud) > maxGcloud {
				t.Errorf("%s: %d gcloud calls (%v), want at most %d", name, len(c.gcloud), c.gcloud, maxGcloud)
			}
		}
		t.Logf("%s: %d gcloud calls %v, %d Monitoring requests, at every size", name, len(got[0].gcloud), got[0].gcloud, got[0].monitoring)
	}

	// Uploads of 1, 100 and 10,000 files.
	var up []calls
	for _, n := range []int{1, 100, 10_000} {
		e := newEnv(t)
		e.bucket("dst", "STANDARD", "us-central1", "region", 7)
		e.objects("dst", 5, 500)
		e.files("photos", n, 1000)
		up = append(up, measure(e, "cp", "-r", "photos", "gs://dst/"))
	}
	check("cp -r of 1, 100, 10,000 files", up, 2) // describe, token (+ nothing per file)

	// rsync the same way, and a bucket-to-bucket copy of 1, 1,000 and 1,000,000 objects.
	var sy, b2b []calls
	for _, n := range []int64{1, 1000, 1_000_000} {
		e := newEnv(t)
		e.bucket("src", "STANDARD", "us-central1", "region", 7)
		e.bucket("dst", "NEARLINE", "us-central1", "region", 7)
		e.objects("src", n, n*1000)
		e.objects("dst", n, n*1000)
		e.files("photos", int(min(n, 1000)), 10)
		sy = append(sy, measure(e, "rsync", "-r", "--delete-unmatched-destination-objects", "photos", "gs://dst/p"))
		b2b = append(b2b, measure(e, "cp", "-r", "gs://src/*", "gs://dst/"))
	}
	check("rsync with deletes", sy, 2)
	check("bucket to bucket of 1 to 1,000,000 objects", b2b, 3) // two buckets, one token

	// rm of 1, 10 and 100 named objects: at most MaxObjectLookups object describes.
	var rm []calls
	for _, n := range []int{1, 10, 100} {
		e := newEnv(t)
		e.bucket("b", "STANDARD", "us-central1", "region", 7)
		e.objects("b", 1000, 1e6)
		args := []string{"rm"}
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("o%03d", i)
			e.object("b", p, "STANDARD", 100, T0)
			args = append(args, "gs://b/"+p)
		}
		c := measure(e, args...)
		objs := 0
		for _, g := range c.gcloud {
			if g == "storage objects describe" {
				objs++
			}
		}
		if objs > estimate.MaxObjectLookups || objs > n {
			t.Errorf("rm of %d named objects: %d object describes, want at most %d", n, objs, estimate.MaxObjectLookups)
		}
		rm = append(rm, c)
	}
	check("rm of 10 and 100 named objects", rm[1:], 5)

	// Named objects in many buckets: at most MaxBucketLookups bucket describes.
	e := newEnv(t)
	args := []string{"rm"}
	for i := 0; i < 20; i++ {
		b := fmt.Sprintf("b%02d", i)
		e.bucket(b, "STANDARD", "us-central1", "region", 7)
		args = append(args, "gs://"+b+"/x")
	}
	c := measure(e, args...)
	buckets := 0
	for _, g := range c.gcloud {
		if g == "storage buckets describe" {
			buckets++
		}
	}
	if buckets > estimate.MaxBucketLookups {
		t.Errorf("20 buckets: %d bucket describes, want at most %d", buckets, estimate.MaxBucketLookups)
	}
	t.Logf("rm across 20 buckets: %d gcloud calls %v, %d Monitoring requests", len(c.gcloud), c.gcloud, c.monitoring)

	// BigQuery: one dry run per query, however big the table or long the query; none for the
	// rest. Never a list, never another subcommand.
	e = newEnv(t)
	e.dryRun("5000000000000000") // 5 PB
	for _, line := range []string{"bq query 'SELECT * FROM a JOIN b JOIN c'", "bq ls -n 100000", "bq head -n 1000000 d.t", "bq load d.t gs://x/*.csv"} {
		before := len(e.log())
		e.estimate(strings.Fields(strings.ReplaceAll(line, "'", ""))...)
		calls := e.log()[before:]
		want := 0
		if strings.HasPrefix(line, "bq query") {
			want = 1
		}
		if len(calls) != want || want == 1 && !strings.Contains(calls[0], " query --dry_run ") {
			t.Errorf("%s: %q", line, calls)
		}
	}
	// Cached: the same query again makes no call.
	e.vars["GCOST_CACHE_TTL"] = "24h"
	e.estimate("bq", "query", "SELECT 9")
	n := len(e.log())
	e.estimate("bq", "query", "SELECT 9")
	if len(e.log()) != n {
		t.Errorf("a cached dry run ran again: %q", e.log()[n:])
	}
}

// With the cache on, a second identical estimate within the TTL makes no gcloud call and no
// Monitoring request at all, through the estimate command and the hook; the bill says where its
// facts came from. Past the TTL, or with --refresh, gcost looks again.
func TestCachedLookups(t *testing.T) {
	e := newEnv(t)
	e.vars["GCOST_CACHE_TTL"] = "24h"
	e.bucket("dst", "NEARLINE", "us-central1", "region", 7)
	e.objects("dst", 5, 500)
	e.files("photos", 10, 1000)
	e.estimate("cp", "-r", "photos", "gs://dst/")
	first, hits := len(e.log()), e.hits.Load()
	if first == 0 || hits == 0 {
		t.Fatalf("the first estimate made no lookups: %d %d", first, hits)
	}
	e.setNow(e.now.Add(3 * time.Hour))
	b := e.estimate("cp", "-r", "photos", "gs://dst/")
	if len(e.log()) != first || e.hits.Load() != hits {
		t.Fatalf("a second estimate within the TTL made calls: %v, %d Monitoring", e.log()[first:], e.hits.Load()-hits)
	}
	if !strings.Contains(b.Buckets[0].Source, "from cache, 3h old") || !anyHas(b.Assumptions, "object count is from cache, 3h old") {
		t.Errorf("the bill must say the facts are cached: %q %v", b.Buckets[0].Source, b.Assumptions)
	}
	for _, l := range b.Lines {
		if l.Lookup {
			t.Errorf("a cache hit is billed: %+v", l)
		}
	}
	if d, _ := e.hook(false, "s", "t1", "gcloud storage cp -r photos gs://dst/", nil); len(e.log()) != first || e.hits.Load() != hits {
		t.Fatalf("the hook made calls with a warm cache (%s): %v", d, e.log()[first:])
	}
	e.estimate("--refresh", "cp", "-r", "photos", "gs://dst/")
	if len(e.log()) == first {
		t.Fatal("--refresh made no lookups")
	}
	n := len(e.log())
	e.setNow(e.now.Add(25 * time.Hour)) // past the TTL since the refresh
	e.estimate("cp", "-r", "photos", "gs://dst/")
	if len(e.log()) == n {
		t.Fatal("no lookups after the TTL")
	}
	if code, out, _ := e.gcost("", "cache", "clear"); code != 0 || !strings.Contains(out, "Cleared") {
		t.Fatalf("cache clear: %d %s", code, out)
	}
}

func anyHas(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
