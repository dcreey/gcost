package estimate

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rules"
)

// Overrides are facts given on the command line. Negative numbers mean "not given".
type Overrides struct {
	Class            string        // --class
	Location         string        // --location
	LocationType     string        // --location-type
	Objects          int64         // --objects
	Bytes            int64         // --bytes
	SoftDeleteDays   float64       // --soft-delete-days
	LocalFiles       int64         // --local-files
	LocalBytes       int64         // --local-bytes
	EgressDest       string        // --egress: worldwide, apac, china, australia, gcp (same region, free)
	NoLookup         bool          // --offline: don't call gcloud or Cloud Monitoring
	Horizon          time.Duration // GCOST_RUNNING_HORIZON: how long a created resource is held for (default 24h)
	Unexpanded       bool          // the words are a shell line before the shell ran it (hook, MCP): $ and ` may still expand
	AssumeMaxObjects int64         // ceiling for the worst case when a bucket's object count is unknown
	AssumeMaxBytes   int64         // ceiling for the worst case when a bucket's size is unknown
	// Dir is the directory relative local paths are read from ("": the current one). The hook
	// sets it to where the shell will be: Claude Code's cwd, after any cd earlier in the line.
	Dir string
	// DirUnknown is a cd gcost couldn't follow (cd $D), as written: relative local sources can't
	// be found, so they're unresolved.
	DirUnknown string
}

// DefaultOverrides has nothing given.
func DefaultOverrides() Overrides {
	return Overrides{Objects: -1, Bytes: -1, SoftDeleteDays: -1, LocalFiles: -1, LocalBytes: -1,
		EgressDest: "worldwide", AssumeMaxObjects: 1_000_000, AssumeMaxBytes: 1 << 40}
}

// Estimator prices commands.
type Estimator struct {
	P   *pricing.Prices
	O   *rules.Ops
	F   facts.Source
	Ov  Overrides
	Now time.Time

	cache         map[string]*resolved
	objCache      map[string]objResult
	bucketsLooked int     // bucket describes made (at most MaxBucketLookups)
	objsLooked    int     // object describes made (at most MaxObjectLookups)
	objSizes      float64 // total size of the objects described, for the average
	localCache    map[string]localResult
	forceClass    string
	b             *Bill
}

// gcost's own lookups are a fixed, small number per estimate, whatever the number of files or
// objects: never a listing, never one call per object. These are the caps; past them gcost
// assumes instead of asking. Monitoring adds a token and two queries per described bucket.
const (
	MaxBucketLookups = 2 // buckets described per estimate (a source and a destination)
	MaxObjectLookups = 2 // named objects described per estimate; the rest are assumed the average size
)

// Lookups are cached so pricing every storage class (when the class is unknown) doesn't repeat
// billed object reads or walk a big tree five times.
type objResult struct {
	o   *facts.Object
	err error
}

type localResult struct {
	l   *facts.Local
	err error
}

func (e *Estimator) object(u string) (*facts.Object, error) {
	if r, ok := e.objCache[u]; ok {
		return r.o, r.err
	}
	if e.objsLooked >= MaxObjectLookups {
		return nil, errCapped
	}
	e.objsLooked++
	o, err := e.F.Object(u)
	if err == nil {
		e.objSizes += float64(o.Size)
	}
	if e.objCache == nil {
		e.objCache = map[string]objResult{}
	}
	e.objCache[u] = objResult{o, err}
	return o, err
}

func (e *Estimator) walk(paths []string, recursive bool) (*facts.Local, error) {
	key := fmt.Sprint(recursive, paths)
	if r, ok := e.localCache[key]; ok {
		return r.l, r.err
	}
	l, err := e.F.Local(paths, recursive)
	if e.localCache == nil {
		e.localCache = map[string]localResult{}
	}
	e.localCache[key] = localResult{l, err}
	return l, err
}

type resolved struct {
	bk          *facts.Bucket
	notes       []func(*Bill)
	countsTried bool
	countsOK    bool
	lookups     int  // Class B operations spent describing it (0 when it came from the cache)
	found       bool // gcost read the bucket's settings (from gcloud or the cache)
}

