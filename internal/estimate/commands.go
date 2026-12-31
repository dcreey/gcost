package estimate

import (
	"fmt"
	"math"
	"strings"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/pricing"
)

func (e *Estimator) notEstimated(why string) {
	e.b.Kind, e.b.Reason = "not-estimated", why
}

// destClass is the class new objects get: --storage-class, else the bucket's default
// (Autoclass buckets start every object in Standard).
func destClass(c *parse.Command, bk *facts.Bucket) string {
	if s := c.Flag("storage-class"); s != "" {
		return pricing.NormalizeClass(s)
	}
	if bk.Autoclass {
		return "STANDARD"
	}
	return bk.Class
}

func (e *Estimator) copyCmd(c *parse.Command, move bool) {
	args := c.Args
	if c.Has("read-paths-from-stdin") {
		if len(args) < 1 {
			e.notEstimated("no destination given")
			return
		}
		e.b.NotEstimated = append(e.b.NotEstimated, "sources read from stdin: gcost can't see them, so the volume below is the bucket ceiling")
		e.b.lower(Low)
	} else if len(args) < 2 {
		e.notEstimated("cp needs a source and a destination")
		return
	}
	dst := args[len(args)-1]
	srcs := args[:len(args)-1]
	var local, cloud []string
	for _, s := range srcs {
		switch {
		case parse.IsCloud(s):
			cloud = append(cloud, s)
		case parse.IsOtherCloud(s):
			e.b.NotEstimated = append(e.b.NotEstimated, "source "+s+": gcost prices Cloud Storage only")
			e.b.lower(Medium)
		default:
			local = append(local, s)
		}
	}
	if parse.IsOtherCloud(dst) {
		e.notEstimated("destination " + dst + " is not Cloud Storage")
		return
	}
	if c.Has("daisy-chain") {
		e.b.assume("--daisy-chain: data is downloaded and re-uploaded by this machine, so cloud-to-cloud copies pay internet egress, not inter-region transfer.")
	}
	switch {
	case parse.IsCloud(dst):
		if len(local) > 0 {
			if len(srcs) > 1 {
				dbk := e.bucket(bucketOf(dst))
				e.opLine(Line{What: "gcloud checks the destination " + dst + " is a folder (objects.list)", Rule: "gcloud-checks"}, "storage.objects.list", dbk, dbk.Class, 1, 1, false)
			}
			e.upload(c, local, dst)
			if move {
				e.b.add(Line{What: "Delete local files after upload", Unit: "operations", Count: float64(e.b.Local.Files), Note: "local, free"})
			}
		}
		for _, s := range cloud {
			e.cloudCopy(c, s, dst, move)
		}
		if len(local) == 0 && len(cloud) == 0 && c.Has("read-paths-from-stdin") {
			e.upload(c, nil, dst)
		}
	default:
		if len(local) > 0 && len(cloud) == 0 {
			e.notEstimated("a local-to-local copy doesn't touch Cloud Storage")
			return
		}
		for _, s := range cloud {
			e.download(c, s, move)
		}
	}
}

func bucketOf(u string) string { b, _ := parse.SplitURL(u); return b }

