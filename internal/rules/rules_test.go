package rules

import (
	"strings"
	"testing"

	"github.com/dcreey/gcost/data"
)

func TestEmbeddedRules(t *testing.T) {
	o, err := Parse(data.Ops)
	if err != nil {
		t.Fatal(err)
	}
	if o.Class("storage.objects.insert") != "A" || o.Class("storage.objects.get") != "B" || o.Class("storage.objects.delete") != "free" || o.Class("storage.objects.list") != "A" {
		t.Error("method classes")
	}
	if o.MinDays("archive") != 365 || o.MinDays("COLDLINE") != 90 || o.MinDays("NEARLINE") != 30 || o.MinDays("STANDARD") != 0 {
		t.Error("minimum durations")
	}
	if o.ListPageSize != 1000 || o.Gcloud.ResumableThreshold != 8<<20 || o.Gcloud.ParallelCompositeThreshold != 150<<20 || o.SoftDeleteDefaultDays != 7 {
		t.Error("defaults")
	}
	for _, r := range o.Rules {
		if !strings.HasPrefix(o.Sources[r.Source], "https://") {
			t.Errorf("rule %s has no https source", r.ID)
		}
	}
	if !strings.Contains(o.Cite("listing-pages"), "checked 2026-") || o.URL("nope") != "" {
		t.Error("citations")
	}
}

func TestRejectsBadRules(t *testing.T) {
	for _, bad := range []string{
		`{}`,
		`{"listPageSize":1000,"gcloud":{"resumableThreshold":1},"sources":{"s":"https://x"},"methods":{"m":{"class":"C","source":"s"}}}`,
		`{"listPageSize":1000,"gcloud":{"resumableThreshold":1},"sources":{"s":"https://x"},"methods":{"m":{"class":"A","source":"zz"}}}`,
		`{"listPageSize":1000,"gcloud":{"resumableThreshold":1},"sources":{"s":"https://x"},"methods":{"m":{"class":"A","source":"s"}},"rules":[{"id":"r","source":"s"}]}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