// errCapped is a lookup gcost didn't make because it had made as many as it allows.
var errCapped = errors.New("lookup cap reached")

// New makes an Estimator.
func New(p *pricing.Prices, o *rules.Ops, f facts.Source, ov Overrides) *Estimator {
	return &Estimator{P: p, O: o, F: f, Ov: ov, Now: time.Now(), cache: map[string]*resolved{}}
}

var allClasses = []string{"STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE"}

// Estimate prices a parsed command. It never fails: what it can't learn it assumes, says so,
// and widens the range.
func (e *Estimator) Estimate(c *parse.Command) *Bill {
	base := e.newBill(c)
	switch c.Kind {
	case parse.NotStorage, parse.Trivial:
		base.Kind, base.Reason = string(c.Kind), c.Reason
		base.finish()
		return base
	case parse.NotEstimated:
		base.Kind, base.Reason = string(c.Kind), c.Reason
		if strings.HasPrefix(c.Name, "batch-operations") {
			e.batchOperations(base, c)
		}
		base.finish()
		return base
	}
	e.forceClass = ""
	main := e.run(c)
	unknownClass := false
	for _, bk := range main.Buckets {
		if !bk.ClassKnown {
			unknownClass = true
		}
	}
	if !unknownClass || main.Kind != "estimated" {
		return main
	}
	// Storage class unknown: price every class, report Standard as expected and the range.
	var parts []string
	var lo, hi float64 = math.MaxFloat64, 0
	for _, cl := range allClasses {
		e.forceClass = cl
		b := e.run(c)
		if b.Expected < lo {
			lo = b.Expected
		}
		if b.Worst > hi {
			hi = b.Worst
		}
		parts = append(parts, fmt.Sprintf("%s %s", strings.ToLower(cl), Money(b.Expected)))
		if cl == "STANDARD" {
			main = b
		}
	}
	e.forceClass = ""
	main.Min, main.Worst = lo, hi
	main.lower(Low)
	main.Confidence = Low
	main.BigGap = bigGap(main.Expected, main.Worst)
	msg := fmt.Sprintf("Storage class unknown: this could cost %s to %s (%s). The expected total assumes Standard, the default for new buckets. Run with --class, or grant storage.buckets.get.",
		Money(lo), Money(hi), strings.Join(parts, ", "))
	main.Warnings = append([]string{msg}, main.Warnings...)
	if main.BigGap {
		main.warn(fmt.Sprintf("BIG GAP: the worst case (%s) is far above the expected total (%s).", Money(main.Worst), Money(main.Expected)))
	}
	return main
}

func (e *Estimator) newBill(c *parse.Command) *Bill {
	b := &Bill{Command: c.String(), Currency: "USD", PricesFetched: e.P.File.Fetched, PricesSource: "Cloud Billing Catalog API"}
	if c.Kind == parse.NotStorage {
		b.Command = strings.Join(c.Args, " ")
	}
	if t := e.P.File.FetchedTime(); !t.IsZero() && e.Now.Sub(t) > 45*24*time.Hour {
		b.warn(fmt.Sprintf("Prices are %d days old (fetched %s). Run `gcost update` to refresh them.", int(e.Now.Sub(t).Hours()/24), t.Format("2006-01-02")))
	}
	return b
}