// upload prices local files written to a bucket.
func (e *Estimator) upload(c *parse.Command, paths []string, dst string) {
	bk := e.bucket(bucketOf(dst))
	class := destClass(c, bk)
	e.countsMaybe(bk, true)
	l, unseen := e.local(paths, c.Recursive(), true)
	g := e.O.Gcloud
	resumable := e.gcloudInt("resumable_threshold", g.ResumableThreshold)
	pcuThreshold := e.gcloudInt("parallel_composite_upload_threshold", g.ParallelCompositeThreshold)
	pcuSize := e.gcloudInt("parallel_composite_upload_component_size", g.ParallelCompositeComponentSize)
	pcuEnabled := strings.ToLower(e.F.Gcloud()["parallel_composite_upload_enabled"]) != "false"
	compat := strings.ToLower(e.F.Gcloud()["parallel_composite_upload_compatibility_check"]) != "false"
	pcuOK := pcuEnabled && (!compat || (class == "STANDARD" && (bk.Class == "STANDARD" || c.Flag("storage-class") != "") && !bk.Retention && !bk.EventHold))
	if pcuEnabled && compat && !bk.ClassKnown {
		pcuOK = class == "STANDARD"
	}

	var simple, resum, composite, parts float64
	var compositeBytes float64
	classify := func(s int64, w float64) {
		switch {
		case pcuOK && s >= pcuThreshold:
			n := math.Min(math.Ceil(float64(s)/float64(pcuSize)), float64(g.MaxComposeComponents))
			composite += w
			parts += n * w
			compositeBytes += float64(s) * w
		case s > resumable:
			resum += w
		default:
			simple += w
		}
	}
	if l.Sizes == nil && l.Assumed && l.Files > 0 {
		classify(l.Bytes/l.Files, float64(l.Files)) // --local-files: all the same size
	}
	for _, s := range l.Sizes {
		classify(s, 1)
	}
	files, bytes := float64(l.Files), float64(l.Bytes)
	if c.Has("read-paths-from-stdin") && files == 0 {
		e.b.unknown("Which files stdin will name.")
		e.b.unresolved("the file list on stdin (--read-paths-from-stdin)")
		unseen = true
		files, bytes = 0, 0
	}
	if files == 0 && !unseen {
		e.b.warn("No local files found to upload.")
	}
	// What gcost couldn't see may be anything: the worst case adds the most it assumes.
	worstFiles, worstBytes := files, bytes
	if unseen {
		worstFiles += float64(e.Ov.AssumeMaxObjects)
		worstBytes += float64(e.Ov.AssumeMaxBytes)
		e.b.assume(fmt.Sprintf("gcost can't see some of the files to upload; the worst case adds up to %s files and %s.", commas(e.Ov.AssumeMaxObjects), HumanBytes(e.Ov.AssumeMaxBytes)))
	}

	// no-clobber: one get per file; a 404 for a new name isn't billed.
	existing, existingWorst := 0.0, worstFiles
	if bk.Objects > 0 {
		existing = math.Min(files, float64(bk.Objects))
	} else if bk.Objects < 0 {
		existing = 0
	}
	if c.Has("no-clobber") {
		e.opLine(Line{What: "Existence checks for --no-clobber (objects.get)", Rule: "retries",
			Note: "billed only for names that already exist (a 404 isn't billed); those files are skipped"},
			"storage.objects.get", bk, class, existing, existingWorst, false)
	}
	if simple+resum > 0 || unseen {
		what := fmt.Sprintf("Uploads, 1 per file (objects.insert): %s one-shot", commas(int64(simple)))
		if resum > 0 {
			what += fmt.Sprintf(", %s resumable", commas(int64(resum)))
		}
		e.opLine(Line{What: what, Rule: "resumable"}, "storage.objects.insert", bk, class, simple+resum, simple+resum+worstFiles-files, true)
	}
	if composite > 0 {
		e.opLine(Line{What: fmt.Sprintf("Parallel composite upload parts (%s files)", commas(int64(composite))), Rule: "composite"},
			"storage.objects.insert", bk, "STANDARD", parts, parts, true)
		e.opLine(Line{What: "Compose the parts (objects.compose)", Rule: "composite"}, "storage.objects.compose", bk, class, composite, composite, true)
		e.opLine(Line{What: "Delete the parts (objects.delete)", Rule: "composite"}, "storage.objects.delete", bk, "STANDARD", parts, parts, false)
		e.opLine(Line{What: "Bucket check before composite uploads (buckets.get)", Rule: "composite"}, "storage.buckets.get", bk, bk.Class, 1, 1, false)
		e.softDelete(bk, "STANDARD", compositeBytes, compositeBytes, "composite parts")
	}
	e.b.add(Line{What: "Upload bandwidth (ingress)", Unit: "GiB", Count: gib(bytes), Rule: "egress-internet"})
	rep, err := e.P.Replication(bk.Location, bk.Turbo)
	e.dataLine(Line{What: "Replication into " + bk.Location.Type + " " + bk.Location.Name, Rule: "replication"}, rep, err, gib(bytes), gib(worstBytes)*(1+e.O.WorstCase.RetryFraction))
	e.committed(bk, class, bytes, worstBytes)
	e.monthly(bk, class, bytes)

	// Replacing existing objects: early delete for young cold objects, and soft delete.
	if !c.Has("no-clobber") && bk.Objects != 0 {
		minDays := float64(e.O.MinDays(bk.Class))
		e.earlyDelete(bk, bk.Class, 0, bytes, 0, math.Max(0, minDays-bk.SoftDeleteDays), "if names collide with existing young objects")
		e.softDelete(bk, bk.Class, 0, bytes, "replaced objects, if names collide")
		if bk.Objects < 0 {
			e.b.unknown("Whether any destination names already exist (replacing a young Nearline, Coldline or Archive object adds an early-delete charge).")
		} else {
			e.b.unknown("Whether any of the bucket's " + commas(bk.Objects) + " objects have the same names (replacing a young cold object adds an early-delete charge).")
		}
	}
	if class == "ARCHIVE" || class == "COLDLINE" {
		e.b.warn(fmt.Sprintf("Writing to %s: each write costs %s as much as Standard, and every file is billed for %d days. Standard is cheaper for anything written often or kept briefly; pack small files into one archive first.",
			strings.ToLower(class), ratio(e, bk, class), e.O.MinDays(class)))
	}
	if files > 1000 && l.Files > 0 && bytes/files < 10e6 {
		tarOps, _ := e.P.Op(bk.Location, class, "A", bk.HNS, bk.Autoclass)
		e.b.warn(fmt.Sprintf("%s small files (average %s). Packed into one archive they would be 1 write (%s) instead of %s.",
			commas(int64(files)), HumanBytes(int64(bytes/files)), Money(tarOps.Price), Money(tarOps.Price*files)))
	}
}

func ratio(e *Estimator, bk *facts.Bucket, class string) string {
	a, err1 := e.P.Op(bk.Location, class, "A", bk.HNS, false)
	s, err2 := e.P.Op(bk.Location, "STANDARD", "A", bk.HNS, false)
	if err1 != nil || err2 != nil || s.Price == 0 {
		return "several times"
	}
	return fmt.Sprintf("%g times", math.Round(a.Price/s.Price*10)/10)
}

