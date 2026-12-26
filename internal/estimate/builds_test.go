package estimate

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The command the owner runs (made-up project): a buildpacks image build.
const packBuild = "gcloud builds submit --project=P --region=us-central1 --default-buckets-behavior=regional-user-owned-bucket " +
	"--pack=image=us-central1-docker.pkg.dev/P/repo/img:tag,env=GOOGLE_BUILDABLE=./killswitch --quiet ."

func buildBill(t *testing.T, ov Overrides, w Where, line string) *Bill {
	t.Helper()
	return (&Estimator{Ov: ov}).Resource(strings.Fields(line), bqTable(t), w)
}

func about(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestBuildRates(t *testing.T) {
	rt := bqTable(t)
	for mt, p := range map[string]float64{"e2-medium": 0.003, "e2-standard-2": 0.006, "e2-highcpu-8": 0.0156,
		"e2-highcpu-32": 0.0624, "n1-highcpu-8": 0.0156, "n1-highcpu-32": 0.0624} {
		r, ok := rt.Get("build."+mt, "global")
		if !ok || r.Price != p || r.Unit != "min" || !strings.Contains(r.Source, "cloud.google.com/build/pricing") {
			t.Errorf("%s: %+v", mt, r)
		}
		if (r.Free == 2500) != (mt == "e2-standard-2") {
			t.Errorf("%s free %v", mt, r.Free)
		}
	}
	if r, ok := rt.Get("build.disk", "global"); !ok || r.Price != 0.000232877 || r.Unit != "GiBy.h" {
		t.Errorf("disk %+v", r)
	}
}

func TestBuildPackPriced(t *testing.T) {
	b := buildBill(t, Overrides{}, Where{}, packBuild)
	// 60 minutes (the default timeout) on e2-standard-2 (the default machine) at $0.006.
	if b.Kind != "estimated" || !about(b.Expected, 0.36) || !about(b.Worst, 0.36) || b.Resource != nil || b.Running != "" {
		t.Fatalf("%+v", b)
	}
	t.Log(b.Text())
	if ResourceKind(strings.Fields(packBuild)) != "priced" {
		t.Fatal("kind")
	}
	txt := strings.Join(b.Assumptions, "\n")
	for _, want := range []string{"60 minutes, from Cloud Build's default", "may cost $0", "used up", "us-central1", "Not priced"} {
		if !strings.Contains(txt, want) {
			t.Errorf("no %q in %s", want, txt)
		}
	}
	if b.BigGap || len(b.Unresolved) > 0 {
		t.Fatalf("%+v", b)
	}
}

func TestBuildFlags(t *testing.T) {
	for line, want := range map[string]float64{
		"gcloud builds submit --tag=gcr.io/p/i .":                                        0.36,
		"gcloud builds submit -t gcr.io/p/i .":                                           0.36,
		"gcloud beta builds submit --tag gcr.io/p/i --async .":                           0.36,
		"gcloud alpha builds submit --tag gcr.io/p/i --suppress-logs .":                  0.36,
		"gcloud builds submit --tag gcr.io/p/i --timeout=600 .":                          0.06,
		"gcloud builds submit --tag gcr.io/p/i --timeout=10m .":                          0.06,
		"gcloud builds submit --tag gcr.io/p/i --timeout 1h30m .":                        0.54,
		"gcloud builds submit --tag gcr.io/p/i --timeout=PT2H .":                         0.72,
		"gcloud builds submit --tag gcr.io/p/i --timeout=5m --timeout=24h .":             8.64, // the last one counts, as in gcloud
		"gcloud builds submit --tag gcr.io/p/i --machine-type=e2-highcpu-8 .":            60 * 0.0156,
		"gcloud builds submit --tag gcr.io/p/i --machine-type=E2_HIGHCPU_32 .":           60 * 0.0624,
		"gcloud builds submit --tag gcr.io/p/i --machine-type e2-medium --timeout=20m .": 20 * 0.003,
		// 200 GB: 100 GB beyond the free 100, for one hour.
		"gcloud builds submit --tag gcr.io/p/i --disk-size=200GB .": 0.36 + 100*0.000232877,
		"gcloud builds submit --tag gcr.io/p/i --disk-size 200 .":   0.36 + 100*0.000232877,
	} {
		b := buildBill(t, Overrides{}, Where{}, line)
		if b.Kind != "estimated" || !about(b.Expected, want) || !about(b.Worst, want) {
			t.Errorf("%s: %s %v (want %v) %s", line, b.Kind, b.Expected, want, b.Reason)
		}
	}
	// gcloud's builds/timeout setting counts when there's no flag; the flag wins over it.
	if b := buildBill(t, Overrides{}, Where{BuildTimeout: "1200"}, "gcloud builds submit --tag gcr.io/p/i ."); !about(b.Expected, 0.12) {
		t.Errorf("property: %v", b.Expected)
	}
	if b := buildBill(t, Overrides{}, Where{BuildTimeout: "1200"}, "gcloud builds submit --tag gcr.io/p/i --timeout=5m ."); !about(b.Expected, 0.03) {
		t.Errorf("flag over property: %v", b.Expected)
	}
	// Not the free machine: says so.
	b := buildBill(t, Overrides{}, Where{}, "gcloud builds submit --tag gcr.io/p/i --machine-type=e2-highcpu-8 .")
	if !strings.Contains(strings.Join(b.Assumptions, " "), "cover only e2-standard-2, not e2-highcpu-8") {
		t.Errorf("%v", b.Assumptions)
	}
}

func TestBuildDuration(t *testing.T) {
	for s, want := range map[string]time.Duration{"600": 10 * time.Minute, "660s": 11 * time.Minute, "2h15m5s": 2*time.Hour + 15*time.Minute + 5*time.Second,
		"1.5h": 90 * time.Minute, "PT1H30M": 90 * time.Minute, "P1D": 24 * time.Hour, "1d": 24 * time.Hour} {
		if d, ok := buildDuration(s); !ok || d != want {
			t.Errorf("%s: %v %v", s, d, ok)
		}
	}
	for _, s := range []string{"", "0", "-5", "ten", "10x", "P", "PT", "$_T"} {
		if _, ok := buildDuration(s); ok {
			t.Errorf("%q read", s)
		}
	}
}

func TestBuildStillAsks(t *testing.T) {
	for line, why := range map[string]string{
		"gcloud builds submit --tag gcr.io/p/i --worker-pool=projects/p/locations/us-central1/workerPools/w .": "private pool",
		"gcloud alpha builds submit --tag gcr.io/p/i --memory=8GB .":                                           "private pool",
		"gcloud builds submit --tag gcr.io/p/i --machine-type=n2-standard-4 .":                                 "no Cloud Build price for machine type `n2-standard-4`",
		"gcloud builds submit --tag gcr.io/p/i --timeout=ten .":                                                "can't read the build timeout",
		"gcloud builds submit --tag gcr.io/p/i --timeout=0 .":                                                  "can't read the build timeout",
		"gcloud builds submit --tag gcr.io/p/i --timeout=25h .":                                                "maximum of 24 hours",
		"gcloud builds submit --tag gcr.io/p/i --disk-size=lots .":                                             "--disk-size",
		"gcloud builds submit --tag gcr.io/p/i --flags-file=f.yaml .":                                          "flags-file",
		"gcloud builds submit --tag gcr.io/p/i --config=c.yaml .":                                              "more than one",
		"gcloud builds submit --config=gs://b/cloudbuild.yaml gs://b/src.tgz":                                  "isn't a local file",
		"gcloud builds submit .": "can't read it",
	} {
		b := buildBill(t, Overrides{Dir: t.TempDir()}, Where{}, line)
		if b.Kind != "not-estimated" || !strings.Contains(b.Reason, why) {
			t.Errorf("%s: %s %q", line, b.Kind, b.Reason)
		}
	}
	for _, line := range []string{"gcloud builds triggers run t --branch=main", "gcloud builds retry 1234-abcd",
		"gcloud builds approve 1234-abcd", "gcloud beta builds retry 1234", "gcloud run deploy svc --source .",
		"gcloud run deploy svc --region us-central1", "gcloud builds worker-pools create w --region us-central1"} {
		if k := ResourceKind(strings.Fields(line)); k != "ask" {
			t.Errorf("%s: %s", line, k)
		}
	}
	if b := buildBill(t, Overrides{}, Where{}, "gcloud run deploy svc --source ."); !strings.Contains(b.Reason, "Cloud Build") {
		t.Errorf("%q", b.Reason)
	}
}

func writeConfig(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A build from a config runs whatever its steps say: priced for its minutes (the config's machine
// type and timeout count), but it still asks.
func TestBuildConfigAsksWithMinutes(t *testing.T) {
	yaml := `steps:
- name: gcr.io/cloud-builders/docker
  args: ['build', '-t', 'gcr.io/p/i', '.']
  timeout: 300s
- name: gcr.io/google.com/cloudsdktool/cloud-sdk
  entrypoint: bash
  args:
  - -c
  - |
    gcloud run deploy svc --image gcr.io/p/i && echo *done*
timeout: 1200s # the build's
options:
  machineType: 'E2_HIGHCPU_8'
  logging: CLOUD_LOGGING_ONLY
images: ['gcr.io/p/i']
`
	dir := writeConfig(t, "cloudbuild.yaml", yaml)
	b := buildBill(t, Overrides{Dir: dir}, Where{}, "gcloud builds submit .")
	// 20 minutes on e2-highcpu-8.
	if b.Kind != "not-estimated" || !about(b.Worst, 20*0.0156) || !strings.Contains(b.Reason, "can deploy or create billed things") {
		t.Fatalf("%s %v %q", b.Kind, b.Worst, b.Reason)
	}
	// The flag wins over the config.
	b = buildBill(t, Overrides{Dir: dir}, Where{}, "gcloud builds submit --machine-type=e2-medium --timeout=10m .")
	if !about(b.Worst, 10*0.003) {
		t.Fatalf("%v", b.Worst)
	}
	// --config names it, relative to the current directory; JSON too.
	dir = writeConfig(t, "build.json", `{"steps":[{"name":"x","timeout":"5s"}],"timeout":"1800s","options":{"machineType":"N1_HIGHCPU_32","diskSizeGb":"300"}}`)
	b = buildBill(t, Overrides{Dir: dir}, Where{}, "gcloud builds submit --config=build.json .")
	if b.Kind != "not-estimated" || !about(b.Worst, 30*0.0624+200*0.5*0.000232877) {
		t.Fatalf("%s %v %q", b.Kind, b.Worst, b.Reason)
	}
	// Things gcost can't be sure of ask without a price.
	for body, why := range map[string]string{
		"steps: []\noptions:\n  pool:\n    name: projects/p/locations/l/workerPools/w\n": "private pool",
		"steps: []\noptions:\n  machineType: ${_MACHINE}\n":                              "substitution",
		"steps: []\ntimeout: $_T\n":                                                      "substitution",
		"steps: []\noptions: *opts\n":                                                    "YAML gcost doesn't read",
		"steps: []\noptions: {machineType: E2_HIGHCPU_8}\n":                              "YAML gcost doesn't read",
		"<<: *base\nsteps: []\n":                                                         "YAML gcost doesn't read",
		"steps: []\noptions:\n  machineType: E2_HIGHCPU_64\n":                            "no Cloud Build price for machine type `e2-highcpu-64`",
	} {
		dir := writeConfig(t, "cloudbuild.yaml", body)
		b := buildBill(t, Overrides{Dir: dir}, Where{}, "gcloud builds submit .")
		if b.Kind != "not-estimated" || !strings.Contains(b.Reason, why) || b.Worst != 0 {
			t.Errorf("%q: %s %v %q", body, b.Kind, b.Worst, b.Reason)
		}
	}
	// A cd gcost couldn't follow, or a config named by a variable: can't find it.
	if b := buildBill(t, Overrides{DirUnknown: "$D"}, Where{}, "gcloud builds submit ."); !strings.Contains(b.Reason, "can't follow") {
		t.Errorf("%q", b.Reason)
	}
	if b := buildBill(t, Overrides{Unexpanded: true}, Where{}, "gcloud builds submit --tag=gcr.io/p/i $BUILD_ARGS ."); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "$BUILD_ARGS") {
		t.Errorf("%s %q", b.Kind, b.Reason)
	}
	if b := buildBill(t, Overrides{Unexpanded: true}, Where{}, "gcloud builds submit --config=$CFG ."); !strings.Contains(b.Reason, "can't see which build config") {
		t.Errorf("%q", b.Reason)
	}
}
