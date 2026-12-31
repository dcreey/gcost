package estimate

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rules"
)

var now = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func est(t *testing.T, f *facts.Fake, ov Overrides) *Estimator {
	t.Helper()
	b, err := os.ReadFile("../../testdata/prices.json")
	if err != nil {
		t.Fatal(err)
	}
	cf, err := catalog.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	o, err := rules.Parse(data.Ops)
	if err != nil {
		t.Fatal(err)
	}
	e := New(pricing.New(cf), o, f, ov)
	e.Now = now
	return e
}

func bill(t *testing.T, e *Estimator, line string) *Bill {
	t.Helper()
	c, err := parse.Parse(strings.Fields(line))
	if err != nil {
		t.Fatal(err)
	}
	return e.Estimate(c)
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6*math.Max(1, math.Abs(want)) {
		t.Errorf("%s = %.8f, want %.8f", what, got, want)
	}
}

func line(t *testing.T, b *Bill, prefix string) Line {
	t.Helper()
	for _, l := range b.Lines {
		if strings.HasPrefix(l.What, prefix) {
			return l
		}
	}
	t.Fatalf("no line %q in:\n%s", prefix, b.Text())
	return Line{}
}

func has(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func archiveBucket() *facts.Bucket {
	return &facts.Bucket{Name: "lab-photos", Location: pricing.Location{Name: "us-central1", Type: "region"}, Class: "ARCHIVE",
		ClassKnown: true, LocationKnown: true, SoftDeleteDays: 7, ProjectNumber: "1", Objects: -1, Bytes: -1, SoftDeleted: -1,
		Source: "gcloud storage buckets describe", LookupOps: 1}
}

func photos() *facts.Local {
	l := &facts.Local{Files: 70000, Bytes: 70000 * 800_000}
	l.Sizes = make([]int64, 70000)
	for i := range l.Sizes {
		l.Sizes[i] = 800_000
	}
	return l
}

// 70,000 photos of 800 KB into an empty Archive bucket in us-central1 (the lab's December 2026 backup was 685,682 smaller files; see README).
func TestPhotoBackupIntoArchive(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()},
		Count: map[string][3]int64{"lab-photos": {0, 0, 0}}, AsOf: "2026-12-24T11:00:00Z", LocalSet: photos()}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r ./photos gs://lab-photos")
	up := line(t, b, "Uploads, 1 per file")
	near(t, "upload ops", up.Count, 70000)
	near(t, "Archive Class A", up.UnitPrice, 0.00005)
	near(t, "upload cost", up.Cost, 3.50)
	gib := 70000 * 800_000.0 / (1 << 30)
	min := line(t, b, "Minimum storage")
	if !min.Committed {
		t.Error("minimum storage must be committed")
	}
	near(t, "committed", min.Cost, gib*365*0.00004)
	near(t, "expected", b.Expected, 3.50+gib*365*0.00004+0.00005) // + gcost's own bucket lookup
	if b.Confidence != High {
		t.Errorf("confidence %s: %v", b.Confidence, b.Warnings)
	}
	if !has(b.Warnings, "Packed into one archive") || !has(b.Warnings, "Writing to archive") {
		t.Errorf("warnings: %v", b.Warnings)
	}
	if b.Worst < b.Expected {
		t.Error("worst below expected")
	}
	if !strings.Contains(b.Text(), "Expected total") {
		t.Error("text bill")
	}
	if !has(b.Unknowns, "Free-tier") || !has(b.Unknowns, "taxes") {
		t.Error("must say what it can't know")
	}
}

