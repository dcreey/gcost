package main

import (
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rules"
)

// storageCheck reads one project's month from a fake Monitoring holding these buckets.
func storageCheck(t *testing.T, max int, buckets ...fakeBucket) (*checker, spend) {
	t.Helper()
	mon := &fakeMonitoring{values: map[string]map[string][]series{}, buckets: map[string][]fakeBucket{"p1": buckets}}
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	c, err := newChecker(h, &CheckConfig{Monitoring: srv.URL, MaxBuckets: max})
	if err != nil {
		t.Fatal(err)
	}
	return c, c.month("p1", checkAt.Add(-24*time.Hour), checkAt)
}

func op(t *testing.T, c *checker, location, class, opClass string) float64 {
	t.Helper()
	r, err := c.p.Op(pricing.ParseLocation(location, ""), class, opClass, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return r.Price
}

// costs is the buckets' request costs, before free tiers.
func costs(s spend) float64 {
	t := 0.0
	for _, b := range s.Buckets {
		t += b.Cost
	}
	return t
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// The classes come from gcost's rules, and every rules method has a Monitoring name.
func TestMethodClassesFromRules(t *testing.T) {
	m, err := methodClasses()
	if err != nil {
		t.Fatal(err)
	}
	for cl, want := range map[string]string{"A": "WriteObject", "B": "ReadObject", "free": "DeleteObject"} {
		if !contains(m[cl], want) {
			t.Errorf("%s isn't Class %s: %v", want, cl, m)
		}
	}
	if !contains(m["A"], "ListObjects") {
		t.Error("ListObjects is Class A")
	}
	ops, _ := rules.Parse(data.Ops)
	mapped := map[string]bool{}
	for _, api := range monitoringMethods {
		mapped[api] = true
	}
	// No separate Monitoring name is known for these; if they have one, it falls under "other
	// methods", priced as Class A at the dearest class (they are Class A).
	unnamed := map[string]bool{"storage.objects.update": true}
	for api := range ops.Methods {
		if unnamed[api] && ops.Class(api) != "A" {
			t.Errorf("%s isn't Class A: pricing it as other methods would be wrong", api)
		}
		if !mapped[api] && !unnamed[api] {
			t.Errorf("gcost's rules list %s, but no Monitoring method name maps to it", api)
		}
	}
}

// The incident: 685,682 writes to an Archive bucket in us-central1 are $34.28 (Regional Archive
// Class A, $0.05 per 1,000), not $68.57 at the dearest class.
func TestArchiveBucketAtItsOwnClass(t *testing.T) {
	c, s := storageCheck(t, 0, fakeBucket{name: "p1-labels", location: "us-central1", classes: []string{"ARCHIVE"},
		perHour: map[string]float64{"WriteObject": 685_682.0 / 24}})
	near(t, "requests", s.ByMetric[requestMetric], 685_682*0.00005) // Archive takes no free tier
	if len(s.Buckets) != 1 || s.Buckets[0].String() != "p1-labels (ARCHIVE, us-central1): 685,682 Class A = $34.28" {
		t.Fatalf("%v", s.Buckets)
	}
	if a := c.dearest(pricing.ParseLocation("us", ""), "A"); a != 0.0001 {
		t.Errorf("the dearest Class A is %v", a)
	}
}

// A bucket with no measured bytes this month (younger than a day, or emptied first) is priced at
// the dearest class of the project's other buckets in the same location; with none there, at the
// dearest class at its location type. Marked as a guess either way, and given no free tier.
func TestUnknownBucketClass(t *testing.T) {
	c, s := storageCheck(t, 0, fakeBucket{name: "new", location: "us-central1", perHour: map[string]float64{"WriteObject": 1000.0 / 24, "ReadObject": 2000.0 / 24}})
	a, b := op(t, c, "us-central1", "ARCHIVE", "A"), op(t, c, "us-central1", "ARCHIVE", "B")
	near(t, "alone", s.ByMetric[requestMetric], 1000*a+2000*b)
	if s.Buckets[0].Guess == "" || !strings.Contains(s.Buckets[0].String(), "class unknown, priced as ARCHIVE") {
		t.Errorf("%v", s.Buckets)
	}
	c, s = storageCheck(t, 0, fakeBucket{name: "new", location: "us-central1", perHour: map[string]float64{"WriteObject": 1000.0 / 24}},
		fakeBucket{name: "old", location: "us-central1", classes: []string{"STANDARD"}},
		fakeBucket{name: "far", location: "us", classes: []string{"ARCHIVE"}})
	near(t, "beside Standard", s.ByMetric[requestMetric], 1000*op(t, c, "us-central1", "STANDARD", "A"))
	if !strings.Contains(s.Buckets[0].String(), "priced as STANDARD, like the project's other buckets there") {
		t.Errorf("%v", s.Buckets)
	}
}

// A bucket holding several classes: its requests at the dearest class present.
func TestMixedClassBucketAtTheDearestPresent(t *testing.T) {
	c, s := storageCheck(t, 0, fakeBucket{name: "mixed", location: "us-central1", classes: []string{"STANDARD", "NEARLINE"},
		perHour: map[string]float64{"WriteObject": 1000.0 / 24, "ReadObject": 1000.0 / 24}})
	near(t, "requests", s.ByMetric[requestMetric], 1000*op(t, c, "us-central1", "NEARLINE", "A")+1000*op(t, c, "us-central1", "NEARLINE", "B"))
	if s.Buckets[0].Class != "NEARLINE" {
		t.Errorf("%v", s.Buckets)
	}
}

// The location picks region, dual-region or multi-region prices.
func TestLocationTypePrices(t *testing.T) {
	c, s := storageCheck(t, 0,
		fakeBucket{name: "multi", location: "us", classes: []string{"STANDARD"}, perHour: map[string]float64{"WriteObject": 1000.0 / 24}},
		fakeBucket{name: "region", location: "us-central1", classes: []string{"STANDARD"}, perHour: map[string]float64{"WriteObject": 1000.0 / 24}},
		fakeBucket{name: "dual", location: "nam4", classes: []string{"STANDARD"}, perHour: map[string]float64{"WriteObject": 1000.0 / 24}})
	multi, region, dual := op(t, c, "us", "STANDARD", "A"), op(t, c, "us-central1", "STANDARD", "A"), op(t, c, "nam4", "STANDARD", "A")
	if multi == region {
		t.Fatalf("multi-region and region Standard Class A are both %v", multi)
	}
	got := map[string]float64{}
	for _, b := range s.Buckets {
		got[b.Bucket] = b.Cost
	}
	near(t, "multi", got["multi"], 1000*multi)
	near(t, "region", got["region"], 1000*region)
	near(t, "dual", got["dual"], 1000*dual)
}

// Unmapped methods are Class A at the dearest class where they happened; deletes are free and
// aren't read.
func TestOtherMethodsAtTheDearestClassA(t *testing.T) {
	c, s := storageCheck(t, 0, fakeBucket{name: "b", location: "us-central1", classes: []string{"STANDARD"},
		perHour: map[string]float64{"GetObjectAcl": 100.0 / 24, "DeleteObject": 1e6 / 24}})
	near(t, "requests", s.ByMetric[requestMetric], 100*op(t, c, "us-central1", "ARCHIVE", "A"))
	if len(s.Buckets) != 1 || s.Buckets[0].Bucket != "other methods" {
		t.Fatalf("%v", s.Buckets)
	}
}

// Past MaxBuckets (by request count), buckets are priced at the dearest class, from the same
// answer: no extra query.
func TestBucketCap(t *testing.T) {
	b := func(name string, writes float64) fakeBucket {
		return fakeBucket{name: name, location: "us-central1", classes: []string{"STANDARD"}, perHour: map[string]float64{"WriteObject": writes / 24}}
	}
	c, s := storageCheck(t, 2, b("w1", 4000), b("w2", 3000), b("w3", 2000), b("w4", 1000))
	std := op(t, c, "us-central1", "STANDARD", "A")
	near(t, "requests before free tiers", costs(s), 7000*std+3000*c.dearest(pricing.ParseLocation("us", ""), "A"))
	var names []string
	for _, x := range s.Buckets {
		names = append(names, x.Bucket)
	}
	if strings.Join(names, ",") != "2 more buckets,w1,w2" && strings.Join(names, ",") != "w1,2 more buckets,w2" {
		t.Errorf("buckets: %v", names)
	}
	if c.queries != len(metrics)+7 {
		t.Errorf("%d queries", c.queries)
	}
}

// What a project costs in Monitoring series per check: one per metric, 3 per bucket (Class A,
// Class B, one class of bytes), 1 for the other-methods query and 3 for egress.
func TestSeriesPerBucket(t *testing.T) {
	b := func(name string) fakeBucket {
		return fakeBucket{name: name, location: "us-central1", classes: []string{"STANDARD"}, perHour: map[string]float64{"WriteObject": 10, "ReadObject": 10}}
	}
	c, _ := storageCheck(t, 0, b("b1"), b("b2"), b("b3"))
	if c.series != len(metrics)+3*3+4 {
		t.Fatalf("%d series", c.series)
	}
}