// listing adds object-listing pages for a bucket.
func (e *Estimator) listing(bk *facts.Bucket, what string, entries, worstEntries float64) {
	page := float64(e.O.ListPageSize)
	n, w := ceilDiv(entries, page), ceilDiv(worstEntries, page)
	// A listing is at least one page, even of nothing (or of a prefix gcost can't count).
	n, w = math.Max(n, 1), math.Max(w, 1)
	e.opLine(Line{What: what + " (objects.list, 1,000 per page)", Rule: "listing-pages"}, "storage.objects.list", bk, bk.Class, n, w, false)
}

// expand adds gcloud's listing to expand a prefix it was given with -r (gs://b/photos): one
// page with a delimiter, before the listing of the objects. Seen with gcloud 588 in emulator/.
func (e *Estimator) expand(c *parse.Command, bk *facts.Bucket, url string) {
	_, obj := parse.SplitURL(url)
	if !c.Recursive() || obj == "" || obj == "*" || obj == "**" || parse.HasWildcard(url) {
		return
	}
	e.opLine(Line{What: "gcloud expands the prefix " + url + " (objects.list with a delimiter)", Rule: "gcloud-checks"}, "storage.objects.list", bk, bk.Class, 1, 1, false)
}

// named adds gcloud's own metadata read of a named object (no wildcard, no -r): gcloud gets the
// object's metadata (one objects.get) before it downloads, reads, copies or deletes it. A
// listing gives that metadata for wildcards and -r instead. Seen with gcloud 588 in emulator/.
func (e *Estimator) named(bk *facts.Bucket, s objectSet, url string) {
	if s.multi {
		return
	}
	e.opLine(Line{What: "gcloud reads the metadata of " + url + " first (objects.get)", Rule: "named-objects"}, "storage.objects.get", bk, s.class, s.n, s.worstN, false)
}

// download prices reading cloud objects to this machine.
func (e *Estimator) download(c *parse.Command, src string, move bool) {
	bk, s := e.objects(c, src)
	if s.multi {
		e.listing(bk, "List "+src, s.n, s.worstN)
		e.expand(c, bk, src)
	}
	e.named(bk, s, src)
	slices := func(n, b float64) float64 {
		if n == 0 {
			return 0
		}
		g := e.O.Gcloud
		thr, maxc := g.SlicedDownloadThresholdSingleFile, g.SlicedDownloadMaxComponentsSingleFile
		if s.multi {
			thr, maxc = g.SlicedDownloadThresholdMultiFile, g.SlicedDownloadMaxComponentsMultiFile
		}
		avg := b / n
		if avg <= float64(thr) {
			return n
		}
		return n * math.Min(math.Ceil(avg/float64(g.SlicedDownloadComponentSize)), float64(maxc))
	}
	e.opLine(Line{What: "Downloads (objects.get; big objects in slices)", Rule: "sliced-download"}, "storage.objects.get", bk, s.class,
		slices(s.n, s.bytes), slices(s.worstN, s.worstB), true)
	e.readCharges(bk, s)
	if move {
		e.deleteCharges(bk, s, "source objects")
	}
}

// readCharges adds retrieval and internet egress for data leaving a bucket to this machine.
func (e *Estimator) readCharges(bk *facts.Bucket, s objectSet) {
	if !bk.Autoclass {
		ret, err := e.P.Retrieval(s.class)
		e.dataLine(Line{What: "Retrieval fee (" + strings.ToLower(s.class) + ")", Rule: "retrieval"}, ret, err, gib(s.bytes), gib(s.worstB))
	}
	if e.Ov.EgressDest == "gcp" {
		e.b.assume("--egress gcp: this machine is in Google Cloud in the bucket's location, so the download is free of egress.")
		return
	}
	eg, err := e.P.InternetEgress(e.Ov.EgressDest)
	e.dataLine(Line{What: "Internet egress to " + e.Ov.EgressDest, Rule: "egress-internet"}, eg, err, gib(s.bytes), gib(s.worstB))
	e.b.assume("This machine is outside Google Cloud (" + e.Ov.EgressDest + "); pass --egress gcp if it runs in the bucket's own region.")
}

// deleteCharges adds what deleting cloud objects costs: free deletes, soft delete, early delete.
func (e *Estimator) deleteCharges(bk *facts.Bucket, s objectSet, what string) {
	e.opLine(Line{What: "Delete " + what + " (objects.delete)", Rule: "op-classes"}, "storage.objects.delete", bk, s.class, s.n, s.worstN, false)
	e.softDelete(bk, s.class, s.bytes, s.worstB, what)
	min := float64(e.O.MinDays(s.class))
	if min == 0 {
		return
	}
	owedWorst := math.Max(0, min-bk.SoftDeleteDays)
	owedExp := 0.0
	expBytes := 0.0
	if !s.created.IsZero() {
		age := e.Now.Sub(s.created).Hours() / 24
		owedExp = math.Max(0, min-age-bk.SoftDeleteDays)
		owedWorst = owedExp
		expBytes = s.bytes
	} else {
		e.b.unknown(fmt.Sprintf("How old the %s are: those younger than %g days add an early-delete charge.", what, min))
	}
	e.earlyDelete(bk, s.class, expBytes, s.worstB, owedExp, owedWorst, what+" younger than the minimum")
}

