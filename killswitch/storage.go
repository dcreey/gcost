package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rules"
)

// Cloud Storage requests, priced by each bucket's storage class and location type.
//
// Monitoring's api/request_count names methods its own way (WriteObject, ReadObject, ...);
// monitoringMethods maps them to the JSON API methods in gcost's rules (data/ops.yaml), which give
// the operation class. Three queries per project, month start to now in hourly points:
//   - Class A methods, grouped by bucket and location: priced at the dearest class in the bucket;
//   - Class B methods, likewise;
//   - every other method (unmapped or unknown), not grouped: priced as Class A at the dearest
//     class and location type, so a name missing here is over-priced, never under-priced.
//
// Free methods (deletes) aren't read at all.
//
// A bucket's classes come from storage/v2/total_bytes (measured daily, repeated every 5 minutes),
// grouped by bucket and class: one more query per project, the last 2 hours. A bucket with no
// bytes there yet (a new bucket) is priced at the dearest class.
var monitoringMethods = map[string]string{
	"WriteObject":          "storage.objects.insert",
	"UpdateObjectMetadata": "storage.objects.patch",
	"CopyObject":           "storage.objects.copy",
	"RewriteObject":        "storage.objects.rewrite",
	"RewriteObject.To":     "storage.objects.rewrite", // seen live; .From is the same request's source, left to "other" (over-priced, never under)
	"ComposeObject":        "storage.objects.compose",
	"MoveObject":           "storage.objects.move",
	"RestoreObject":        "storage.objects.restore",
	"ListObjects":          "storage.objects.list",
	"ListBuckets":          "storage.buckets.list",
	"UpdateBucketMetadata": "storage.buckets.patch",
	"CreateBucket":         "storage.buckets.insert",
	"SetBucketIamPolicy":   "storage.buckets.setIamPolicy",
	"SetIamPolicy":         "storage.buckets.setIamPolicy", // the name seen live (Dec 2026)
	"ReadObject":           "storage.objects.get",
	"GetObjectMetadata":    "storage.objects.get",
	"GetBucketMetadata":    "storage.buckets.get",
	"GetBucketIamPolicy":   "storage.buckets.getIamPolicy",
	"GetIamPolicy":         "storage.buckets.getIamPolicy", // the name seen live (Dec 2026)
	"DeleteObject":         "storage.objects.delete",
	"DeleteBucket":         "storage.buckets.delete",
}

// methodClasses sorts Monitoring's method names by gcost's rules: A, B and free.
func methodClasses() (map[string][]string, error) {
	ops, err := rules.Parse(data.Ops)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for mon, api := range monitoringMethods {
		cl := ops.Class(api)
		if cl == "" {
			return nil, fmt.Errorf("%s maps to %s, which gcost's rules don't list", mon, api)
		}
		out[cl] = append(out[cl], mon)
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out, nil
}

const (
	requestMetric = "storage.googleapis.com/api/request_count"
	bytesMetric   = "storage.googleapis.com/storage/v2/total_bytes"
)

// anyMethod and noMethod are filter clauses. timeSeries.list's filters take OR, AND and !=, but
// not NOT, and don't list one_of for metric labels
// (https://docs.cloud.google.com/monitoring/api/v3/filters).
func anyMethod(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("metric.labels.method = %q", n)
	}
	return "(" + strings.Join(q, " OR ") + ")"
}

func noMethod(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("metric.labels.method != %q", n)
	}
	return strings.Join(q, " AND ")
}

// bucketCost is one bucket's requests this month and their price.
type bucketCost struct {
	Bucket   string  `json:"bucket"`
	Location string  `json:"location"`
	Class    string  `json:"class"` // the dearest class present, or "unknown" (priced at the dearest overall)
	ClassA   float64 `json:"classA"`
	ClassB   float64 `json:"classB"`
	Cost     float64 `json:"cost"`
}

func (b bucketCost) String() string {
	ops := []string{}
	if b.ClassA > 0 {
		ops = append(ops, fmt.Sprintf("%s Class A", commas(b.ClassA)))
	}
	if b.ClassB > 0 {
		ops = append(ops, fmt.Sprintf("%s Class B", commas(b.ClassB)))
	}
	return fmt.Sprintf("%s (%s, %s): %s = $%.2f", b.Bucket, b.Class, b.Location, strings.Join(ops, " + "), b.Cost)
}

func commas(v float64) string {
	s := fmt.Sprintf("%.0f", v)
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}