func (e *Estimator) run(c *parse.Command) *Bill {
	b := e.newBill(c)
	b.Kind = "estimated"
	e.b = b
	e.shellInputs(c)
	c = shellURLs(c)
	for _, u := range c.Unknown {
		b.NotEstimated = append(b.NotEstimated, "flag "+u+": gcost doesn't know it, and estimated the command without it")
		b.lower(Medium)
	}
	if strings.Contains(c.Flag("additional-headers"), "x-goog-user-project") || c.Flag("billing-project") != "" {
		b.assume("Charges go to the billing project you named; prices are the same.")
	}
	switch c.Name {
	case "cp":
		e.copyCmd(c, false)
	case "mv":
		e.copyCmd(c, true)
	case "rsync":
		e.rsync(c)
	case "ls", "objects list", "buckets list":
		e.ls(c)
	case "du":
		e.du(c)
	case "rm":
		e.rm(c)
	case "cat":
		e.cat(c)
	case "objects update":
		e.objectsUpdate(c)
	case "objects compose":
		e.compose(c)
	case "buckets update":
		e.bucketsUpdate(c)
	case "buckets relocate":
		e.bucketsRelocate(c)
	case "restore":
		e.restore(c)
	default:
		b.Kind, b.Reason = "not-estimated", "gcost doesn't price "+c.Name+" yet"
	}
	for name, r := range e.cache {
		_ = name
		if r.lookups > 0 && r.bk.ClassKnown {
			e.opLine(Line{What: "Bucket lookup gs://" + r.bk.Name + " (buckets.get)", Lookup: true, Rule: "op-rate-by-class"},
				"storage.buckets.get", r.bk, r.bk.Class, float64(r.lookups), float64(r.lookups), false)
		}
	}
	b.unknown("Free-tier use this month (5,000 Class A, 50,000 Class B, 5 GB-months, 100 GB egress in us-west1, us-central1 and us-east1); gcost never subtracts it.")
	b.unknown("Discounts, committed-use or negotiated prices, and taxes.")
	b.finish()
	return b
}

// ---- facts with fallbacks ----

func (e *Estimator) bucket(name string) *facts.Bucket {
	r, ok := e.cache[name]
	if !ok {
		r = e.resolve(name)
		e.cache[name] = r
	}
	for _, n := range r.notes {
		n(e.b)
	}
	bk := *r.bk
	if !bk.ClassKnown && e.forceClass != "" {
		bk.Class = e.forceClass
	}
	for _, have := range e.b.Buckets {
		if have.Name == bk.Name {
			return have
		}
	}
	e.b.Buckets = append(e.b.Buckets, &bk)
	return &bk
}

func (e *Estimator) resolve(name string) *resolved {
	r := &resolved{}
	note := func(f func(*Bill)) { r.notes = append(r.notes, f) }
	var bk *facts.Bucket
	if shellWord(name) {
		// No bucket has this name: describing it would only fail.
		note(func(b *Bill) {
			b.assume("gs://" + name + " is a shell variable or command gcost can't see; its settings are assumed.")
		})
	} else if e.Ov.NoLookup {
		note(func(b *Bill) { b.assume("--offline: gcost made no lookups.") })
	} else if e.bucketsLooked >= MaxBucketLookups {
		note(func(b *Bill) {
			b.assume(fmt.Sprintf("gcost reads the settings of at most %d buckets per estimate; gs://%s's are assumed.", MaxBucketLookups, name))
		})
	} else {
		e.bucketsLooked++
		got, err := e.F.Bucket(name)
		if err == nil {
			bk, r.lookups, r.found = got, got.LookupOps, true
		} else {
			msg := err.Error()
			switch facts.Kind(err) {
			case facts.Denied:
				note(func(b *Bill) {
					b.missing("storage.buckets.get", "the bucket's storage class, location and soft-delete setting (gs://"+name+")")
					b.warn("Couldn't read gs://" + name + "'s settings: permission denied.")
				})
			case facts.NoGcloud:
				note(func(b *Bill) {
					b.warn("gcloud not found: estimating from the command and local files alone. Install the Google Cloud CLI to run commands and read bucket settings.")
				})
			case facts.NotSignedIn:
				note(func(b *Bill) {
					b.warn("gcloud isn't signed in, so gcost couldn't read gs://" + name + "'s settings. Run `gcloud auth login`.")
				})
			case facts.NotFound:
				note(func(b *Bill) { b.warn("gs://" + name + " wasn't found (a typo, or a bucket not created yet).") })
			default:
				note(func(b *Bill) { b.warn("Couldn't read gs://" + name + "'s settings: " + msg) })
			}
		}
	}
	if bk == nil {
		bk = &facts.Bucket{Name: name, SoftDeleteDays: -1, Objects: -1, Bytes: -1, SoftDeleted: -1}
	}
	var src []string
	if bk.Source != "" {
		src = append(src, bk.Source)
	}
	if e.Ov.Class != "" {
		cl := pricing.NormalizeClass(e.Ov.Class)
		if bk.ClassKnown && cl != bk.Class {
			note(func(b *Bill) {
				b.warn(fmt.Sprintf("--class %s differs from the bucket's own default class %s; using --class.", cl, bk.Class))
			})
		}
		bk.Class, bk.ClassKnown = cl, true
		src = append(src, "--class")
	}
	if e.Ov.Location != "" {
		bk.Location, bk.LocationKnown = pricing.ParseLocation(e.Ov.Location, e.Ov.LocationType), true
		src = append(src, "--location")
	}
	if !bk.ClassKnown || !bk.LocationKnown {
		if tf := e.F.Terraform(name); tf != nil {
			if !bk.ClassKnown && tf.ClassKnown {
				bk.Class, bk.ClassKnown = tf.Class, true
			}
			if !bk.LocationKnown && tf.LocationKnown {
				bk.Location, bk.LocationKnown = tf.Location, true
			}
			src = append(src, tf.Source)
			note(func(b *Bill) {
				b.assume("gs://" + name + " is as declared in " + tf.Source + "; the live bucket may differ.")
				b.lower(Medium)
			})
		}
	}
	if !r.found {
		note(func(b *Bill) { b.lower(Medium) })
	}
	if !bk.LocationKnown {
		bk.Location = pricing.Location{Name: "us-central1", Type: "region"}
		note(func(b *Bill) {
			b.assume("gs://" + name + " is a single region (us-central1). Dual- and multi-region buckets cost up to twice as much per write and add replication. Pass --location.")
		})
	}
	if !bk.ClassKnown {
		bk.Class = "STANDARD"
		note(func(b *Bill) { b.lower(Low) })
	}
	if e.Ov.SoftDeleteDays >= 0 {
		bk.SoftDeleteDays = e.Ov.SoftDeleteDays
	} else if bk.SoftDeleteDays < 0 {
		bk.SoftDeleteDays = float64(e.O.SoftDeleteDefaultDays)
		note(func(b *Bill) {
			b.assume(fmt.Sprintf("gs://%s keeps deleted objects for %d days (Google's default for new buckets).", name, e.O.SoftDeleteDefaultDays))
		})
	}
	if len(src) == 0 {
		src = []string{"nothing (all assumed)"}
	}
	bk.Source = strings.Join(src, ", ")
	r.bk = bk
	return r
}