// cloudCopy prices a bucket-to-bucket copy or move (one rewrite per object).
func (e *Estimator) cloudCopy(c *parse.Command, src, dst string, move bool) {
	sbk, s := e.objects(c, src)
	dbk := e.bucket(bucketOf(dst))
	class := destClass(c, dbk)
	if s.multi {
		// gcloud lists the source twice for a cloud-to-cloud copy (seen in emulator/).
		e.listing(sbk, "List "+src, s.n, s.worstN)
		e.listing(sbk, "gcloud lists "+src+" again", s.n, s.worstN)
		e.expand(c, sbk, src)
	}
	e.named(sbk, s, src)
	if move && !s.multi {
		e.opLine(Line{What: "gcloud checks the names before a move (objects.get)", Rule: "gcloud-checks"}, "storage.objects.get", sbk, sbk.Class, 2, 2, false)
		e.opLine(Line{What: "gcloud lists around the names before a move (objects.list)", Rule: "gcloud-checks"}, "storage.objects.list", sbk, sbk.Class, 4, 4, false)
	}
	e.opLine(Line{What: "Copies (objects.rewrite at the destination class)", Rule: "op-rate-by-class"}, "storage.objects.rewrite", dbk, class, s.n, s.worstN, true)
	if !sbk.Autoclass {
		ret, err := e.P.Retrieval(s.class)
		e.dataLine(Line{What: "Retrieval fee (" + strings.ToLower(s.class) + ")", Rule: "retrieval"}, ret, err, gib(s.bytes), gib(s.worstB))
	}
	if c.Has("daisy-chain") {
		eg, err := e.P.InternetEgress(e.Ov.EgressDest)
		e.dataLine(Line{What: "Internet egress (daisy chain)", Rule: "egress-internet"}, eg, err, gib(s.bytes), gib(s.worstB))
	} else {
		tr, err := e.P.Transfer(sbk.Location, dbk.Location)
		e.dataLine(Line{What: "Transfer " + sbk.Location.Name + " to " + dbk.Location.Name, Rule: "egress-inter-region"}, tr, err, gib(s.bytes), gib(s.worstB))
	}
	rep, err := e.P.Replication(dbk.Location, dbk.Turbo)
	e.dataLine(Line{What: "Replication into " + dbk.Location.Type + " " + dbk.Location.Name, Rule: "replication"}, rep, err, gib(s.bytes), gib(s.worstB))
	e.committed(dbk, class, s.bytes, s.worstB)
	e.monthly(dbk, class, s.bytes)
	if move {
		e.deleteCharges(sbk, s, "source objects")
	}
}