// storageRequests prices one project's storage requests from start to end and adds them to s.
func (c *checker) storageRequests(project string, start, end time.Time, s *spend) {
	base := `metric.type = "` + requestMetric + `" AND resource.type = "gcs_bucket" AND `
	counts := map[string]*bucketCost{} // by bucket
	for _, cl := range []string{"A", "B"} {
		series, err := c.raw(project, base+anyMethod(c.methods[cl]), "ALIGN_SUM",
			[]string{"resource.label.bucket_name", "resource.label.location"}, start, end, time.Hour)
		if err != nil {
			s.Failed = append(s.Failed, requestMetric+" (Class "+cl+"): "+err.Error())
			continue
		}
		for _, ts := range series {
			name := ts.Labels["bucket_name"]
			b := counts[name]
			if b == nil {
				b = &bucketCost{Bucket: name, Location: ts.Labels["location"]}
				counts[name] = b
			}
			for _, p := range ts.Points {
				if cl == "A" {
					b.ClassA += p.Value
				} else {
					b.ClassB += p.Value
				}
			}
		}
	}
	// Anything else, at the dearest Class A price.
	known := append(append(append([]string(nil), c.methods["A"]...), c.methods["B"]...), c.methods["free"]...)
	other := 0.0
	if series, err := c.raw(project, base+noMethod(known), "ALIGN_SUM", nil, start, end, time.Hour); err != nil {
		s.Failed = append(s.Failed, requestMetric+" (other methods): "+err.Error())
	} else {
		for _, ts := range series {
			for _, p := range ts.Points {
				other += p.Value
			}
		}
	}
	classes := map[string][]string{}
	if len(counts) > 0 {
		var err error
		if classes, err = c.bucketClasses(project, end); err != nil {
			s.Failed = append(s.Failed, bytesMetric+": "+err.Error())
		}
	}
	// Price each bucket; past the cap (the busiest MaxBuckets by request count), at the dearest
	// class instead. The cap needs no query of its own: it sorts what came back.
	list := make([]*bucketCost, 0, len(counts))
	for _, b := range counts {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool {
		ai, aj := list[i].ClassA+list[i].ClassB, list[j].ClassA+list[j].ClassB
		return ai > aj || ai == aj && list[i].Bucket < list[j].Bucket
	})
	var priced []bucketCost
	rest := bucketCost{Bucket: fmt.Sprintf("%d more buckets", max(len(list)-c.cfg.maxBuckets(), 0)), Class: "dearest", Location: "any"}
	for i, b := range list {
		if i >= c.cfg.maxBuckets() {
			rest.ClassA += b.ClassA
			rest.ClassB += b.ClassB
			continue
		}
		b.Class, b.Cost = c.priceBucket(b.Location, classes[b.Bucket], b.ClassA, b.ClassB)
		priced = append(priced, *b)
	}
	if rest.ClassA+rest.ClassB > 0 {
		rest.Cost = rest.ClassA*c.classA + rest.ClassB*c.classB
		priced = append(priced, rest)
	}
	if other > 0 {
		priced = append(priced, bucketCost{Bucket: "other methods", Class: "dearest", Location: "any", ClassA: other, Cost: other * c.classA})
	}
	sort.SliceStable(priced, func(i, j int) bool { return priced[i].Cost > priced[j].Cost })
	for _, b := range priced {
		s.add(requestMetric, b.Cost)
	}
	s.Buckets = append(s.Buckets, priced...)
}

// bucketClasses is each bucket's storage classes with bytes in them now, from one query.
func (c *checker) bucketClasses(project string, end time.Time) (map[string][]string, error) {
	series, err := c.raw(project, `metric.type = "`+bytesMetric+`" AND resource.type = "gcs_bucket"`, "ALIGN_MAX",
		[]string{"resource.label.bucket_name", "metric.label.storage_class"}, end.Add(-2*time.Hour), end, 2*time.Hour)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, ts := range series {
		has := false
		for _, p := range ts.Points {
			has = has || p.Value > 0
		}
		if has {
			out[ts.Labels["bucket_name"]] = append(out[ts.Labels["bucket_name"]], pricing.NormalizeClass(ts.Labels["storage_class"]))
		}
	}
	return out, nil
}

// priceBucket prices a bucket's requests at the dearest class present in it, at its location
// type; with no classes known (or a location or class the price file lacks), at the dearest
// overall.
func (c *checker) priceBucket(location string, classes []string, a, b float64) (string, float64) {
	loc := pricing.ParseLocation(location, "")
	best, cost := "", -1.0
	for _, cl := range classes {
		ra, errA := c.p.Op(loc, cl, "A", false, false)
		rb, errB := c.p.Op(loc, cl, "B", false, false)
		if errA != nil || errB != nil {
			return "unknown", a*c.classA + b*c.classB
		}
		if v := a*ra.Price + b*rb.Price; v > cost || v == cost && cl > best {
			best, cost = cl, v
		}
	}
	if best == "" {
		return "unknown", a*c.classA + b*c.classB
	}
	return best, cost
}

// topBuckets is the dearest few buckets, for messages.
func topBuckets(bs []bucketCost, n int) string {
	var parts []string
	for i, b := range bs {
		if i == n {
			parts = append(parts, fmt.Sprintf("and %d more", len(bs)-n))
			break
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, "; ")
}