// counts makes sure a bucket's object count is known, or warns. It reports whether it is known.
func (e *Estimator) counts(bk *facts.Bucket) bool { return e.countsMaybe(bk, false) }

// countsMaybe with quiet=true tries the lookup but doesn't warn or lower confidence when it fails
// (for uploads, where the count only matters for name collisions).
func (e *Estimator) countsMaybe(bk *facts.Bucket, quiet bool) bool {
	r := e.cache[bk.Name]
	if e.Ov.Objects >= 0 {
		bk.Objects, r.bk.Objects = e.Ov.Objects, e.Ov.Objects
		if e.Ov.Bytes >= 0 {
			bk.Bytes, r.bk.Bytes = e.Ov.Bytes, e.Ov.Bytes
		} else if e.Ov.Objects == 0 {
			bk.Bytes, r.bk.Bytes = 0, 0
		}
		e.b.assume(fmt.Sprintf("gs://%s holds %s objects (--objects).", bk.Name, commas(e.Ov.Objects)))
		if bk.Bytes < 0 {
			e.b.CountUnknown = true
			e.b.unknown("The total size of gs://" + bk.Name + " (pass --bytes).")
		}
		return true
	}
	if !r.countsTried {
		r.countsTried = true
		if r.found && !e.Ov.NoLookup {
			err := e.F.Counts(r.bk)
			r.countsOK = err == nil
			name := bk.Name
			switch facts.Kind(err) {
			case "":
			case facts.Denied:
				r.notes = append(r.notes, func(b *Bill) {
					b.missing("monitoring.timeSeries.list", "the object count and size of gs://"+name+" from Cloud Monitoring, without listing it")
				})
			case facts.APIOff:
				r.notes = append(r.notes, func(b *Bill) {
					b.warn("The Cloud Monitoring API is off in gs://" + name + "'s project, so its object count is unknown. Turning it on is free.")
				})
			default:
				msg := err.Error()
				r.notes = append(r.notes, func(b *Bill) { b.warn("Couldn't read gs://" + name + "'s object count: " + msg) })
			}
			if r.countsOK && r.bk.CountsCached != "" {
				age := r.bk.CountsCached
				r.notes = append(r.notes, func(b *Bill) {
					b.assume("gs://" + name + "'s object count is " + age + " (GCOST_CACHE_TTL; --refresh to read it again).")
				})
			}
			if r.countsOK {
				if t, err := time.Parse(time.RFC3339, r.bk.CountsAsOf); err == nil && e.Now.Sub(t) > 24*time.Hour {
					age := int(e.Now.Sub(t).Hours())
					r.notes = append(r.notes, func(b *Bill) {
						b.warn(fmt.Sprintf("gs://%s's object count is %d hours old.", name, age))
						b.lower(Medium)
					})
				}
			}
		}
	}
	for _, n := range r.notes {
		n(e.b)
	}
	bk.Objects, bk.Bytes, bk.SoftDeleted, bk.CountsAsOf = r.bk.Objects, r.bk.Bytes, r.bk.SoftDeleted, r.bk.CountsAsOf
	if r.countsOK && bk.Objects >= 0 {
		return true
	}
	if quiet {
		return false
	}
	e.b.lower(Low)
	listing, _ := e.P.Op(bk.Location, bk.Class, "A", bk.HNS, bk.Autoclass)
	e.b.warn(fmt.Sprintf("Object count of gs://%s unknown: the expected total leaves out the unknown volume, and the worst case assumes up to %s objects and %s. Listing would tell you, at %s per 1,000 objects (%s for a million). Pass --objects/--bytes, or grant monitoring.timeSeries.list.",
		bk.Name, commas(e.Ov.AssumeMaxObjects), HumanBytes(e.Ov.AssumeMaxBytes), Money(listing.Price), Money(listing.Price*1000)))
	e.b.unknown("How many objects gs://" + bk.Name + " holds, and how big they are.")
	return false
}