func (e *Estimator) rsync(c *parse.Command) {
	if len(c.Args) != 2 {
		e.notEstimated("rsync needs exactly a source and a destination")
		return
	}
	src, dst := c.Args[0], c.Args[1]
	if parse.IsOtherCloud(src) || parse.IsOtherCloud(dst) {
		e.notEstimated("gcost prices Cloud Storage only")
		return
	}
	del := c.Has("delete-unmatched-destination-objects")
	e.b.warn("rsync lists every object at both ends on every run. For big trees, keep a local manifest of what was uploaded and copy only what changed.")
	switch {
	case !parse.IsCloud(src) && parse.IsCloud(dst):
		dbk := e.bucket(bucketOf(dst))
		known := e.counts(dbk)
		l, unseen := e.local([]string{src}, true, true)
		dn := float64(dbk.Objects)
		if !known {
			dn = 0
		}
		worstList := dn
		if !known {
			worstList = float64(e.Ov.AssumeMaxObjects)
		}
		e.listing(dbk, "List the destination "+dst, dn, worstList)
		class := destClass(c, dbk)
		files, bytes := float64(l.Files), float64(l.Bytes)
		if unseen {
			e.b.assume(fmt.Sprintf("gcost can't see the local source; the worst case is up to %s files and %s.", commas(e.Ov.AssumeMaxObjects), HumanBytes(e.Ov.AssumeMaxBytes)))
		}
		worstFiles, worstBytes := files, bytes
		if unseen {
			worstFiles, worstBytes = files+float64(e.Ov.AssumeMaxObjects), bytes+float64(e.Ov.AssumeMaxBytes)
		}
		changed := files
		if known {
			changed = math.Max(0, files-dn)
			e.b.assume(fmt.Sprintf("Destination objects that match local files are unchanged, so about %s files upload; if dates or sizes differ, all %s do (worst case).", commas(int64(changed)), commas(int64(files))))
		}
		avg := 0.0
		if files > 0 {
			avg = bytes / files
		}
		e.opLine(Line{What: "Uploads of new or changed files (objects.insert)", Rule: "resumable"}, "storage.objects.insert", dbk, class, changed, worstFiles, true)
		rep, err := e.P.Replication(dbk.Location, dbk.Turbo)
		e.dataLine(Line{What: "Replication into " + dbk.Location.Type + " " + dbk.Location.Name, Rule: "replication"}, rep, err, gib(changed*avg), gib(worstBytes))
		e.committed(dbk, class, changed*avg, worstBytes)
		e.monthly(dbk, class, changed*avg)
		if e.O.MinDays(dbk.Class) > 0 {
			e.earlyDelete(dbk, dbk.Class, 0, bytes, 0, math.Max(0, float64(e.O.MinDays(dbk.Class))-dbk.SoftDeleteDays), "replaced objects younger than the minimum")
		}
		if del {
			extra := math.Max(0, dn-files)
			worstExtra := extra
			if !known {
				worstExtra = float64(e.Ov.AssumeMaxObjects)
			}
			avgObj := 0.0
			if dbk.Objects > 0 && dbk.Bytes > 0 {
				avgObj = float64(dbk.Bytes) / float64(dbk.Objects)
			}
			worstBytes := worstExtra * avgObj
			if !known || dbk.Bytes < 0 {
				worstBytes = float64(e.Ov.AssumeMaxBytes)
			}
			e.deleteCharges(dbk, objectSet{n: extra, worstN: worstExtra, bytes: extra * avgObj, worstB: worstBytes, class: dbk.Class}, "unmatched destination objects")
		}
	case parse.IsCloud(src) && !parse.IsCloud(dst):
		sbk := e.bucket(bucketOf(src))
		known := e.counts(sbk)
		l, _ := e.local([]string{dst}, true, false)
		n, b := float64(sbk.Objects), float64(sbk.Bytes)
		wn, wb := n, b
		if !known {
			n, wn = 0, float64(e.Ov.AssumeMaxObjects)
		}
		if !known || b < 0 {
			b, wb = 0, float64(e.Ov.AssumeMaxBytes)
		}
		e.listing(sbk, "List the source "+src, n, wn)
		changed := math.Max(0, n-float64(l.Files))
		frac := 0.0
		if n > 0 {
			frac = changed / n
		}
		s := objectSet{n: changed, worstN: wn, bytes: b * frac, worstB: wb, class: sbk.Class, multi: true}
		e.opLine(Line{What: "Downloads of new or changed objects (objects.get)", Rule: "op-classes"}, "storage.objects.get", sbk, sbk.Class, s.n, s.worstN, true)
		e.readCharges(sbk, s)
	case parse.IsCloud(src) && parse.IsCloud(dst):
		sbk, dbk := e.bucket(bucketOf(src)), e.bucket(bucketOf(dst))
		sk, dk := e.counts(sbk), e.counts(dbk)
		sn, dn := float64(sbk.Objects), float64(dbk.Objects)
		swn := sn
		if !sk {
			sn, swn = 0, float64(e.Ov.AssumeMaxObjects)
		}
		dwn := dn
		if !dk {
			dn, dwn = 0, float64(e.Ov.AssumeMaxObjects)
		}
		e.listing(sbk, "List the source "+src, sn, swn)
		e.listing(dbk, "List the destination "+dst, dn, dwn)
		changed := math.Max(0, sn-dn)
		sb := float64(sbk.Bytes)
		swb := sb
		if !sk || sb < 0 {
			sb, swb = 0, float64(e.Ov.AssumeMaxBytes)
		}
		frac := 0.0
		if sn > 0 {
			frac = changed / sn
		}
		s := objectSet{n: changed, worstN: swn, bytes: sb * frac, worstB: swb, class: sbk.Class, multi: true}
		class := destClass(c, dbk)
		e.opLine(Line{What: "Copies of new or changed objects (objects.rewrite)", Rule: "op-rate-by-class"}, "storage.objects.rewrite", dbk, class, s.n, s.worstN, true)
		if !sbk.Autoclass {
			ret, err := e.P.Retrieval(s.class)
			e.dataLine(Line{What: "Retrieval fee (" + strings.ToLower(s.class) + ")", Rule: "retrieval"}, ret, err, gib(s.bytes), gib(s.worstB))
		}
		tr, err := e.P.Transfer(sbk.Location, dbk.Location)
		e.dataLine(Line{What: "Transfer " + sbk.Location.Name + " to " + dbk.Location.Name, Rule: "egress-inter-region"}, tr, err, gib(s.bytes), gib(s.worstB))
		rep, err := e.P.Replication(dbk.Location, dbk.Turbo)
		e.dataLine(Line{What: "Replication into " + dbk.Location.Type + " " + dbk.Location.Name, Rule: "replication"}, rep, err, gib(s.bytes), gib(s.worstB))
		e.committed(dbk, class, s.bytes, s.worstB)
		e.monthly(dbk, class, s.bytes)
	default:
		e.notEstimated("a local-to-local rsync doesn't touch Cloud Storage")
	}
	if c.Has("dry-run") {
		e.b.assume("--dry-run: gcloud still lists both ends (that's billed) but copies and deletes nothing; the copy lines above won't happen.")
	}
}

