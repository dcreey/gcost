package integration

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// skuPrices reads data/prices.json: description -> unit price per count, GiB or GiB-day (monthly
// storage prices divided by 365/12 days), using the first tier that isn't free.
func skuPrices(t *testing.T) map[string]float64 {
	t.Helper()
	raw, err := os.ReadFile("../data/prices.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		SKUs []struct {
			Description string `json:"description"`
			Unit        string `json:"unit"`
			Tiers       []struct {
				Price float64 `json:"price"`
			} `json:"tiers"`
		} `json:"skus"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, s := range f.SKUs {
		p := 0.0
		for _, tier := range s.Tiers {
			if tier.Price > 0 {
				p = tier.Price
				break
			}
		}
		if s.Unit == "GiBy.mo" {
			p /= 365.0 / 12
		}
		out[s.Description] = p
	}
	return out
}

// checkSKUs: every priced line's unit price is its SKU's price in data/prices.json.
func checkSKUs(t *testing.T, what string, b *Bill, prices map[string]float64) {
	t.Helper()
	for _, l := range b.Lines {
		if l.SKUName == "" || l.SKUName == "free operation" {
			continue
		}
		p, ok := prices[l.SKUName]
		if !ok {
			t.Errorf("%s: %q isn't in prices.json", what, l.SKUName)
			continue
		}
		near(t, what+": "+l.What, l.UnitPrice, p)
	}
}

// Uploads across every storage class and location type: the right Class A SKU, replication into
// dual- and multi-regions, minimum storage for the cold classes.
func TestUploadAcrossClassesAndLocations(t *testing.T) {
	e := newEnv(t)
	prices := skuPrices(t)
	e.files("photos", 10, 1<<20) // 10 sparse files of 1 MiB
	const gib = 10.0 / 1024      // 10 MiB in GiB
	locs := []struct{ loc, typ, prefix, store string }{
		{"us-central1", "region", "Regional", "Iowa"},
		{"nam4", "dual-region", "Dual-Region", "Iowa/South Carolina Dual-region"},
		{"us", "multi-region", "Multi-Region", "US Multi-region"},
	}
	classes := []struct {
		class, name string
		days        float64
	}{{"STANDARD", "Standard", 0}, {"NEARLINE", "Nearline", 30}, {"COLDLINE", "Coldline", 90}, {"ARCHIVE", "Archive", 365}}
	for _, l := range locs {
		for _, c := range classes {
			name := strings.ToLower(c.name + "-" + l.typ)
			e.bucket(name, c.class, l.loc, l.typ, 7)
			e.objects(name, 0, 0)
			b := e.estimate("cp", "-r", "./photos", "gs://"+name)
			if b.Kind != "estimated" || b.Confidence != "high" {
				t.Fatalf("%s: %s %s", name, b.Kind, b.Confidence)
			}
			up := b.line(t, "Uploads")
			wantSKU := l.prefix + " " + c.name + " Class A Operations"
			if up.SKUName != wantSKU || up.Count != 10 {
				t.Errorf("%s: uploads %q ×%v, want %q ×10", name, up.SKUName, up.Count, wantSKU)
			}
			checkSKUs(t, name, b, prices)
			// By hand: 10 writes, replication of 10 MiB out of a region pair, minimum storage, one bucket lookup.
			want := 10*prices[wantSKU] + prices[l.prefix+" "+c.name+" Class B Operations"]
			if l.typ != "region" {
				want += gib * b.line(t, "Replication").UnitPrice
				near(t, name+" replication", b.line(t, "Replication").UnitPrice, 0.02)
			}
			if c.days > 0 {
				ed := prices[c.name+" Storage "+l.store+" (Early Delete)"]
				if ed == 0 {
					t.Fatalf("no early-delete SKU for %s %s", c.name, l.store)
				}
				want += gib * c.days * ed
				near(t, name+" committed", b.Committed, gib*c.days*ed)
			}
			near(t, name+" expected", b.Expected, want)

			// The same bucket full: 1,000 objects, an old 1 GiB object and a 10-day-old one.
			full := name + "-full"
			e.bucket(full, c.class, l.loc, l.typ, 7)
			e.objects(full, 1000, 1<<30)
			e.object(full, "a.bin", c.class, 1<<30, T0.Add(-400*24*time.Hour))
			e.object(full, "young.bin", c.class, 1<<30, T0.Add(-10*24*time.Hour))
			opA, opB := prices[l.prefix+" "+c.name+" Class A Operations"], prices[l.prefix+" "+c.name+" Class B Operations"]

			// ls -r: one page of 1,000, billed Class A at the bucket's class, plus the lookup.
			b = e.estimate("ls", "-r", "gs://"+full)
			near(t, full+" ls", b.Expected, opA+opB)
			checkSKUs(t, full+" ls", b, prices)

			// Download: Class B reads at the class, retrieval for the cold classes, egress.
			b = e.estimate("cp", "gs://"+full+"/a.bin", "./out")
			checkSKUs(t, full+" download", b, prices)
			if dl := b.line(t, "Downloads"); dl.SKUName != l.prefix+" "+c.name+" Class B Operations" {
				t.Errorf("%s download: %q", full, dl.SKUName)
			}
			if c.days > 0 {
				near(t, full+" retrieval", b.line(t, "Retrieval").UnitPrice, prices[c.name+" Data Retrieval"])
			}

			// rm of the young object: soft delete 7 days, then early delete for the rest of the minimum.
			b = e.estimate("rm", "gs://"+full+"/young.bin")
			checkSKUs(t, full+" rm", b, prices)
			if c.days > 0 {
				ed := b.line(t, "Early delete")
				if ed.Count != c.days-10-7 || ed.SKUName != c.name+" Storage "+l.store+" (Early Delete)" {
					t.Errorf("%s early delete: %v GiB-days of %q", full, ed.Count, ed.SKUName)
				}
			}
		}
	}
	e.lookupsOnly()
}

// Every other kind of op, each total worked out by hand from data/prices.json.
func TestEveryOp(t *testing.T) {
	e := newEnv(t)
	prices := skuPrices(t)
	e.bucket("arch", "ARCHIVE", "us-central1", "region", 7)
	e.bucket("cold", "COLDLINE", "us-central1", "region", 7)
	e.bucket("near", "NEARLINE", "us-central1", "region", 7)
	e.bucket("std", "STANDARD", "us-central1", "region", 7)
	e.bucket("eu", "STANDARD", "europe-west1", "region", 7)
	for _, b := range []string{"arch", "cold", "near", "std"} {
		e.objects(b, 1000, 1<<30)
	}
	e.objects("eu", 0, 0)
	old, young := T0.Add(-400*24*time.Hour), T0.Add(-10*24*time.Hour)
	e.object("arch", "a.bin", "ARCHIVE", 1<<30, old)
	e.object("std", "a.bin", "STANDARD", 1<<30, old)
	for _, b := range []string{"arch", "cold", "near"} {
		e.object(b, "young.bin", strings.ToUpper(map[string]string{"arch": "archive", "cold": "coldline", "near": "nearline"}[b]), 1<<30, young)
	}
	e.files("photos", 10, 1<<20)

	classB := func(c string) float64 { return prices["Regional "+c+" Class B Operations"] }
	classA := func(c string) float64 { return prices["Regional "+c+" Class A Operations"] }
	day := func(desc string) float64 { return prices[desc] } // already per GiB-day
	egress := prices["Download Worldwide Destinations (excluding Asia & Australia)"]

	for _, c := range []struct {
		name string
		args []string
		want float64
	}{
		// 8 sliced reads of a 1 GiB Archive object, gcloud's metadata read first, 1 GiB retrieval, 1 GiB internet
		// egress, object and bucket lookups.
		{"download from Archive", []string{"cp", "gs://arch/a.bin", "./out"},
			8*classB("Archive") + classB("Archive") + 1*prices["Archive Data Retrieval"] + 1*egress + 2*classB("Archive")},
		// One rewrite at the destination class, 1 GiB between North America and Europe, gcloud's metadata read,
		// three lookups.
		{"bucket to bucket across regions", []string{"cp", "gs://std/a.bin", "gs://eu/a.bin"},
			classA("Standard") + prices["GCP Storage Data Transfer between Northern America and Europe"] + 4*classB("Standard")},
		// One listing page of the destination; changed files unknown (0 expected), one lookup.
		{"rsync up", []string{"rsync", "-r", "./photos", "gs://std"}, classA("Standard") + classB("Standard")},
		// Plus 990 unmatched objects deleted (free) but kept 7 days by soft delete: 0.99 GiB × 7 days.
		{"rsync -d", []string{"rsync", "-r", "-d", "./photos", "gs://std"},
			classA("Standard") + 0.99*7*day("Standard Storage US Regional") + classB("Standard")},
		// Rename: rewrite, free delete, 1 GiB soft-deleted 7 days, gcloud's metadata read, two lookups,
		// and gcloud's name checks (2 gets, 4 listings).
		{"mv (rename)", []string{"mv", "gs://std/a.bin", "gs://std/b.bin"},
			5*classA("Standard") + 7*day("Standard Storage US Regional") + 5*classB("Standard")},
		// Deleting a 10-day-old 1 GiB object: 7 days soft delete, then early delete for the rest of the minimum;
		// gcloud's metadata read, and gcost's two lookups.
		{"rm young Archive", []string{"rm", "gs://arch/young.bin"},
			7*day("Archive Storage Iowa") + (365-10-7)*day("Archive Storage Iowa (Early Delete)") + 3*classB("Archive")},
		{"rm young Coldline", []string{"rm", "gs://cold/young.bin"},
			7*day("Coldline Storage Iowa") + (90-10-7)*day("Coldline Storage Iowa (Early Delete)") + 3*classB("Coldline")},
		{"rm young Nearline", []string{"rm", "gs://near/young.bin"},
			7*day("Nearline Storage Iowa") + (30-10-7)*day("Nearline Storage Iowa (Early Delete)") + 3*classB("Nearline")},
		// Listing 1,000 objects is one page, billed as Class A at the bucket's class: 10× Standard in Archive.
		{"ls -r Archive", []string{"ls", "-r", "gs://arch"}, classA("Archive") + classB("Archive")},
		{"du", []string{"du", "gs://std"}, classA("Standard") + classB("Standard")},
		// One read, gcloud's metadata read first, egress, two lookups.
		{"cat (internet egress)", []string{"cat", "gs://std/a.bin"}, classB("Standard") + egress + 3*classB("Standard")},
		{"cat to APAC", []string{"--egress", "apac", "cat", "gs://std/a.bin"},
			classB("Standard") + prices["Download APAC"] + 3*classB("Standard")},
		// Class change: rewrite at Coldline, then 90 days of Coldline owed.
		{"objects update class", []string{"objects", "update", "gs://std/a.bin", "--storage-class=COLDLINE"},
			classA("Coldline") + 90*day("Coldline Storage Iowa (Early Delete)") + 2*classB("Standard")},
		{"objects compose", []string{"objects", "compose", "gs://std/a.bin", "gs://std/a.bin", "gs://std/c.bin"}, classA("Standard") + classB("Standard")},
		{"buckets create (trivial)", []string{"buckets", "create", "gs://new"}, 0},
	} {
		b := e.estimate(c.args...)
		near(t, c.name, b.Expected, c.want)
		checkSKUs(t, c.name, b, prices)
	}
	e.lookupsOnly()
}

// The README's $34: 685,682 small photos (60 GB) into Archive. Writes alone are $34.28.
func TestThe34DollarBackup(t *testing.T) {
	e := newEnv(t)
	e.bucket("my-backup", "ARCHIVE", "us-central1", "region", 7)
	e.objects("my-backup", 0, 0)
	args := []string{"--local-files", "685682", "--local-bytes", "60GB", "cp", "-r", "./photos", "gs://my-backup"}
	b := e.estimate(args...)
	up := b.line(t, "Uploads")
	near(t, "writes", up.Cost, 685682*0.00005) // $34.2841
	if up.Count != 685682 || b.Expected < 35 || b.Expected > 35.2 || b.BigGap {
		t.Fatalf("count %v expected %v gap %v", up.Count, b.Expected, b.BigGap)
	}
	e.vars["GCOST_BUDGET"] = "5/day"
	code, _, errs := e.gcost("", append([]string{"--yes"}, args...)...)
	if code != 4 || !strings.Contains(errs, "over budget") || len(e.ran()) != 0 || len(e.entries()) != 0 {
		t.Fatalf("under a $5 budget: %d %s %v", code, errs, e.ran())
	}
}

// No permission to read the bucket or Monitoring: still an estimate, a range, a warning.
func TestLimitedPermissions(t *testing.T) {
	e := newEnv(t)
	e.denyBucket("locked")
	e.deny = true
	e.files("photos", 1000, 1<<10)
	b := e.estimate("cp", "-r", "./photos", "gs://locked")
	if b.Kind != "estimated" || b.Confidence != "low" || !b.BigGap || b.Worst < 5*b.Expected {
		t.Fatalf("%+v", b)
	}
	if len(b.Missing) == 0 || b.Missing[0].Permission != "storage.buckets.get" || !strings.Contains(strings.Join(b.Warnings, "\n"), "Storage class unknown") {
		t.Fatalf("missing %v warnings %v", b.Missing, b.Warnings)
	}
	// The bucket is readable but Monitoring isn't: the count is unknown, the range widens.
	e.bucket("half", "ARCHIVE", "us-central1", "region", 7)
	b = e.estimate("ls", "-r", "gs://half")
	found := false
	for _, m := range b.Missing {
		found = found || m.Permission == "monitoring.timeSeries.list"
	}
	if !found || b.Worst <= b.Expected || e.hits.Load() == 0 {
		t.Fatalf("monitoring denied: %+v (hits %d)", b, e.hits.Load())
	}
	e.lookupsOnly()
}