// Fallback 1: bucket metadata denied, no flags, no Terraform -> a range across classes, low confidence.
func TestBucketDeniedGivesClassRange(t *testing.T) {
	f := &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")}, LocalSet: photos()}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r ./photos gs://b")
	if b.Confidence != Low || len(b.MissingPermissions) == 0 || b.MissingPermissions[0].Permission != "storage.buckets.get" {
		t.Fatalf("confidence %s, missing %v", b.Confidence, b.MissingPermissions)
	}
	near(t, "expected assumes Standard", line(t, b, "Uploads").UnitPrice, 0.000005)
	if b.Worst < 4 || b.Min > 0.36 || !b.BigGap {
		t.Errorf("range %v..%v gap %v", b.Min, b.Worst, b.BigGap)
	}
	if !strings.Contains(b.Warnings[0], "Storage class unknown") || !strings.Contains(b.Warnings[0], "archive $") {
		t.Errorf("first warning: %v", b.Warnings)
	}
	if !has(b.Assumptions, "single region") {
		t.Error("location assumption missing")
	}
	if b.Limit() != b.Worst {
		t.Error("--max-cost must compare the worst case when confidence is low")
	}
}

// Fallback 2: denied, but --class/--location given.
func TestFlagsFillTheGap(t *testing.T) {
	f := &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")}, LocalSet: photos()}
	ov := DefaultOverrides()
	ov.Class, ov.Location = "archive", "us-central1"
	b := bill(t, est(t, f, ov), "gcloud storage cp -r ./photos gs://b")
	near(t, "archive", line(t, b, "Uploads").UnitPrice, 0.00005)
	if b.Confidence != Medium || b.Limit() != b.Expected {
		t.Errorf("confidence %s", b.Confidence)
	}
}

// Fallback 3: Terraform declares the bucket.
func TestTerraformFallback(t *testing.T) {
	tf := &facts.Bucket{Name: "b", Class: "COLDLINE", ClassKnown: true, Location: pricing.ParseLocation("US", ""), LocationKnown: true, Source: "Terraform (main.tf)"}
	f := &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")}, TF: map[string]*facts.Bucket{"b": tf}, LocalSet: photos()}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r ./photos gs://b")
	near(t, "multi-region coldline", line(t, b, "Uploads").UnitPrice, 0.00004)
	line(t, b, "Replication into multi-region")
	if b.Confidence != Medium || !has(b.Assumptions, "Terraform") {
		t.Errorf("%s %v", b.Confidence, b.Assumptions)
	}
}

// Fallback 4: no gcloud at all -> still an estimate from the command and local files.
func TestNoGcloud(t *testing.T) {
	f := &facts.Fake{BucketErr: map[string]error{"b": facts.ErrNoGcloud}, LocalSet: photos()}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r ./photos gs://b")
	if b.Kind != "estimated" || !has(b.Warnings, "gcloud not found") || b.Confidence != Low {
		t.Errorf("%s %s %v", b.Kind, b.Confidence, b.Warnings)
	}
}

// Fallback 5: metadata fine, Monitoring denied -> counts unknown, worst case uses the ceiling.
func TestCountsDenied(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, CountsErr: facts.ErrDenied("monitoring.timeSeries.list")}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage ls -r gs://lab-photos")
	l := line(t, b, "List gs://lab-photos")
	if l.Count != 1 || l.WorstCount != 1000 { // at least one page, even unknown
		t.Errorf("pages %v..%v", l.Count, l.WorstCount)
	}
	if b.Confidence != Low || b.MissingPermissions[0].Permission != "monitoring.timeSeries.list" || !has(b.Warnings, "Listing would tell you") {
		t.Errorf("%s %v %v", b.Confidence, b.MissingPermissions, b.Warnings)
	}
	// --objects fills it.
	ov := DefaultOverrides()
	ov.Objects = 250_000
	b = bill(t, est(t, f, ov), "gcloud storage ls -r gs://lab-photos")
	near(t, "pages", line(t, b, "List").Count, 250)
	near(t, "archive listing", line(t, b, "List").Cost, 250*0.00005)
}

func TestStaleMetricsAndPrices(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, Count: map[string][3]int64{"lab-photos": {5000, 1, 0}}, AsOf: "2026-12-20T00:00:00Z"}
	e := est(t, f, DefaultOverrides())
	e.Now = now.AddDate(0, 0, 60)
	b := bill(t, e, "gcloud storage du gs://lab-photos")
	if !has(b.Warnings, "hours old") || !has(b.Warnings, "Prices are") || b.Confidence != Medium {
		t.Errorf("%s %v", b.Confidence, b.Warnings)
	}
}