func (e *Estimator) ls(c *parse.Command) {
	urls := []string{}
	for _, a := range c.Args {
		if parse.IsCloud(a) {
			urls = append(urls, a)
		}
	}
	if len(urls) == 0 || c.Name == "buckets list" {
		e.standardOp(Line{What: "List buckets in the project (buckets.list)", Rule: "op-rate-by-class"}, "storage.buckets.list",
			pricing.Location{Name: "us-central1", Type: "region"}, 1, 1)
		e.b.assume("One page of buckets (up to 1,000).")
		return
	}
	for _, u := range urls {
		bname, obj := parse.SplitURL(u)
		bk := e.bucket(bname)
		if c.Has("buckets") {
			e.opLine(Line{What: "Read bucket metadata " + u + " (buckets.get)", Rule: "op-rate-by-class"}, "storage.buckets.get", bk, bk.Class, 1, 1, false)
			continue
		}
		recursive := c.Recursive() || c.Name == "objects list" || strings.Contains(obj, "**")
		known := e.counts(bk)
		total := float64(bk.Objects)
		if c.Has("soft-deleted") {
			total = float64(bk.SoftDeleted)
		}
		worst := total
		if !known || total < 0 {
			total, worst = 0, float64(e.Ov.AssumeMaxObjects)
		}
		if recursive {
			exp := total
			if obj != "" && obj != "**" {
				exp = 0
				e.b.assume("A prefix may hold any part of the bucket; the worst case lists the whole bucket.")
			}
			e.listing(bk, "List "+u+" (every object)", exp, worst)
		} else {
			e.listing(bk, "List "+u+" (one level)", 1, worst)
			e.b.assume("One level shows objects and folder prefixes at that level only: usually one page; the worst case is a flat bucket with everything at one level.")
		}
	}
}

func (e *Estimator) du(c *parse.Command) {
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bk := e.bucket(bucketOf(u))
		known := e.counts(bk)
		n, w := float64(bk.Objects), float64(bk.Objects)
		if !known {
			n, w = 0, float64(e.Ov.AssumeMaxObjects)
		}
		e.listing(bk, "List every object under "+u, n, w)
	}
	e.b.warn("du lists every object to add up sizes. Cloud Monitoring's storage/v2/total_bytes gives a bucket's size for free (`gcost` reads it).")
}

func (e *Estimator) rm(c *parse.Command) {
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bk, s := e.objects(c, u)
		if s.multi {
			e.listing(bk, "List "+u, s.n, s.worstN)
			e.expand(c, bk, u)
		}
		e.named(bk, s, u)
		e.deleteCharges(bk, s, "objects")
		if _, obj := parse.SplitURL(u); obj == "" && c.Recursive() {
			e.opLine(Line{What: "Delete the bucket (buckets.delete)"}, "storage.buckets.delete", bk, bk.Class, 1, 1, false)
		}
	}
}

func (e *Estimator) cat(c *parse.Command) {
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bk, s := e.objects(c, u)
		if s.multi {
			e.listing(bk, "List "+u, s.n, s.worstN)
		}
		e.named(bk, s, u)
		if c.Flag("range") != "" {
			e.b.assume("--range reads part of each object; the bill counts whole objects (an upper bound).")
		}
		e.opLine(Line{What: "Reads (objects.get)"}, "storage.objects.get", bk, s.class, s.n, s.worstN, true)
		e.readCharges(bk, s)
	}
}

func (e *Estimator) objectsUpdate(c *parse.Command) {
	newClass := pricing.NormalizeClass(c.Flag("storage-class"))
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bk, s := e.objects(c, u)
		if s.multi {
			e.listing(bk, "List "+u, s.n, s.worstN)
		}
		if c.Flag("storage-class") == "" {
			e.opLine(Line{What: "Metadata updates (objects.patch)"}, "storage.objects.patch", bk, s.class, s.n, s.worstN, true)
			continue
		}
		e.opLine(Line{What: "Rewrite to " + strings.ToLower(newClass) + " (objects.rewrite, billed at the new class)", Rule: "op-rate-by-class"},
			"storage.objects.rewrite", bk, newClass, s.n, s.worstN, true)
		if !bk.Autoclass {
			ret, err := e.P.Retrieval(s.class)
			e.dataLine(Line{What: "Retrieval fee (" + strings.ToLower(s.class) + ")", Rule: "retrieval"}, ret, err, gib(s.bytes), gib(s.worstB))
		}
		min := float64(e.O.MinDays(s.class))
		if min > 0 {
			exp, worst := 0.0, min
			expB := 0.0
			if !s.created.IsZero() {
				exp = math.Max(0, min-e.Now.Sub(s.created).Hours()/24)
				worst, expB = exp, s.bytes
			} else {
				e.b.unknown(fmt.Sprintf("How old the objects are: a rewrite replaces them, so those younger than %g days add an early-delete charge.", min))
			}
			e.earlyDelete(bk, s.class, expB, s.worstB, exp, worst, "the replaced copies")
		}
		e.committed(bk, newClass, s.bytes, s.worstB)
		e.b.assume("A lifecycle rule (SetStorageClass) changes classes without the early-delete charge; consider it for many objects.")
	}
}

func (e *Estimator) compose(c *parse.Command) {
	if len(c.Args) < 2 {
		e.notEstimated("compose needs sources and a destination")
		return
	}
	dst := c.Args[len(c.Args)-1]
	bk := e.bucket(bucketOf(dst))
	e.opLine(Line{What: "Compose (objects.compose)"}, "storage.objects.compose", bk, destClass(c, bk), 1, 1, true)
	e.b.unknown("The size of the composed object (it sets the storage bill and any minimum-duration charge).")
}

