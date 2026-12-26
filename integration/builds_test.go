package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Cloud Build, end to end with the fake gcloud: no real build starts.

// The owner's command, with a made-up project.
const packBuild = "gcloud builds submit --project=P --region=us-central1 --default-buckets-behavior=regional-user-owned-bucket " +
	"--pack=image=us-central1-docker.pkg.dev/P/repo/img:tag,env=GOOGLE_BUILDABLE=./killswitch --quiet ."

func TestBuildThroughWrapper(t *testing.T) {
	e, _ := wrapEnv(t)
	// Default limits: GCOST_MAX $1. 60 minutes on e2-standard-2 = $0.36: runs without asking.
	code, _, errs := e.sh(packBuild, "")
	if code != 0 || !strings.Contains(errs, "$0.36") {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 1 || es[0].Expected < 0.3599 || es[0].Expected > 0.3601 || es[0].Running != nil || es[0].Exit == nil || *es[0].Exit != 0 {
		t.Fatalf("%+v", es)
	}
	if l := e.log(); len(l) != 1 || !strings.HasPrefix(l[0], "builds submit") {
		t.Fatalf("gcloud calls: %q", l)
	}
	// A failed (or timed-out) build is still billed: it counts.
	e.exitCode(1)
	if code, _, _ := e.sh(packBuild, ""); code != 1 {
		t.Fatalf("failed build: %d", code)
	}
	if es := e.held(); len(es) != 2 || es[1].Expected < 0.3599 {
		t.Fatalf("%+v", es)
	}
	e.exitCode(0)
	// e2-highcpu-32: 60 × $0.0624 = $3.74, above GCOST_MAX: stopped.
	if code, _, errs := e.sh(strings.Replace(packBuild, " --quiet", " --machine-type=e2-highcpu-32 --quiet", 1), ""); code != 6 || !strings.Contains(errs, "$3.74") {
		t.Fatalf("%d %s", code, errs)
	}
	// Over the budget: stopped as usual.
	e.vars["GCOST_BUDGET"] = "0.50/day"
	if code, _, errs := e.sh(packBuild, ""); code != 6 || !strings.Contains(errs, "budget") {
		t.Fatalf("over budget: %d %s", code, errs)
	}
	e.vars["GCOST_BUDGET"] = "20/day"
	// A build from cloudbuild.yaml can do anything: it asks, with its minutes priced.
	os.WriteFile(filepath.Join(e.work, "cloudbuild.yaml"), []byte("steps:\n- name: gcr.io/cloud-builders/gcloud\n  args: [run, deploy, svc]\ntimeout: 600s\n"), 0o644)
	if code, _, errs := e.sh("gcloud builds submit --project=P .", ""); code != 6 || !strings.Contains(errs, "can deploy or create billed things") || !strings.Contains(errs, "$0.06") {
		t.Fatalf("config: %d %s", code, errs)
	}
	for _, c := range []string{"gcloud builds triggers run t --branch=main", "gcloud builds retry 1234-abcd", "gcloud run deploy svc --source ."} {
		if code, _, _ := e.sh(c, ""); code != 6 {
			t.Errorf("%s: %d", c, code)
		}
	}
}

func TestBuildHookAndMCP(t *testing.T) {
	e := newEnv(t)
	if d, r := e.hook(false, "s", "t1", packBuild, nil); d != "" {
		t.Fatalf("pack build asked: %q %s", d, r)
	}
	es := e.entries()
	if len(es) != 1 || es[0].Expected < 0.3599 || es[0].Expected > 0.3601 {
		t.Fatalf("%+v", es)
	}
	if d, r := e.hook(false, "s", "t2", strings.Replace(packBuild, " --quiet", " --timeout=24h --quiet", 1), nil); d != "ask" || !strings.Contains(r, "$8.64") {
		t.Fatalf("24h: %q %s", d, r)
	}
	os.WriteFile(filepath.Join(e.work, "cloudbuild.yaml"), []byte("steps: []\n"), 0o644)
	if d, r := e.hook(false, "s", "t3", "gcloud builds submit .", nil); d != "ask" || !strings.Contains(r, "can deploy or create billed things") {
		t.Fatalf("config: %q %s", d, r)
	}
	if d, _ := e.hook(false, "s", "t4", "gcloud builds approve 1234-abcd", nil); d != "ask" {
		t.Fatalf("approve: %q", d)
	}
	sc := mcpEstimate(t, e, packBuild, "")
	if sc["kind"] != "estimated" || sc["expected"].(float64) < 0.3599 || sc["expected"].(float64) > 0.3601 {
		t.Fatalf("%v", sc)
	}
	if len(e.log()) != 0 {
		t.Fatalf("gcost ran gcloud: %q", e.log())
	}
}