func TestUnknownFlagIsMarked(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, LocalSet: photos(), Count: map[string][3]int64{"lab-photos": {0, 0, 0}}}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r -k ./photos gs://lab-photos")
	if !has(b.NotEstimated, "-k") || b.Confidence != Medium {
		t.Errorf("%v %s", b.NotEstimated, b.Confidence)
	}
}

func TestCompositeAndResumable(t *testing.T) {
	std := archiveBucket()
	std.Class = "STANDARD"
	local := &facts.Local{Files: 3, Bytes: 1<<30 + 20<<20 + 1<<20, Sizes: []int64{1 << 30, 20 << 20, 1 << 20}}
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": std}, LocalSet: local, Count: map[string][3]int64{"lab-photos": {0, 0, 0}}}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp a b c gs://lab-photos")
	near(t, "simple+resumable", line(t, b, "Uploads, 1 per file").Count, 2)
	near(t, "parts: ceil(1024/50)=21", line(t, b, "Parallel composite upload parts").Count, 21)
	near(t, "compose", line(t, b, "Compose").Count, 1)
	line(t, b, "Soft-deleted composite parts")
	// Archive buckets never get composite uploads.
	f.Buckets["lab-photos"] = archiveBucket()
	e := est(t, f, DefaultOverrides())
	b = bill(t, e, "gcloud storage cp a b c gs://lab-photos")
	near(t, "all single", line(t, b, "Uploads, 1 per file").Count, 3)
	// The user's gcloud setting turns them off.
	f.Buckets["lab-photos"] = std
	f.Props = map[string]string{"parallel_composite_upload_enabled": "False"}
	b = bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp a b c gs://lab-photos")
	near(t, "disabled", line(t, b, "Uploads, 1 per file").Count, 3)
}

func TestNoClobberChecksAreBilledOnlyForExisting(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, LocalSet: photos(), Count: map[string][3]int64{"lab-photos": {1000, 1, 0}}}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -n -r ./photos gs://lab-photos")
	l := line(t, b, "Existence checks")
	if l.Count != 1000 || l.WorstCount != 70000 {
		t.Errorf("%v..%v", l.Count, l.WorstCount)
	}
}

func TestDownloadArchive(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, Count: map[string][3]int64{"lab-photos": {70000, 56e9, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r gs://lab-photos ./restore")
	gib := 56e9 / (1 << 30)
	near(t, "list pages", line(t, b, "List gs://lab-photos").Count, 70)
	near(t, "gets", line(t, b, "Downloads").Count, 70000)
	near(t, "retrieval", line(t, b, "Retrieval fee").Cost, gib*0.05)
	near(t, "egress", line(t, b, "Internet egress").Cost, gib*0.12)
	ov := DefaultOverrides()
	ov.EgressDest = "gcp"
	b = bill(t, est(t, f, ov), "gcloud storage cp -r gs://lab-photos ./restore")
	for _, l := range b.Lines {
		if strings.HasPrefix(l.What, "Internet egress") {
			t.Error("--egress gcp must drop internet egress")
		}
	}
}

func TestRemoveYoungArchiveObject(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()},
		Objects: map[string]*facts.Object{"gs://lab-photos/a.tar": {Size: 1 << 30, Class: "ARCHIVE", Created: now.AddDate(0, 0, -65)}}}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage rm gs://lab-photos/a.tar")
	ed := line(t, b, "Early delete")
	near(t, "days owed: 365-65-7", ed.Count, 293)
	near(t, "early delete", ed.Cost, 293*0.00004)
	near(t, "soft delete", line(t, b, "Soft-deleted").Count, 7)
	near(t, "delete is free", line(t, b, "Delete objects").Cost, 0)
}