func (e *Estimator) bucketsUpdate(c *parse.Command) {
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bk := e.bucket(bucketOf(u))
		e.opLine(Line{What: "Update bucket settings (buckets.patch)", Rule: "op-rate-by-class"}, "storage.buckets.patch", bk, bk.Class, 1, 1, false)
		if c.Flag("default-storage-class") != "" {
			e.b.assume("--default-storage-class changes only objects written from now on; existing objects keep their class.")
		}
		if c.Has("enable-autoclass") {
			e.b.NotEstimated = append(e.b.NotEstimated, "Autoclass management fee (per 1,000 objects a month) and class transitions")
		}
		if c.Flag("soft-delete-duration") != "" {
			e.b.assume("--soft-delete-duration changes how long deleted objects keep billing storage.")
		}
		if c.Flag("rpo") == "ASYNC_TURBO" || c.Flag("recovery-point-objective") == "ASYNC_TURBO" {
			e.b.assume("Turbo replication doubles the per-GiB replication charge on every later write.")
		}
		if c.Flag("lifecycle-file") != "" {
			e.b.NotEstimated = append(e.b.NotEstimated, "what the lifecycle rules will do later (class changes are Class A at the new class; deletes can add early-delete charges)")
		}
	}
}

func (e *Estimator) bucketsRelocate(c *parse.Command) {
	if c.Has("finalize") {
		e.notEstimated("finalizing an in-progress bucket relocation writes a temporary lock and incurs extra Class A resync operations for objects modified since relocation started, which gcost can't count")
		e.b.warn("Finalization locks bucket writes briefly and bills Class A operations for every object whose metadata or data changed while relocation was running.")
		return
	}
	var bucketURL string
	for _, u := range c.Args {
		if parse.IsCloud(u) {
			bucketURL = u
			break
		}
	}
	if bucketURL == "" {
		e.notEstimated("buckets relocate needs a gs:// bucket URL")
		return
	}
	sbk := e.bucket(bucketOf(bucketURL))
	if c.Has("dry-run") {
		e.b.add(Line{What: "Bucket relocation dry run (validates compatibility, moves no data)", Count: 1, Unit: "operations", Note: "free; validates without moving objects", Rule: "bucket-relocation", Source: e.O.URL("bucket-relocation")})
		e.b.assume("--dry-run checks relocation compatibility without moving any objects.")
		return
	}
	dstName := c.Flag("location")
	if dstName == "" {
		dstName = "us"
		e.b.assume("No --location given: `gcloud storage buckets relocate` defaults to the `us` multi-region.")
	}
	dstType := ""
	placement := c.Flag("placement")
	if placement != "" {
		dstType = "dual-region"
	}
	dstLoc := pricing.ParseLocation(dstName, dstType)
	dbk := *sbk
	dbk.Location = dstLoc
	dbk.LocationKnown = true

	known := e.counts(sbk)
	var n, worstN, bytes, worstB float64
	if known {
		n, worstN = float64(sbk.Objects), float64(sbk.Objects)
		if sbk.Bytes >= 0 {
			bytes, worstB = float64(sbk.Bytes), float64(sbk.Bytes)
		} else {
			worstB = float64(e.Ov.AssumeMaxBytes)
		}
	} else {
		worstN, worstB = float64(e.Ov.AssumeMaxObjects), float64(e.Ov.AssumeMaxBytes)
	}

	if e.O.BucketRelocationPerGiB > 0 {
		reloc := pricing.Rate{
			Description: "Cloud Storage bucket relocation fee ($0.04/GiB moved)",
			Unit:        "GiBy",
			Price:       e.O.BucketRelocationPerGiB,
		}
		e.dataLine(Line{What: "Bucket relocation fee ($0.04/GiB)", Rule: "bucket-relocation"}, reloc, nil, gib(bytes), gib(worstB))
	}
	e.opLine(Line{What: "Relocate objects (1 Class A per object moved)", Rule: "bucket-relocation"},
		"storage.objects.rewrite", &dbk, sbk.Class, n, worstN, true)

	// Inter-region data transfer is waived when source and a configurable dual-region overlap.
	overlap := false
	if placement != "" && sbk.Location.Type == "region" {
		for _, r := range strings.Split(placement, ",") {
			if strings.EqualFold(strings.TrimSpace(r), sbk.Location.Name) {
				overlap = true
				break
			}
		}
	}
	if overlap {
		e.b.assume(fmt.Sprintf("No inter-region data transfer fee: source region %s overlaps with --placement=%s.", sbk.Location.Name, placement))
	} else {
		tr, err := e.P.Transfer(sbk.Location, dbk.Location)
		e.dataLine(Line{What: "Transfer " + sbk.Location.Name + " to " + dbk.Location.Name, Rule: "egress-inter-region"}, tr, err, gib(bytes), gib(worstB))
	}

	rep, err := e.P.Replication(dbk.Location, dbk.Turbo)
	e.dataLine(Line{What: "Replication into " + dbk.Location.Type + " " + dbk.Location.Name, Rule: "replication"}, rep, err, gib(bytes), gib(worstB))
	e.monthly(&dbk, sbk.Class, bytes)

	e.b.warn("During bucket relocation, data storage is billed in BOTH the source and destination locations until the move completes.")
	if sbk.Class == "NEARLINE" || sbk.Class == "COLDLINE" || sbk.Class == "ARCHIVE" {
		e.b.warn(fmt.Sprintf("Relocating a %s bucket bills 1 Class A operation per object at the %s rate (up to 10-20x Standard), though cold-class retrieval and early-delete fees are NOT assessed.",
			strings.ToLower(sbk.Class), strings.ToLower(sbk.Class)))
	}
	e.b.NotEstimated = append(e.b.NotEstimated,
		"Storage Intelligence subscription ($2.50 per million objects/month after 30-day trial, required for bucket relocation)",
		"Temporary dual-location storage while relocation runs, and extra Class A resync operations for objects modified during relocation")
	e.b.assume("Per Google Cloud Storage bucket relocation pricing, cold-class data retrieval fees and early-delete charges are NOT assessed during relocation (unlike copying and deleting objects with mv).")
}

