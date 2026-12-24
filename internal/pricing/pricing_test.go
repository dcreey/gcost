package pricing

import (
	"math"
	"os"
	"testing"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
)

func fixture(t *testing.T) *Prices {
	t.Helper()
	b, err := os.ReadFile("../../testdata/prices.json")
	if err != nil {
		t.Fatal(err)
	}
	f, err := catalog.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return New(f)
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9*math.Max(1, math.Abs(want)) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

var iowa = Location{Name: "us-central1", Type: "region"}

func TestOperationPrices(t *testing.T) {
	p := fixture(t)
	cases := []struct {
		loc       Location
		class, op string
		hns, auto bool
		want      float64
	}{
		{iowa, "ARCHIVE", "A", false, false, 0.00005},
		{iowa, "ARCHIVE", "B", false, false, 0.00005},
		{iowa, "STANDARD", "A", false, false, 0.000005},
		{iowa, "STANDARD", "B", false, false, 0.0000004},
		{iowa, "NEARLINE", "A", false, false, 0.00001},
		{iowa, "COLDLINE", "A", false, false, 0.00002},
		{iowa, "ARCHIVE", "A", true, false, 0.000065},
		{iowa, "ARCHIVE", "A", false, true, 0.000005}, // Autoclass: Standard rate
		{ParseLocation("NAM4", ""), "ARCHIVE", "A", false, false, 0.0001},
		{ParseLocation("US", ""), "ARCHIVE", "A", false, false, 0.0001},
		{ParseLocation("US", ""), "STANDARD", "A", false, false, 0.00001},
	}
	for _, c := range cases {
		r, err := p.Op(c.loc, c.class, c.op, c.hns, c.auto)
		if err != nil {
			t.Fatalf("%v %s %s: %v", c.loc, c.class, c.op, err)
		}
		near(t, r.Description, r.Price, c.want)
	}
}

func TestFreeTierIsReportedNotSubtracted(t *testing.T) {
	p := fixture(t)
	r, _ := p.Op(iowa, "STANDARD", "A", false, false)
	if r.FreeUnits != 5000 {
		t.Errorf("free units = %v, want 5000", r.FreeUnits)
	}
	near(t, "charge for 5000 ops", r.Charge(5000), 5000*0.000005)
	s, _ := p.Storage(iowa, "STANDARD")
	near(t, "standard storage", s.Price, 0.02)
}

func TestStorageEarlyDeleteRetrieval(t *testing.T) {
	p := fixture(t)
	s, err := p.Storage(iowa, "ARCHIVE")
	if err != nil {
		t.Fatal(err)
	}
	near(t, "archive iowa", s.Price, 0.0012)
	ed, err := p.EarlyDelete(iowa, "ARCHIVE")
	if err != nil || ed.Unit != "GiBy.d" {
		t.Fatal(ed, err)
	}
	near(t, "archive early delete", ed.Price, 0.00004)
	d, err := p.Storage(ParseLocation("nam4", ""), "STANDARD")
	if err != nil {
		t.Fatal(err)
	}
	near(t, "nam4 standard", d.Price, 0.044)
	for class, want := range map[string]float64{"NEARLINE": 0.01, "COLDLINE": 0.02, "ARCHIVE": 0.05, "STANDARD": 0} {
		r, err := p.Retrieval(class)
		if err != nil {
			t.Fatal(err)
		}
		near(t, class+" retrieval", r.Price, want)
	}
	// Fallback when no Early Delete SKU exists: the monthly rate spread over days.
	ed, err = p.EarlyDelete(ParseLocation("europe-west1", ""), "STANDARD")
	if err != nil {
		t.Fatal(err)
	}
	near(t, "derived per-day", ed.Price, 0.02*12/365)
}

func TestNetwork(t *testing.T) {
	p := fixture(t)
	eg, err := p.InternetEgress("worldwide")
	if err != nil {
		t.Fatal(err)
	}
	near(t, "first GiB", eg.Price, 0.12)
	// The free 100 GiB is assumed used: the $0.12 tier then covers 924 GiB (100 to 1,024), then $0.11.
	near(t, "2000 GiB", eg.Charge(2000), 924*0.12+(2000-924)*0.11)
	tr, _ := p.Transfer(iowa, Location{Name: "us-east1", Type: "region"})
	near(t, "within NA", tr.Price, 0.02)
	tr, _ = p.Transfer(iowa, Location{Name: "europe-west1", Type: "region"})
	near(t, "NA to Europe", tr.Price, 0.05)
	tr, _ = p.Transfer(iowa, iowa)
	near(t, "same location", tr.Price, 0)
	rep, _ := p.Replication(ParseLocation("nam4", ""), false)
	near(t, "replication NA", rep.Price, 0.02)
	rep, _ = p.Replication(ParseLocation("nam4", ""), true)
	near(t, "turbo NA", rep.Price, 0.04)
	rep, _ = p.Replication(iowa, false)
	near(t, "single region", rep.Price, 0)
	if _, err := p.InternetEgress("moon"); err == nil {
		t.Error("unknown destination accepted")
	}
}

func TestLocationsAndClasses(t *testing.T) {
	if l := ParseLocation("EU", ""); l.Name != "europe" || l.Type != "multi-region" {
		t.Error(l)
	}
	if l := ParseLocation("US-CENTRAL1", "region"); l.Name != "us-central1" {
		t.Error(l)
	}
	if NormalizeClass("") != "STANDARD" || NormalizeClass("archive") != "ARCHIVE" {
		t.Error("NormalizeClass")
	}
	if _, err := ClassName("GLACIER"); err == nil {
		t.Error("unknown class accepted")
	}
	for loc, want := range map[string]string{"asia-southeast2": "Indonesia", "nam4": "Northern America", "eur4": "Europe", "australia-southeast1": "Oceania", "me-west1": "Middle East"} {
		if Continent(loc) != want {
			t.Errorf("Continent(%s) = %s", loc, Continent(loc))
		}
	}
}

// The embedded price file must contain every SKU family gcost looks up (values change weekly).
func TestEmbeddedPricesHaveWhatGcostNeeds(t *testing.T) {
	f, err := catalog.Parse(data.Prices)
	if err != nil {
		t.Fatal(err)
	}
	p := New(f)
	for _, loc := range []Location{iowa, ParseLocation("US", ""), ParseLocation("nam4", ""), ParseLocation("europe-west1", "")} {
		for _, cl := range []string{"STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE"} {
			for _, op := range []string{"A", "B"} {
				if _, err := p.Op(loc, cl, op, false, false); err != nil {
					t.Error(err)
				}
			}
			if _, err := p.Storage(loc, cl); err != nil {
				t.Error(err)
			}
		}
	}
	for _, d := range []string{"worldwide", "apac", "china", "australia"} {
		if _, err := p.InternetEgress(d); err != nil {
			t.Error(err)
		}
	}
}