// gcloud reads a named object's metadata before it downloads, reads, copies or deletes it; with a
// wildcard or -r the listing supplies it (gcloud 588; emulator/ checks it against real gcloud).
func TestNamedObjectsGetAMetadataRead(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()},
		Objects: map[string]*facts.Object{"gs://lab-photos/a.tar": {Size: 1 << 20, Class: "ARCHIVE", Created: now.AddDate(-2, 0, 0)}},
		Count:   map[string][3]int64{"lab-photos": {10, 10 << 20, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	for _, cmd := range []string{"cp gs://lab-photos/a.tar ./x", "cat gs://lab-photos/a.tar", "rm gs://lab-photos/a.tar", "cp gs://lab-photos/a.tar gs://lab-photos/b.tar"} {
		b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage "+cmd)
		l := line(t, b, "gcloud reads the metadata of gs://lab-photos/a.tar first (objects.get)")
		if l.Count != 1 || l.Lookup || l.UnitPrice != 0.00005 {
			t.Errorf("%s: %+v", cmd, l)
		}
	}
	for _, cmd := range []string{"cp -r gs://lab-photos ./x", "rm gs://lab-photos/*", "cat gs://lab-photos/*.txt"} {
		for _, l := range bill(t, est(t, f, DefaultOverrides()), "gcloud storage "+cmd).Lines {
			if strings.HasPrefix(l.What, "gcloud reads the metadata") {
				t.Errorf("%s: the listing supplies the metadata: %+v", cmd, l)
			}
		}
	}
}

func TestMoveBetweenBuckets(t *testing.T) {
	eu := archiveBucket()
	eu.Name, eu.Class, eu.Location = "eu-copy", "STANDARD", pricing.Location{Name: "europe-west1", Type: "region"}
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket(), "eu-copy": eu},
		Count: map[string][3]int64{"lab-photos": {10, 10 << 30, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage mv -r gs://lab-photos gs://eu-copy")
	near(t, "rewrites at Standard regional", line(t, b, "Copies").UnitPrice, 0.000005)
	near(t, "transfer", line(t, b, "Transfer").Cost, 10*0.05)
	near(t, "retrieval", line(t, b, "Retrieval").Cost, 10*0.05)
	line(t, b, "Early delete")
}

func TestLsLevels(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, Count: map[string][3]int64{"lab-photos": {70000, 1, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage ls gs://lab-photos")
	l := line(t, b, "List gs://lab-photos (one level)")
	if l.Count != 1 || l.WorstCount != 70 {
		t.Errorf("%v..%v", l.Count, l.WorstCount)
	}
	b = bill(t, est(t, f, DefaultOverrides()), "gcloud storage ls")
	near(t, "bucket listing at Standard", line(t, b, "List buckets").UnitPrice, 0.000005)
}

func TestRsyncListsAndUploadsChanges(t *testing.T) {
	std := archiveBucket()
	std.Class = "STANDARD"
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": std}, LocalSet: photos(), Count: map[string][3]int64{"lab-photos": {69000, 1, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage rsync -r ./photos gs://lab-photos")
	near(t, "list pages", line(t, b, "List the destination").Count, 69)
	l := line(t, b, "Uploads of new or changed")
	if l.Count != 1000 || l.WorstCount < 70000 {
		t.Errorf("%v..%v", l.Count, l.WorstCount)
	}
}

func TestClassChange(t *testing.T) {
	std := archiveBucket()
	std.Class = "STANDARD"
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": std}, Count: map[string][3]int64{"lab-photos": {1000, 1 << 30, 0}}, AsOf: "2026-12-24T11:00:00Z"}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage objects update -r gs://lab-photos --storage-class=ARCHIVE")
	near(t, "rewrite at archive", line(t, b, "Rewrite to archive").UnitPrice, 0.00005)
	line(t, b, "Minimum storage: 365 days of archive")
}

func TestKindsPassThrough(t *testing.T) {
	e := est(t, &facts.Fake{}, DefaultOverrides())
	if b := bill(t, e, "gcloud storage buckets describe gs://x"); b.Kind != "trivial" {
		t.Error(b.Kind)
	}
	if b := bill(t, e, "gcloud storage batch-operations jobs create j --bucket=x --put-metadata=a=b"); b.Kind != "not-estimated" || !strings.Contains(b.Text(), "NOT ESTIMATED") {
		t.Error(b.Kind)
	}
}

func TestBucketsRelocate(t *testing.T) {
	// Regional Standard bucket in us-central1 relocated to europe-west1:
	// $0.04/GiB relocation fee + Class A rewrite ops + NA->EU transfer ($0.05/GiB), no replication.
	src := archiveBucket()
	src.Class = "STANDARD"
	f := &facts.Fake{
		Buckets: map[string]*facts.Bucket{"lab-photos": src},
		Count:   map[string][3]int64{"lab-photos": {10_000, 100 << 30, 0}},
		AsOf:    "2026-12-24T11:00:00Z",
	}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage buckets relocate gs://lab-photos --location=europe-west1")
	if b.Kind != "estimated" || b.Confidence != High {
		t.Fatalf("relocate: kind=%s conf=%s reason=%s\n%s", b.Kind, b.Confidence, b.Reason, b.Text())
	}
	near(t, "relocation fee", line(t, b, "Bucket relocation fee").Cost, 100*0.04)
	near(t, "rewrite ops", line(t, b, "Relocate objects").Cost, 10_000*0.000005)
	near(t, "NA->EU transfer", line(t, b, "Transfer us-central1 to europe-west1").Cost, 100*0.05)
	if !has(b.Warnings, "BOTH the source and destination locations") {
		t.Errorf("missing dual-location storage warning: %v", b.Warnings)
	}
	if !has(b.NotEstimated, "Storage Intelligence") {
		t.Errorf("missing Storage Intelligence note: %v", b.NotEstimated)
	}
	if !has(b.Assumptions, "retrieval fees and early-delete charges are NOT assessed") {
		t.Errorf("missing no-retrieval/no-early-delete note: %v", b.Assumptions)
	}

	// Archive bucket relocated to multi-region US: Archive multi-region Class A + replication + cold warning.
	fArch := &facts.Fake{
		Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()},
		Count:   map[string][3]int64{"lab-photos": {10_000, 10 << 30, 0}},
		AsOf:    "2026-12-24T11:00:00Z",
	}
	bArch := bill(t, est(t, fArch, DefaultOverrides()), "gcloud storage buckets relocate gs://lab-photos --location=us")
	near(t, "archive multi-region Class A", line(t, bArch, "Relocate objects").UnitPrice, 0.0001)
	line(t, bArch, "Replication into multi-region us")
	if !has(bArch.Warnings, "Relocating a archive bucket") {
		t.Errorf("missing archive warning: %v", bArch.Warnings)
	}

	// Custom dual-region with overlapping source region skips inter-region transfer.
	bDual := bill(t, est(t, f, DefaultOverrides()), "gcloud storage buckets relocate gs://lab-photos --location=us --placement=us-central1,us-east1")
	for _, l := range bDual.Lines {
		if strings.HasPrefix(l.What, "Transfer ") {
			t.Errorf("overlapping custom dual-region must not charge transfer: %+v", l)
		}
	}
	if !has(bDual.Assumptions, "overlaps with --placement") {
		t.Errorf("missing overlap assumption: %v", bDual.Assumptions)
	}

	// Unknown object counts (Monitoring denied): Low confidence with wide worst-case range.
	fDenied := &facts.Fake{
		Buckets:   map[string]*facts.Bucket{"lab-photos": src},
		CountsErr: facts.ErrDenied("monitoring.timeSeries.list"),
	}
	bLow := bill(t, est(t, fDenied, DefaultOverrides()), "gcloud storage buckets relocate gs://lab-photos --location=europe-west1")
	if bLow.Kind != "estimated" || bLow.Confidence != Low || !bLow.BigGap || bLow.Worst < 40 {
		t.Errorf("unknown counts relocate: kind=%s conf=%s gap=%v worst=%v", bLow.Kind, bLow.Confidence, bLow.BigGap, bLow.Worst)
	}

	// --dry-run validates without moving data.
	bDry := bill(t, est(t, f, DefaultOverrides()), "gcloud storage buckets relocate gs://lab-photos --location=europe-west1 --dry-run")
	if bDry.Kind != "estimated" || bDry.Expected > 0.001 {
		t.Errorf("dry-run relocate: kind=%s expected=%v", bDry.Kind, bDry.Expected)
	}

	// --finalize asks with resync warning.
	bFin := bill(t, est(t, f, DefaultOverrides()), "gcloud storage buckets relocate --finalize --operation=projects/p/locations/global/operations/op1")
	if bFin.Kind != "not-estimated" || !has(bFin.Warnings, "Finalization") {
		t.Errorf("finalize relocate: kind=%s warnings=%v", bFin.Kind, bFin.Warnings)
	}
}

func TestBatchOperations(t *testing.T) {
	e := est(t, &facts.Fake{}, DefaultOverrides())

	// Metadata update job: not-estimated with Storage Intelligence, listing, and Class A + Class B caveats.
	b := bill(t, e, "gcloud storage batch-operations jobs create job1 --bucket=my-bkt --put-metadata=Cache-Control=no-cache")
	if b.Kind != "not-estimated" || !strings.Contains(b.Reason, "bucket my-bkt") {
		t.Fatalf("batch put-metadata: kind=%s reason=%s", b.Kind, b.Reason)
	}
	if !has(b.Warnings, "Storage Intelligence") || !has(b.Warnings, "1 Class A AND 1 Class B") || !has(b.Warnings, "list bucket contents") {
		t.Errorf("missing batch warnings: %v", b.Warnings)
	}

	// Delete job: warns about soft-delete and early-delete.
	bDel := bill(t, e, "gcloud storage batch-operations jobs create job2 --bucket=my-bkt --delete-object")
	if bDel.Kind != "not-estimated" || !has(bDel.Warnings, "--delete-object") || !has(bDel.Warnings, "early-delete") {
		t.Errorf("batch delete warnings: %v", bDel.Warnings)
	}

	// Rewrite job: warns about retrieval & early-delete for cold classes.
	bRew := bill(t, e, "gcloud storage batch-operations jobs create job3 --bucket=my-bkt --rewrite-object=kms-key=k")
	if bRew.Kind != "not-estimated" || !has(bRew.Warnings, "--rewrite-object") {
		t.Errorf("batch rewrite warnings: %v", bRew.Warnings)
	}

	// Dry-run job: still asks and explicitly warns dry runs can incur listing Class A ops.
	bDry := bill(t, e, "gcloud storage batch-operations jobs create job4 --bucket=my-bkt --put-metadata=a=b --dry-run")
	if bDry.Kind != "not-estimated" || !has(bDry.Warnings, "dry-run jobs may still list") {
		t.Errorf("batch dry-run warnings: %v", bDry.Warnings)
	}

	// Read-only / cancel subcommands are trivial.
	for _, cmd := range []string{
		"gcloud storage batch-operations jobs list",
		"gcloud storage batch-operations jobs describe job1",
		"gcloud storage batch-operations jobs cancel job1",
	} {
		if bt := bill(t, e, cmd); bt.Kind != "trivial" {
			t.Errorf("%s: kind=%s, want trivial", cmd, bt.Kind)
		}
	}
}

func TestMoney(t *testing.T) {
	for v, want := range map[float64]string{0: "$0", 0.00005: "$0.000050", 0.35: "$0.3500", 34.5: "$34.50", 12345: "$12,345"} {
		if Money(v) != want {
			t.Errorf("Money(%v) = %s", v, Money(v))
		}
	}
	if n, _ := parseSize("150M"); n != 150<<20 {
		t.Error(n)
	}
}

// With the class unknown gcost prices five times; its billed lookups must still happen once.
func TestLookupsHappenOnceWhenClassIsUnknown(t *testing.T) {
	f := &facts.Fake{BucketErr: map[string]error{"b": facts.ErrDenied("storage.buckets.get")},
		Objects: map[string]*facts.Object{"gs://b/o": {Size: 1 << 20, Class: "STANDARD", Created: now}}}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cat gs://b/o")
	n := 0
	for _, c := range f.Calls {
		if c == "object gs://b/o" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("objects.get called %d times: %v", n, f.Calls)
	}
	if b.Confidence != Low {
		t.Error(b.Confidence)
	}
}

func TestBigGap(t *testing.T) {
	for _, c := range []struct {
		exp, worst float64
		want       bool
	}{
		{35.10, 39.34, false}, // $4 above, but only 12%: the README's photo backup
		{2, 3.2, true},        // $1.20 above and 1.6×
		{2, 2.9, false},       // under $1 above
		{10, 14, false},       // $4 above, 1.4×
		{0.10, 0.60, true},    // 6×
		{0, 0.005, false},     // 5× but under a cent
		{0, 0.02, true},
	} {
		if got := bigGap(c.exp, c.worst); got != c.want {
			t.Errorf("bigGap(%v, %v) = %v, want %v", c.exp, c.worst, got, c.want)
		}
	}
}

// A walk that stopped early: what it counted is a lower bound, said plainly, at low confidence.
func TestTruncatedWalkIsALowerBound(t *testing.T) {
	l := photos()
	l.Truncated, l.Stopped = true, "2s"
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()},
		Count: map[string][3]int64{"lab-photos": {0, 0, 0}}, AsOf: "2026-12-24T11:00:00Z", LocalSet: l}
	b := bill(t, est(t, f, DefaultOverrides()), "gcloud storage cp -r ./photos gs://lab-photos")
	if b.Confidence != Low || !has(b.Warnings, "stopped walking the local files after 2s: at least 70,000 files") {
		t.Errorf("confidence %s, warnings %v", b.Confidence, b.Warnings)
	}
}

