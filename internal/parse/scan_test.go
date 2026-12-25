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
		// A substitution right after `do` runs inside the loop.
		{`while true; do out=$(gcloud storage ls gs://b); sleep 1; done`, "while", "gcloud storage ls gs://b", 0, "gcloud"},
		{`for i in 1 2 3; do X=$(gcloud storage ls gs://b); done`, "for", "gcloud storage ls gs://b", 3, "gcloud"},
		{"# don't upload twice\ngcloud storage cp a gs://b # the photos", "", "gcloud storage cp a gs://b", 1, "gcloud"},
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

// Redirections are not arguments: `2>&1` once left "2>" as a destination, which turned an upload
// into a download from the bucket.
func TestSplitShellRedirections(t *testing.T) {
	for line, want := range map[string]string{
		`gcloud storage cp -r files gs://b/ 2>&1 | tail -3`: "gcloud storage cp -r files gs://b/|tail -3",
		`gcloud storage cp a gs://b > log.txt`:              "gcloud storage cp a gs://b",
		`gcloud storage cp a gs://b >>log 2>/dev/null`:      "gcloud storage cp a gs://b",
		`gcloud storage cp a gs://b &> out`:                 "gcloud storage cp a gs://b",
		`gcloud storage cp a gs://b 2> "err file" < in`:     "gcloud storage cp a gs://b",
		`gcloud storage cp a2 gs://b`:                       "gcloud storage cp a2 gs://b",
		`a && b || c; d & e`:                                "a|b|c|d|e",
	} {
		var got []string
		for _, w := range SplitShell(line) {
			got = append(got, strings.Join(w, " "))
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%s:\n got  %q\n want %q", line, strings.Join(got, "|"), want)
		}
	}
}

// A command substitution stays in its word, as written, and its commands are found too.
func TestSplitShellSubstitution(t *testing.T) {
	got := SplitShell("B=$(cat bucket.txt); X=\"$(gcloud storage ls gs://a)\" gcloud storage cp `ls` gs://$B/")
	want := [][]string{{"cat", "bucket.txt"}, {"B=$(cat bucket.txt)"}, {"gcloud", "storage", "ls", "gs://a"}, {"ls"},
		{"X=$(gcloud storage ls gs://a)", "gcloud", "storage", "cp", "`ls`", "gs://$B/"}}
	if len(got) != len(want) {
		t.Fatalf("%q", got)
	}
	for i := range want {
		if strings.Join(got[i], "\x00") != strings.Join(want[i], "\x00") {
			t.Errorf("%d: %q, want %q", i, got[i], want[i])
		}
	}
}

func TestScanCd(t *testing.T) {
	for _, c := range []struct{ line, dir, unknown string }{
		{`cd /work && gcloud storage cp -r files gs://b/`, "/work", ""},
		{`cd /work; cd sub && gcloud storage cp x gs://b`, "/work/sub", ""},
		{`cd sub && gcloud storage cp x gs://b`, "sub", ""},
		{`cd ~/w && gcloud storage cp x gs://b`, "~/w", ""},
		{`cd && gcloud storage cp x gs://b`, "~", ""},
		{`gcloud storage cp x gs://b`, "", ""},
		{`cd $D && gcloud storage cp x gs://b`, "", "cd $D"},
		{`cd "$(dirname f)" && gcloud storage cp x gs://b`, "", "cd $(dirname f)"},
		{`cd - && gcloud storage cp x gs://b`, "", "cd -"},
		{`cd $D; cd /abs && gcloud storage cp x gs://b`, "/abs", ""},
		{`cd $D; cd rel && gcloud storage cp x gs://b`, "", "cd $D"},
		{`(cd /tmp && tar cf a.tar x) && gcloud storage cp a.tar gs://b`, "", ""},
		{`X=$(cd /tmp; pwd) && gcloud storage cp x gs://b`, "", ""},
		{`test -d x || cd y; gcloud storage cp x gs://b`, "", "cd y"},
		{`if [ -d y ]; then cd y; fi; gcloud storage cp x gs://b`, "", "cd y"},
		{`for d in a b; do cd $d; done; gcloud storage cp x gs://b`, "", "cd $d"},
	} {
		got := Scan(c.line)
		if len(got) != 1 {
			t.Errorf("%s: found %d", c.line, len(got))
			continue
		}
		if got[0].Dir != c.dir || got[0].DirUnknown != c.unknown {
			t.Errorf("%s: dir %q unknown %q, want %q %q", c.line, got[0].Dir, got[0].DirUnknown, c.dir, c.unknown)
		}
	}
}

// Every gcloud command is found (storage, or priced as a resource), in loops too.
func TestScanFindsResourceCommands(t *testing.T) {
	got := Scan(`find . -exec gcloud compute ssh {} \;`)
	if len(got) != 1 || got[0].Loop != "find -exec" || got[0].Tool != "gcloud" {
		t.Fatalf("%+v", got)
	}
}