// batchOperations populates structured warnings and exact pricing caveats on a not-estimated bill
// for `gcloud storage batch-operations jobs create` (and other unpriced batch-operations commands).
func (e *Estimator) batchOperations(b *Bill, c *parse.Command) {
	var scope []string
	if v := c.Flag("bucket"); v != "" {
		scope = append(scope, "bucket "+v)
	}
	if v := c.Flag("bucket-list"); v != "" {
		scope = append(scope, "buckets "+v)
	}
	if v := c.Flag("manifest-location"); v != "" {
		scope = append(scope, "manifest "+v)
	}
	if v := c.Flag("included-object-prefixes"); v != "" {
		scope = append(scope, "prefixes "+v)
	}
	if len(scope) > 0 {
		b.Reason = "Storage Batch Operations over " + strings.Join(scope, ", ") + "; gcost can't count the matching objects or price Storage Intelligence"
	}

	b.warn("Storage Batch Operations requires Storage Intelligence ($2.50 per million objects/month after the 30-day trial, with a 30-day early termination fee).")
	if c.Has("dry-run") {
		b.warn("--dry-run validates the batch job without transforming objects, but Google states dry-run jobs may still list bucket contents (1 Class A operation per 1,000 objects at the bucket's class).")
	} else {
		b.warn("Batch jobs may list bucket contents (1 Class A operation per 1,000 objects at the bucket's default class; Archive listing costs 10x Standard).")
	}

	var actions []string
	if c.Has("delete-object") {
		actions = append(actions, "delete-object")
		b.warn("--delete-object: deletions incur no operation charges, but soft-delete storage and early-delete fees (30/90/365 days for Nearline/Coldline/Archive) still apply.")
	}
	transforms := []string{"put-metadata", "rewrite-object", "put-object-hold", "update-object-custom-contexts", "clear-object-custom-contexts"}
	var activeTransforms []string
	for _, flag := range transforms {
		if c.Flag(flag) != "" {
			activeTransforms = append(activeTransforms, "--"+flag)
		}
	}
	if c.Has("clear-all-object-custom-contexts") {
		activeTransforms = append(activeTransforms, "--clear-all-object-custom-contexts")
	}
	if len(activeTransforms) > 0 {
		actions = append(actions, activeTransforms...)
		b.warn(fmt.Sprintf("%s: every transformed object incurs BOTH 1 Class A AND 1 Class B operation at the object's storage class (unless already in the desired end state).", strings.Join(activeTransforms, ", ")))
		if c.Flag("rewrite-object") != "" {
			b.warn("--rewrite-object on Nearline/Coldline/Archive objects can also trigger retrieval fees, early-delete charges, and a new minimum storage duration.")
		}
	}
	if len(actions) == 0 && !c.Has("dry-run") {
		b.warn("Every non-delete batch transformation incurs BOTH 1 Class A AND 1 Class B operation per object at the object's storage class (deletes are free as ops, but soft-delete and early-delete still apply).")
	}
	b.NotEstimated = append(b.NotEstimated,
		"Storage Intelligence subscription ($2.50 per million objects/month)",
		"Per-object Class A/B operations and bucket listing pages for the batch job (see https://cloud.google.com/storage/pricing)")
}

func (e *Estimator) restore(c *parse.Command) {
	for _, u := range c.Args {
		if !parse.IsCloud(u) {
			continue
		}
		bname, obj := parse.SplitURL(u)
		bk := e.bucket(bname)
		bulk := c.Has("async") || parse.HasWildcard(obj) || obj == ""
		n, w := 1.0, 1.0
		if bulk {
			known := e.counts(bk)
			n, w = float64(bk.SoftDeleted), float64(bk.SoftDeleted)
			if !known || bk.SoftDeleted < 0 {
				n, w = 0, float64(e.Ov.AssumeMaxObjects)
			}
			e.standardOp(Line{What: "Bulk restore (1 per 1,000 objects)", Rule: "soft-delete"}, "storage.objects.restore", bk.Location, ceilDiv(n, 1000), ceilDiv(w, 1000))
		}
		e.standardOp(Line{What: "Restores (objects.restore, Standard rate)", Rule: "soft-delete"}, "storage.objects.restore", bk.Location, n, w)
	}
}