// objectSet is a set of cloud objects a command reads: expected and worst-case counts and bytes.
type objectSet struct {
	n, worstN     float64
	bytes, worstB float64
	class         string
	multi         bool
	created       time.Time // single object only
}

func (e *Estimator) objects(c *parse.Command, url string) (*facts.Bucket, objectSet) {
	bname, obj := parse.SplitURL(url)
	bk := e.bucket(bname)
	multi := c.Recursive() || parse.HasWildcard(url) || obj == "" || strings.HasSuffix(obj, "/") || c.Has("read-paths-from-stdin")
	if !multi && !e.Ov.NoLookup {
		o, err := e.object(url)
		if err == nil {
			if o.FromCache != "" {
				e.b.assume("The size, class and age of " + url + " are " + o.FromCache + ".")
			} else {
				e.opLine(Line{What: "Object lookup " + url + " (objects.get)", Lookup: true}, "storage.objects.get", bk, o.Class, 1, 1, false)
			}
			return bk, objectSet{n: 1, worstN: 1, bytes: float64(o.Size), worstB: float64(o.Size), class: o.Class, created: o.Created}
		}
		if err == errCapped {
			// Past the cap: the average size of those described, at worst the whole bucket.
			avg := 0.0
			if e.objsLooked > 0 {
				avg = e.objSizes / float64(e.objsLooked)
			}
			worst := float64(5 << 40)
			if bk.Bytes >= 0 {
				worst = float64(bk.Bytes)
			}
			e.b.assume(fmt.Sprintf("gcost reads the metadata of at most %d named objects per estimate; the others are assumed the average size of those (%s), at worst %s each.", MaxObjectLookups, HumanBytes(int64(avg)), HumanBytes(int64(worst))))
			e.b.lower(Medium)
			return bk, objectSet{n: 1, worstN: 1, bytes: avg, worstB: worst, class: bk.Class}
		}
		if facts.Kind(err) == facts.Denied {
			e.b.missing("storage.objects.get", "the size, class and age of "+url)
		}
		e.b.lower(Medium)
		e.b.CountUnknown = true
		e.b.unknown("The size of " + url + ".")
		return bk, objectSet{n: 1, worstN: 1, bytes: 0, worstB: float64(5 << 40), class: bk.Class}
	}
	known := e.counts(bk)
	s := objectSet{class: bk.Class, multi: true}
	if known {
		s.n, s.worstN = float64(bk.Objects), float64(bk.Objects)
		if bk.Bytes >= 0 {
			s.bytes, s.worstB = float64(bk.Bytes), float64(bk.Bytes)
		} else {
			s.worstB = float64(e.Ov.AssumeMaxBytes)
		}
		if obj != "" && obj != "**" && obj != "*" {
			// A prefix or pattern: gcost can't count part of a bucket without listing.
			s.n, s.bytes = 0, 0
			e.b.lower(Medium)
			e.b.assume("gcost can't count objects under a prefix or pattern without listing; the worst case is the whole bucket (" + commas(bk.Objects) + " objects).")
			e.b.CountUnknown = true
			e.b.unknown("How many objects match " + url + ".")
		}
	} else {
		s.worstN, s.worstB = float64(e.Ov.AssumeMaxObjects), float64(e.Ov.AssumeMaxBytes)
	}
	return bk, s
}

