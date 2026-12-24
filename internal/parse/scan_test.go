package parse

import (
	"strings"
	"testing"
)

func TestScanLoops(t *testing.T) {
	for _, c := range []struct {
		line, loop, words string
		runs              int
		tool              string
	}{
		{`gcloud storage cp a gs://b`, "", "gcloud storage cp a gs://b", 1, "gcloud"},
		{`for f in a.jpg b.jpg c.jpg; do gcloud storage cp "$f" gs://b; done`, "for", "gcloud storage cp $f gs://b", 3, "gcloud"},
		{"for f in *.jpg\ndo\n  gcloud storage cp $f gs://b\ndone", "for", "gcloud storage cp $f gs://b", 0, "gcloud"},
		{`for i in {1..50}; do gcloud storage cp x gs://b/$i; done`, "for", "gcloud storage cp x gs://b/$i", 50, "gcloud"},
		{`for f in $(ls); do gcloud storage cp $f gs://b; done`, "for", "gcloud storage cp $f gs://b", 0, "gcloud"},
		{`ls | while read f; do gcloud storage cp "$f" gs://b; done`, "while", "gcloud storage cp $f gs://b", 0, "gcloud"},
		{`until false; do gcloud storage ls gs://b; done`, "until", "gcloud storage ls gs://b", 0, "gcloud"},
		{`ls *.jpg | xargs -n1 -I{} gcloud storage cp {} gs://b`, "xargs", "gcloud storage cp {} gs://b", 0, "gcloud"},
		{`parallel gcloud storage cp {} gs://b ::: a b`, "parallel", "gcloud storage cp {} gs://b", 2, "gcloud"},
		{`find . -name '*.jpg' -exec gcloud storage cp {} gs://b \;`, "find -exec", "gcloud storage cp {} gs://b", 0, "gcloud"},
		{`for f in a b; do gsutil cp $f gs://b; done`, "for", "gsutil cp $f gs://b", 2, "gsutil"},
		{`for d in x y; do for f in 1 2 3; do gcloud storage cp $d/$f gs://b; done; done`, "for", "gcloud storage cp $d/$f gs://b", 6, "gcloud"},
	} {
		got := Scan(c.line)
		if len(got) != 1 {
			t.Errorf("%s: found %d: %+v", c.line, len(got), got)
			continue
		}
		f := got[0]
		if f.Loop != c.loop || f.Runs != c.runs || strings.Join(f.Words, " ") != c.words || f.Tool != c.tool {
			t.Errorf("%s:\n got %+v", c.line, f)
		}
	}
	for _, none := range []string{
		`gsutil cp a gs://b`, // gsutil outside a loop isn't estimated or flagged
		`for f in a b; do echo $f; done`,
		`ls | xargs rm`,
		`find . -exec gcloud compute ssh {} \;`,
		`echo gcloud storage cp`,
	} {
		if got := Scan(none); len(got) != 0 {
			t.Errorf("%s: %+v", none, got)
		}
	}
	// After a loop closes, a command runs once again.
	got := Scan(`for f in a b; do gcloud storage cp $f gs://b; done; gcloud storage ls gs://b`)
	if len(got) != 2 || got[1].Loop != "" || got[1].Runs != 1 || got[0].Item != "a" || got[0].Var != "f" {
		t.Errorf("%+v", got)
	}
}