// Past MaxObjectLookups named objects, gcost stops describing and assumes the average size.
func TestNamedObjectLookupsAreCapped(t *testing.T) {
	objs := map[string]*facts.Object{}
	cmd := "gcloud storage rm"
	for i := 0; i < 50; i++ {
		u := fmt.Sprintf("gs://lab-photos/o%02d", i)
		objs[u] = &facts.Object{URL: u, Size: 1000, Class: "ARCHIVE"}
		cmd += " " + u
	}
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, Objects: objs,
		Count: map[string][3]int64{"lab-photos": {50, 50_000, 0}}}
	b := bill(t, est(t, f, DefaultOverrides()), cmd)
	n := 0
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "object ") {
			n++
		}
	}
	if n != MaxObjectLookups {
		t.Errorf("%d object describes, want %d: %v", n, MaxObjectLookups, f.Calls)
	}
	if !has(b.Assumptions, "at most 2 named objects per estimate") {
		t.Errorf("assumptions: %v", b.Assumptions)
	}
}

// A prefix gcost can't count still costs at least one listing page (found in emulator/).
func TestPrefixListingIsAtLeastOnePage(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}, Count: map[string][3]int64{"lab-photos": {5000, 5e9, 0}}}
	for _, cmd := range []string{"gcloud storage cp -r gs://lab-photos/2024 .", "gcloud storage rm -r gs://lab-photos/2024", "gcloud storage cp -r gs://lab-photos/2024 gs://lab-photos/copy/"} {
		l := line(t, bill(t, est(t, f, DefaultOverrides()), cmd), "List gs://lab-photos/2024")
		if l.Count != 1 || l.WorstCount != 5 {
			t.Errorf("%s: pages %v..%v, want 1..5", cmd, l.Count, l.WorstCount)
		}
	}
}

func TestRsyncDownloadUnknownBytesNeverNegative(t *testing.T) {
	f := &facts.Fake{Buckets: map[string]*facts.Bucket{"lab-photos": archiveBucket()}}
	ov := DefaultOverrides()
	ov.Objects = 1000 // Bytes stays -1 (unknown)
	b := bill(t, est(t, f, ov), "gcloud storage rsync gs://lab-photos ./dst")
	if b.Expected < 0 || b.Worst <= 0 {
		t.Fatalf("rsync download with unknown bytes: expected=%v worst=%v", b.Expected, b.Worst)
	}
}