// local sizes local paths: the files a command uploads (source), or the ones already at a
// download's destination. unseen reports sources gcost couldn't look at: `-` (stdin), a shell
// variable or command, a path that doesn't exist (yet), a glob that matches nothing, or a
// relative path after a cd gcost couldn't follow. Each is listed in the bill's Unresolved.
func (e *Estimator) local(paths []string, recursive, source bool) (l *facts.Local, unseen bool) {
	if e.Ov.LocalFiles >= 0 {
		l := &facts.Local{Files: e.Ov.LocalFiles, Bytes: max64(e.Ov.LocalBytes, 0), Assumed: true}
		e.b.Local = l
		e.b.assume(fmt.Sprintf("%s local files totalling %s, all the same size (--local-files/--local-bytes).", commas(l.Files), HumanBytes(l.Bytes)))
		return l, false
	}
	var look []string
	written := map[string]string{} // path looked at -> as written
	for _, p := range paths {
		q := strings.TrimPrefix(p, "file://")
		switch {
		case q == "-":
			if source {
				e.b.unresolved("`-` (stdin)")
				unseen = true
			}
			continue
		case shellWord(q):
			unseen = unseen || source // already listed from the command line
			continue
		}
		if q == "~" || strings.HasPrefix(q, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				q = filepath.Join(home, q[1:])
			}
		}
		if !filepath.IsAbs(q) {
			if e.Ov.DirUnknown != "" {
				if source {
					e.b.unresolved("`" + p + "` (after `" + e.Ov.DirUnknown + "`)")
					unseen = true
				}
				continue
			}
			if e.Ov.Dir != "" {
				q = filepath.Join(e.Ov.Dir, q)
			}
		}
		written[q] = p
		look = append(look, q)
	}
	l = &facts.Local{}
	var err error
	if len(look) > 0 {
		l, err = e.walk(look, recursive)
	}
	if err != nil {
		e.b.warn("Couldn't read local files: " + err.Error())
		e.b.lower(Low)
		l = &facts.Local{}
	}
	if l.Truncated {
		e.b.warn(fmt.Sprintf("gcost stopped walking the local files after %s: at least %s files, %s; there may be more. Pass --local-files/--local-bytes for a big tree.",
			l.Stopped, commas(l.Files), HumanBytes(l.Bytes)))
		e.b.unknown("How many local files there are past the first " + commas(l.Files) + ".")
		e.b.lower(Low)
		if source {
			// Never pass at the partial count: what lies past it is unknown, like a missing source.
			e.b.unresolved("the local files past the first " + commas(l.Files) + " (gcost stopped counting after " + l.Stopped + "; the worst case shown is not a bound)")
			unseen = true
		}
	}
	for _, m := range l.Missing {
		name := m
		if w, ok := written[m]; ok {
			name = w
		}
		where := ""
		if e.Ov.Dir != "" && !filepath.IsAbs(name) {
			where = " in " + e.Ov.Dir
		}
		e.b.warn("Local path not found: " + name + where)
		e.b.lower(Medium)
		if source {
			e.b.unresolved("`" + name + "` (not found" + where + ")")
			unseen = true
		}
	}
	e.b.Local = l
	return l, unseen
}

