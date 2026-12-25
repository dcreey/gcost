package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rules"
)

// Cloud Storage: data stored, requests and egress, by bucket, class and location.
//
// Data stored: storage/v2/total_bytes (GAUGE DOUBLE By, labels storage_class and type; gcs_bucket,
// measured once a day), daily means from the start of the month, grouped by bucket, location and
// class. Every type (live, noncurrent, soft-deleted, multipart) is billed at the class's rate, so
// types aren't kept apart. The same query gives each bucket's classes for pricing its requests,
// including buckets deleted this month.
//
// Requests: api/request_count (DELTA INT64 1, labels method, response_code). Monitoring names
// methods its own way (WriteObject, ReadObject, ...); monitoringMethods maps them to the JSON API
// methods in gcost's rules (data/ops.yaml), which give the operation class. Three queries:
//   - Class A methods, grouped by bucket and location: priced at the dearest class in the bucket;
//   - Class B methods, likewise;
//   - every other method (unmapped or unknown), by location: priced as Class A at the dearest
//     class there, so a name missing here is over-priced, never under-priced.
//
// Free methods (deletes) aren't read at all.
var monitoringMethods = map[string]string{
	"WriteObject":            "storage.objects.insert",
	"UpdateObjectMetadata":   "storage.objects.patch",
	"CopyObject":             "storage.objects.copy",
	"RewriteObject":          "storage.objects.rewrite",
	"RewriteObject.To":       "storage.objects.rewrite", // seen live: one rewrite shows as .From (source) and .To (destination)
	"RewriteObject.From":     "storage.objects.delete",  // the same rewrite, counted once, on .To, at the destination's class (the pricing page's rule)
	"ComposeObject":          "storage.objects.compose",
	"MoveObject":             "storage.objects.move",
	"RestoreObject":          "storage.objects.restore",
	"ListObjects":            "storage.objects.list",
	"ListBuckets":            "storage.buckets.list",
	"UpdateBucketMetadata":   "storage.buckets.patch",
	"CreateBucket":           "storage.buckets.insert",
	"SetBucketIamPolicy":     "storage.buckets.setIamPolicy",
	"SetIamPolicy":           "storage.buckets.setIamPolicy", // the name seen live (Dec 2026)
	"ReadObject":             "storage.objects.get",
	"GetObjectMetadata":      "storage.objects.get",
	"GetBucketMetadata":      "storage.buckets.get",
	"GetBucketIamPolicy":     "storage.buckets.getIamPolicy",
	"GetIamPolicy":           "storage.buckets.getIamPolicy",     // the name seen live (Dec 2026)
	"GetBucketStorageLayout": "storage.buckets.getStorageLayout", // seen live (gcloud calls it before most commands)
	"DeleteObject":           "storage.objects.delete",
	"DeleteBucket":           "storage.buckets.delete",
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
	sentMetric    = "storage.googleapis.com/network/sent_bytes_count"
	runReceived   = "run.googleapis.com/container/network/received_bytes_count"
	runSent       = "run.googleapis.com/container/network/sent_bytes_count"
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
	Class    string  `json:"class"`           // the dearest class present (or, with Guess, assumed)
	Guess    string  `json:"guess,omitempty"` // set when the bucket had no measured class: how Class was chosen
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
	class := b.Class
	if b.Guess != "" {
		class = "class unknown, priced as " + b.Class + ", " + b.Guess
	}
	return fmt.Sprintf("%s (%s, %s): %s = $%.2f", b.Bucket, class, b.Location, strings.Join(ops, " + "), b.Cost)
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

// alwaysFree are the regions where Cloud Storage's always-free amounts apply, combined
// (cloud.google.com/storage/pricing, Free Tier footnote, read 2026-12-25). The amounts are the
// price file's free first tiers (FreeUnits): 5 GiB-months of Standard storage, 5,000 Class A and
// 50,000 Class B Standard operations, 100 GiB of egress.
var alwaysFree = set("us-central1 us-east1 us-west1")

// pool is the free tier a Cloud Storage rate draws on in a location: its SKU, if the price file
// gives it a free first tier and the location is one where it applies.
func pool(r pricing.Rate, location string, scale float64) (string, float64) {
	if r.FreeUnits > 0 && alwaysFree[strings.ToLower(location)] {
		return "gcs:" + r.SKU, r.FreeUnits * scale
	}
	return "", 0
}

// storage prices one project's stored data and storage requests from start to end into s.
func (c *checker) storage(project string, start, end time.Time, s *spend) {
	classes, err := c.stored(project, start, end, s)
	if err != nil {
		s.Failed = append(s.Failed, bytesMetric+": "+err.Error()+" (requests priced as Standard)")
		classes = nil // the query failed: no class is known, and none is guessed high
	}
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
	// Anything else, at the dearest Class A price where it happened.
	known := append(append(append([]string(nil), c.methods["A"]...), c.methods["B"]...), c.methods["free"]...)
	other := map[string]float64{}
	if series, err := c.raw(project, base+noMethod(known), "ALIGN_SUM", []string{"resource.label.location"}, start, end, time.Hour); err != nil {
		s.Failed = append(s.Failed, requestMetric+" (other methods): "+err.Error())
	} else {
		for _, ts := range series {
			for _, p := range ts.Points {
				other[ts.Labels["location"]] += p.Value
			}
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
		priced = append(priced, c.priceBucket(*b, classes, s))
	}
	if rest.ClassA+rest.ClassB > 0 {
		any := pricing.ParseLocation("us", "")
		a, b := c.dearest(any, "A"), c.dearest(any, "B")
		rest.Cost = rest.ClassA*a + rest.ClassB*b
		s.add(line{Metric: requestMetric, Qty: rest.ClassA, Price: a})
		s.add(line{Metric: requestMetric, Qty: rest.ClassB, Price: b})
		priced = append(priced, rest)
	}
	for loc, n := range other {
		a := c.dearest(pricing.ParseLocation(loc, ""), "A")
		s.add(line{Metric: requestMetric, Qty: n, Price: a})
		priced = append(priced, bucketCost{Bucket: "other methods", Class: "dearest", Location: orNone(loc), ClassA: n, Cost: n * a})
	}
	sort.SliceStable(priced, func(i, j int) bool { return priced[i].Cost > priced[j].Cost })
	s.Buckets = append(s.Buckets, priced...)
}

// bucketClass is where a bucket's data sits: its location and the classes it held this month.
type bucketClass struct {
	Location string
	Classes  []string
}

// stored prices the month's stored data into s and returns each bucket's classes, from one
// query. A bucket's points are daily means; a missing day between two days with data, or the
// latest day before its measurement arrives, counts as the day before it (at most 2 days), so a
// late measurement never drops a day. A bucket deleted this month stops counting the day after its
// last measurement.
func (c *checker) stored(project string, start, end time.Time, s *spend) (map[string]bucketClass, error) {
	series, err := c.raw(project, `metric.type = "`+bytesMetric+`" AND resource.type = "gcs_bucket"`, "ALIGN_MEAN",
		[]string{"resource.label.bucket_name", "resource.label.location", "metric.label.storage_class"}, start, end, 24*time.Hour)
	if err != nil {
		return nil, err
	}
	out := map[string]bucketClass{}
	for _, ts := range series {
		gibHours := dailyGiBHours(ts.Points, start, end)
		if gibHours <= 0 {
			continue
		}
		name, loc, class := ts.Labels["bucket_name"], ts.Labels["location"], pricing.NormalizeClass(ts.Labels["storage_class"])
		bc := out[name]
		bc.Location = loc
		if !slices.Contains(bc.Classes, class) {
			bc.Classes = append(bc.Classes, class)
		}
		out[name] = bc
		r, err := c.p.Storage(pricing.ParseLocation(loc, ""), class)
		if err != nil {
			s.unpriced(bytesMetric+" "+loc+" "+class+" (GiB-hours)", gibHours)
			continue
		}
		pl, free := pool(r, loc, hoursPerMonth)
		s.add(line{Metric: bytesMetric, Qty: gibHours, Price: r.Price / hoursPerMonth, Pool: pl, Free: free})
	}
	return out, nil
}

// dailyGiBHours integrates a gauge's daily means (bytes) over the month: GiB-hours.
func dailyGiBHours(pts []rawPoint, start, end time.Time) float64 {
	const day = 24 * time.Hour
	type d struct{ v, hours float64 }
	byDay := map[int]d{} // days back from end: 0 is the latest window
	oldest := -1
	for _, p := range pts {
		k := int(math.Round(end.Sub(p.End).Hours() / 24))
		if k < 0 {
			continue
		}
		byDay[k] = d{p.Value, p.Hours}
		oldest = max(oldest, k)
	}
	hoursOf := func(k int) float64 {
		z := end.Add(-time.Duration(k) * day)
		a := z.Add(-day)
		if a.Before(start) {
			a = start
		}
		return math.Max(z.Sub(a).Hours(), 0)
	}
	total := 0.0
	for k := oldest; k >= 0; {
		x, ok := byDay[k]
		if ok {
			total += x.v / gib * x.hours
			k--
			continue
		}
		// A gap: k down to j+1 have no data. Up to 2 days carry the day before forward, whether
		// data resumes after them or they're the latest (a measurement not in yet); longer, the
		// bucket was gone.
		j := k
		for j >= 0 {
			if _, ok := byDay[j]; ok {
				break
			}
			j--
		}
		if k-j <= 2 {
			prev := byDay[k+1]
			for g := k; g > j; g-- {
				total += prev.v / gib * hoursOf(g)
			}
		}
		k = j
	}
	return total
}

// dearest is the dearest operation price of a class (A or B) at a location's type.
func (c *checker) dearest(loc pricing.Location, opClass string) float64 {
	best := 0.0
	for _, class := range []string{"STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE"} {
		if r, err := c.p.Op(loc, class, opClass, false, false); err == nil {
			best = math.Max(best, r.Price)
		}
	}
	if best == 0 && loc.Name != "us" { // a location the price file lacks: the US multi-region's
		return c.dearest(pricing.Location{Name: "us", Type: "multi-region"}, opClass)
	}
	return best
}

// priceBucket prices a bucket's requests at the dearest class it held this month, at its
// location, and adds the lines to s. A bucket with no measured data (younger than a day, or
// emptied before its first measurement) has no class: it's priced at the dearest class among the
// project's other buckets in the same location, which is the evidence there is (gcloud creates
// buckets as Standard unless told otherwise, and a project's buckets in one place tend to share a
// class); with none there, at the dearest class at that location type. Either way it's marked
// "unknown" in the log.
//
// If the class query failed (classes is nil), every bucket is priced as Standard, the lowest
// request price, taking the free tier: a failed query never raises the estimate.
func (c *checker) priceBucket(b bucketCost, classes map[string]bucketClass, s *spend) bucketCost {
	loc := pricing.ParseLocation(b.Location, "")
	cls := classes[b.Bucket].Classes
	if classes == nil {
		ra, errA := c.p.Op(loc, "STANDARD", "A", false, false)
		rb, errB := c.p.Op(loc, "STANDARD", "B", false, false)
		if errA == nil && errB == nil {
			b.Class, b.Guess, b.Cost = "STANDARD", "the class query failed: the lowest price", b.ClassA*ra.Price+b.ClassB*rb.Price
			pa, fa := pool(ra, b.Location, 1)
			pb, fb := pool(rb, b.Location, 1)
			s.add(line{Metric: requestMetric, Qty: b.ClassA, Price: ra.Price, Pool: pa, Free: fa, Rider: true})
			s.add(line{Metric: requestMetric, Qty: b.ClassB, Price: rb.Price, Pool: pb, Free: fb, Rider: true})
			return b
		}
		cls = []string{"STANDARD"}
	}
	if len(cls) == 0 {
		var near []string
		for name, bc := range classes {
			if name != b.Bucket && strings.EqualFold(bc.Location, b.Location) {
				near = append(near, bc.Classes...)
			}
		}
		if len(near) > 0 {
			b.Guess = "like the project's other buckets there"
			cls = near
		} else {
			b.Guess = "the dearest class there"
			cls = []string{"STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE"}
		}
	}
	var bestA, bestB pricing.Rate
	best, cost := "", -1.0
	for _, cl := range cls {
		ra, errA := c.p.Op(loc, cl, "A", false, false)
		rb, errB := c.p.Op(loc, cl, "B", false, false)
		if errA != nil || errB != nil {
			continue
		}
		if v := b.ClassA*ra.Price + b.ClassB*rb.Price; v > cost || v == cost && cl > best {
			best, cost, bestA, bestB = cl, v, ra, rb
		}
	}
	if best == "" { // a class or location the price file lacks
		a, bb := c.dearest(loc, "A"), c.dearest(loc, "B")
		b.Class, b.Guess, b.Cost = "unknown", "the dearest class", b.ClassA*a+b.ClassB*bb
		s.add(line{Metric: requestMetric, Qty: b.ClassA, Price: a})
		s.add(line{Metric: requestMetric, Qty: b.ClassB, Price: bb})
		return b
	}
	b.Class, b.Cost = best, cost
	if b.Guess != "" { // what it would cost at the dearest class there: uncertain, and counted
		top := b.ClassA*c.dearest(loc, "A") + b.ClassB*c.dearest(loc, "B")
		if top > cost {
			x := s.Uncertain["requests to buckets with no measured class"]
			x.Qty += b.ClassA + b.ClassB
			x.High += top - cost
			x.Switch = true
			x.Why = "priced like the project's other buckets there; up to the dearest class there if not"
			if s.Uncertain == nil {
				s.Uncertain = map[string]span{}
			}
			s.Uncertain["requests to buckets with no measured class"] = x
		}
	}
	pa, fa, pb, fb := "", 0.0, "", 0.0
	if b.Guess == "" { // a guessed class takes no free tier
		pa, fa = pool(bestA, b.Location, 1)
		pb, fb = pool(bestB, b.Location, 1)
	}
	s.add(line{Metric: requestMetric, Qty: b.ClassA, Price: bestA.Price, Pool: pa, Free: fa})
	s.add(line{Metric: requestMetric, Qty: b.ClassB, Price: bestB.Price, Pool: pb, Free: fb})
	return b
}

// egressBytes prices data sent out of the project's buckets and Cloud Run services.
//
// storage network/sent_bytes_count (DELTA INT64 By, labels method, response_code; gcs_bucket) has
// no destination. Reads by a Google service in the same region are free; Cloud Run's
// container/network/received_bytes_count with kind "google" (DELTA INT64 By, label kind) in the
// same project and region bounds how much of it went there. That much is uncertain (free if it
// was the same region's Cloud Run, as on the live projects in December 2026; up to the internet
// rate if not); the rest is priced as internet egress, the dearest destination outside Asia and
// Australia, with the always-free 100 GiB from the free regions.
//
// Cloud Run's container/network/sent_bytes_count with kind "internet" is internet egress at Google
// Cloud networking prices (1 GiB free a month), unless it goes over CDN Interconnect, whose rate
// isn't on a page read for this, and the December bills don't show it at $0.12 a GiB (the live
// services sit behind a CDN). So it's uncertain: $0 to the Premium Tier rate.
func (c *checker) egressBytes(project string, start, end time.Time, s *spend) {
	byLoc := func(metric, filter string) (map[string]float64, error) {
		f := `metric.type = "` + metric + `"`
		if filter != "" {
			f += " AND " + filter
		}
		series, err := c.raw(project, f, "ALIGN_SUM", []string{"resource.label.location"}, start, end, time.Hour)
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for _, ts := range series {
			for _, p := range ts.Points {
				out[ts.Labels["location"]] += p.Value / gib
			}
		}
		return out, nil
	}
	sent, err := byLoc(sentMetric, `resource.type = "gcs_bucket"`)
	if err != nil {
		s.Failed = append(s.Failed, sentMetric+": "+err.Error())
	}
	google, err := byLoc(runReceived, `metric.labels.kind = "google"`)
	if err != nil {
		// Without it the storage bytes can't be split: logged as uncertain, not counted (a failed
		// query never raises the estimate).
		s.Failed = append(s.Failed, runReceived+": "+err.Error()+" (storage egress logged, not counted)")
		n := 0.0
		for _, g := range sent {
			n += g
		}
		s.uncertain("storage egress (Cloud Run query failed)", span{Qty: n, High: n * c.egress.Price, Why: "couldn't tell in-region reads from egress"})
		sent = nil
	}
	inRegion := 0.0
	for loc, g := range sent {
		local := 0.0
		if l := pricing.ParseLocation(loc, ""); l.Type == "region" {
			local = math.Min(g, google[loc])
		}
		inRegion += local
		pl, free := pool(c.egress, loc, 1)
		s.add(line{Metric: sentMetric, Qty: g - local, Price: c.egress.Price, Pool: pl, Free: free})
	}
	s.uncertain("storage reads by Google services in the same region", span{Qty: inRegion, High: inRegion * c.egress.Price, Switch: true,
		Why: "storage sent_bytes has no destination; Cloud Run received this much from Google in the same region: free if it was these reads, internet egress if not"})
	internet, err := byLoc(runSent, `metric.labels.kind = "internet"`)
	if err != nil {
		s.Failed = append(s.Failed, runSent+": "+err.Error())
		return
	}
	n := 0.0
	for _, g := range internet {
		n += g
	}
	s.uncertain("Cloud Run egress to the internet", span{Qty: n, High: n * c.egress.Price,
		Why: "Premium Tier $0.12/GiB in North America, unless it goes over CDN Interconnect (rate not verified); logged, never a reason to switch off"})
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
