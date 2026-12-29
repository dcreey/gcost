package parse

import (
	"reflect"
	"strings"
	"testing"
)

func p(t *testing.T, line string) *Command {
	t.Helper()
	c, err := Parse(strings.Fields(line))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseForms(t *testing.T) {
	for _, line := range []string{
		"gcloud storage cp -r ./photos gs://b",
		"storage cp -r ./photos gs://b",
		"cp -r ./photos gs://b",
		"gcloud --project my-proj storage cp --recursive ./photos gs://b",
		"/usr/bin/gcloud -q beta storage cp -R ./photos gs://b",
	} {
		c := p(t, line)
		if c.Name != "cp" || c.Kind != Estimated || !c.Recursive() || !reflect.DeepEqual(c.Args, []string{"./photos", "gs://b"}) {
			t.Errorf("%q -> %+v", line, c)
		}
	}
}

func TestFlags(t *testing.T) {
	c := p(t, "gcloud storage cp -rn -s archive --content-type text/plain --cache-control=no-cache a b gs://x")
	if !c.Has("no-clobber") || c.Flag("storage-class") != "archive" || c.Flag("content-type") != "text/plain" || c.Flag("cache-control") != "no-cache" {
		t.Errorf("%+v", c.Flags)
	}
	if !reflect.DeepEqual(c.Args, []string{"a", "b", "gs://x"}) {
		t.Errorf("args %v", c.Args)
	}
	c = p(t, "gcloud storage rsync -r -d -x .*\\.tmp ./a gs://b")
	if !c.Has("delete-unmatched-destination-objects") || c.Flag("exclude") != ".*\\.tmp" || len(c.Args) != 2 {
		t.Errorf("rsync %+v", c)
	}
	c = p(t, "gcloud storage cp -k a gs://b")
	if len(c.Unknown) != 1 || c.Unknown[0] != "-k" {
		t.Errorf("unknown flags %v", c.Unknown)
	}
	c = p(t, "gcloud storage cat -r 0-99 gs://b/o")
	if c.Flag("range") != "0-99" || c.Args[0] != "gs://b/o" {
		t.Errorf("cat %+v", c)
	}
}

func TestKinds(t *testing.T) {
	cases := map[string]Kind{
		"gcloud storage objects update gs://b/o --storage-class=COLDLINE":             Estimated,
		"gcloud storage buckets update gs://b --default-storage-class=STANDARD":       Estimated,
		"gcloud storage buckets describe gs://b":                                      Trivial,
		"gcloud storage buckets create gs://b --location=us-central1":                 Trivial,
		"gcloud storage buckets add-iam-policy-binding gs://b --member=x --role=y":    Trivial,
		"gcloud storage sign-url gs://b/o":                                            Trivial,
		"gcloud storage buckets relocate gs://b --location=us":                        Estimated,
		"gcloud storage batch-operations jobs create j --bucket=b --put-metadata=a=b": NotEstimated,
		"gcloud storage batch-operations jobs list":                                   Trivial,
		"gcloud storage batch-operations jobs describe j":                             Trivial,
		"gcloud storage batch-operations jobs cancel j":                               Trivial,
		"gcloud storage batch-operations jobs delete j":                               Trivial,
		"gcloud storage batch-operations bucket-operations list --job=j":              Trivial,
		"gcloud storage diagnose gs://b":                                              NotEstimated,
		"gcloud storage frobnicate":                                                   NotEstimated,
		"gcloud compute instances list":                                               NotStorage,
		"gcloud storage cp --help":                                                    Trivial,
	}
	for line, want := range cases {
		if c := p(t, line); c.Kind != want {
			t.Errorf("%q: kind %s, want %s (%s)", line, c.Kind, want, c.Reason)
		}
	}
	if c := p(t, "gcloud storage objects update gs://b/o --storage-class=COLDLINE"); c.Name != "objects update" || c.Flag("storage-class") != "COLDLINE" {
		t.Errorf("%+v", c)
	}
	if c := p(t, "gcloud storage cp -r ./p gs://b"); c.String() != "gcloud storage cp -r ./p gs://b" {
		t.Errorf("String() = %q", c.String())
	}
}

func TestURLs(t *testing.T) {
	b, o := SplitURL("gs://bkt/a/b.jpg")
	if b != "bkt" || o != "a/b.jpg" {
		t.Error(b, o)
	}
	if !IsCloud("gs://x") || IsCloud("./x") || !IsOtherCloud("s3://x") || IsOtherCloud("file://x") || !HasWildcard("gs://b/*.jpg") {
		t.Error("url helpers")
	}
}

func TestFindStorageCommands(t *testing.T) {
	line := `cd /tmp && FOO=1 gcloud storage cp -r "./my photos" gs://b; echo done | gcloud --project p storage ls gs://b && gcloud compute ls`
	got := FindStorageCommands(line)
	if len(got) != 2 || got[0][4] != "./my photos" || got[1][3] != "storage" {
		t.Fatalf("%q", got)
	}
	if len(FindStorageCommands("echo gcloud storage cp")) != 0 {
		t.Error("an echo is not a command")
	}
	if w := SplitShell(`a 'b c' "d \"e\"" f\ g`); !reflect.DeepEqual(w, [][]string{{"a", "b c", `d "e"`, "f g"}}) {
		t.Errorf("%q", w)
	}
}