// shellWord reports a word the shell would expand: a variable, a command substitution or
// backticks. gcost sees it as written, never its value.
func shellWord(w string) bool { return strings.ContainsAny(w, "$`") }

// shellURLs prices a whole argument in a variable ($U, `cmd`) as a bucket gcost can't see, where
// it may be one: any argument of ls, rm, cat, du and the like, and the destination of a copy from
// local files (an upload; a local copy would be free). Sources of a copy stay local paths, which
// are unseen and widen the upload's worst case.
func shellURLs(c *parse.Command) *parse.Command {
	whole := func(a string) bool { return strings.HasPrefix(a, "$") || strings.HasPrefix(a, "`") }
	args := append([]string(nil), c.Args...)
	changed := false
	switch c.Name {
	case "cp", "mv", "rsync":
		if n := len(args); n >= 2 && whole(args[n-1]) {
			local := true
			for _, a := range args[:n-1] {
				if parse.IsCloud(a) {
					local = false
				}
			}
			if local {
				args[n-1], changed = "gs://"+args[n-1], true
			}
		}
	default:
		for i, a := range args {
			if whole(a) {
				args[i], changed = "gs://"+a, true
			}
		}
	}
	if !changed {
		return c
	}
	cc := *c
	cc.Args = args
	return &cc
}

// shellInputs lists the command's words that are shell variables or commands. A local
// destination is left out (where files land doesn't change the price), unless it may be a
// bucket: one that starts with the variable.
func (e *Estimator) shellInputs(c *parse.Command) {
	hasDst := c.Name == "cp" || c.Name == "mv" || c.Name == "rsync"
	for i, a := range c.Args {
		if !shellWord(a) {
			continue
		}
		if hasDst && i == len(c.Args)-1 && !parse.IsCloud(a) && !strings.HasPrefix(a, "$") && !strings.HasPrefix(a, "`") {
			continue
		}
		e.b.unresolved("`" + a + "`")
	}
	var names []string
	for k, v := range c.Flags {
		if shellWord(v) {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, k := range names {
		e.b.unresolved("`--" + k + "=" + c.Flags[k] + "`")
	}
	for _, u := range c.Unclear {
		e.b.unresolved("`" + u + "` (gcost doesn't know that flag, or whether it takes the next word)")
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ---- line helpers ----

// opLine adds count operations of a method, priced at the class for the bucket's location.
func (e *Estimator) opLine(l Line, method string, bk *facts.Bucket, class string, count, worst float64, retry bool) {
	cls := e.O.Class(method)
	if l.Rule == "" {
		l.Rule = "op-classes"
	}
	l.Source = e.O.URL(l.Rule)
	l.Unit = "operations"
	l.Count, l.WorstCount = count, worst
	if retry {
		l.WorstCount = math.Ceil(worst * (1 + e.O.WorstCase.RetryFraction))
	}
	if cls == "free" {
		l.SKUName = "free operation"
		e.b.add(l)
		return
	}
	if cls == "" {
		e.b.NotEstimated = append(e.b.NotEstimated, "method "+method+" is not in data/ops.yaml")
		return
	}
	rate, err := e.P.Op(bk.Location, class, cls, bk.HNS, bk.Autoclass)
	if err != nil {
		e.b.NotEstimated = append(e.b.NotEstimated, l.What+": "+err.Error())
		e.b.lower(Medium)
		return
	}
	l.UnitPrice, l.SKU, l.SKUName = rate.Price, rate.SKU, rate.Description
	e.b.add(l)
}

// standardOp prices an operation at the Standard rate (bucket listing, restores).
func (e *Estimator) standardOp(l Line, method string, loc pricing.Location, count, worst float64) {
	fake := &facts.Bucket{Location: loc, Class: "STANDARD"}
	e.opLine(l, method, fake, "STANDARD", count, worst, false)
}

func (e *Estimator) dataLine(l Line, rate pricing.Rate, err error, gib, worstGib float64) {
	if err != nil {
		e.b.NotEstimated = append(e.b.NotEstimated, l.What+": "+err.Error())
		e.b.lower(Medium)
		return
	}
	if gib == 0 && worstGib == 0 {
		return
	}
	l.Source = e.O.URL(l.Rule)
	l.Count, l.WorstCount = gib, worstGib
	if l.Unit == "" {
		l.Unit = "GiB"
	}
	l.UnitPrice, l.SKU, l.SKUName = rate.Price, rate.SKU, rate.Description
	l.Cost = rate.Charge(gib)
	l.WorstCost = rate.Charge(math.Max(gib, worstGib))
	if l.WorstCount < l.Count {
		l.WorstCount = l.Count
	}
	if l.UnitPrice == 0 && rate.SKU == "" {
		return // free: same location, single region, Standard retrieval
	}
	e.b.Lines = append(e.b.Lines, l)
}

func gib(bytes float64) float64 { return bytes / pricing.GiB }

// committed adds the minimum-duration storage for data written into a cold class.
func (e *Estimator) committed(bk *facts.Bucket, class string, bytes, worstBytes float64) {
	days := e.O.MinDays(class)
	if days == 0 || bk.Autoclass || bytes+worstBytes == 0 {
		return
	}
	rate, err := e.P.EarlyDelete(bk.Location, class)
	e.dataLine(Line{
		What: fmt.Sprintf("Minimum storage: %d days of %s", days, strings.ToLower(class)), Committed: true, Unit: "GiB-days", Rule: "minimum-duration",
		Note: fmt.Sprintf("%s storage is billed for at least %d days, even if deleted sooner", strings.ToLower(class), days),
	}, rate, err, gib(bytes)*float64(days), gib(worstBytes)*float64(days))
}

func (e *Estimator) monthly(bk *facts.Bucket, class string, bytes float64) {
	if rate, err := e.P.Storage(bk.Location, class); err == nil {
		e.b.MonthlyStorage += gib(bytes) * rate.Price
	}
}

// softDelete adds the storage that soft delete keeps billing after a delete or replace.
func (e *Estimator) softDelete(bk *facts.Bucket, class string, bytes, worstBytes float64, what string) {
	if bk.SoftDeleteDays <= 0 || bytes+worstBytes == 0 {
		return
	}
	rate, err := e.P.Storage(bk.Location, class)
	if err == nil {
		rate.Price = rate.Price * 12 / 365 // per GiB-day
		rate.Tiers = nil
	}
	e.dataLine(Line{What: fmt.Sprintf("Soft-deleted %s kept %g days", what, bk.SoftDeleteDays), Unit: "GiB-days", Rule: "soft-delete"},
		rate, err, gib(bytes)*bk.SoftDeleteDays, gib(worstBytes)*bk.SoftDeleteDays)
}

// earlyDelete adds the early-delete charge for removing or replacing cold objects.
// expDays and worstDays are the days of minimum storage still owed.
func (e *Estimator) earlyDelete(bk *facts.Bucket, class string, bytes, worstBytes, expDays, worstDays float64, what string) {
	if e.O.MinDays(class) == 0 || bk.Autoclass || worstBytes*worstDays == 0 {
		return
	}
	rate, err := e.P.EarlyDelete(bk.Location, class)
	e.dataLine(Line{What: "Early delete: " + what, Unit: "GiB-days", Rule: "minimum-duration"},
		rate, err, gib(bytes)*expDays, gib(worstBytes)*worstDays)
}

func (e *Estimator) gcloudInt(prop string, def int64) int64 {
	if v, ok := e.F.Gcloud()[prop]; ok {
		if n, err := parseSize(v); err == nil {
			e.b.assume(fmt.Sprintf("Your gcloud setting storage/%s = %s.", prop, v))
			return n
		}
	}
	return def
}

// parseSize reads gcloud's human sizes: 150M, 8Mi, 1G, 1048576.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	for _, u := range []struct {
		suf string
		m   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30},
		{"KB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30}, {"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"B", 1}} {
		if strings.HasSuffix(s, u.suf) {
			mult, s = u.m, strings.TrimSuffix(s, u.suf)
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int64(f * float64(mult)), nil
}

func ceilDiv(n, d float64) float64 {
	if n <= 0 {
		return 0
	}
	return math.Ceil(n / d)
}
