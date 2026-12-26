package estimate

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/rates"
)

func res(t *testing.T, rt *rates.Table, line string) *Bill {
	t.Helper()
	return (&Estimator{}).Resource(strings.Fields(line), rt, Where{Project: "p"})
}

// withVMRates is the real table plus made-up custom N2 rates (none are in it yet).
func withVMRates(t *testing.T) *rates.Table {
	rt := bqTable(t)
	rt.Add([]rates.Rate{{Key: "gce.n2.custom-core", Region: "us-central1", Unit: "h", Price: 0.02, Source: "test"},
		{Key: "gce.n2.custom-ram", Region: "us-central1", Unit: "GiBy.h", Price: 0.002, Source: "test"}})
	return rt
}

func rate(t *testing.T, rt *rates.Table, key string) float64 {
	r, ok := rt.Get(key, "us-central1")
	if !ok {
		r, ok = rt.Get(key, "global")
	}
	if !ok {
		t.Fatalf("no %s", key)
	}
	return r.Price
}

func TestResourceKinds(t *testing.T) {
	for line, want := range map[string]string{
		"gcloud config list": "free", "gcloud auth login": "free", "gcloud compute instances list": "free",
		"gcloud compute instances describe vm --zone z": "free", "gcloud logging read x": "free",
		"gcloud projects add-iam-policy-binding p --member m --role r": "free", "gcloud iam service-accounts create sa": "free",
		"gcloud container clusters get-credentials c": "free", "gcloud compute ssh vm": "free", "gcloud services enable x": "free",
		"gcloud compute instances stop vm": "free", "gcloud beta compute instances list": "free",
		"gcloud compute instances create vm --machine-type=n2-standard-8": "priced", "gcloud alpha compute disks create d --size=10GB": "priced",
		"gcloud sql instances create db --tier=db-custom-1-3840": "priced", "gcloud container clusters create-auto c": "priced",
		"gcloud compute instances delete vm": "ends", "gcloud sql instances delete db": "ends",
		"gcloud compute instances start vm": "ask", "gcloud run deploy svc --image x": "ask", "gcloud redis instances create r": "ask",
		"gcloud compute routers create r": "ask", "gcloud functions deploy f": "ask", "gcloud dataproc clusters create d": "ask",
		"gcloud compute instances create vm --weird-flag value": "ask", "gcloud compute instances create --flags-file=f.yaml": "ask",
		"gcloud pubsub topics publish t --message hi": "unpriced", "gcloud compute instances add-tags vm --tags x": "unpriced",
	} {
		if got := ResourceKind(strings.Fields(line)); got != want {
			t.Errorf("%s: %s, want %s", line, got, want)
		}
	}
}

func TestMachineSpec(t *testing.T) {
	for typ, want := range map[string][3]float64{"n2-standard-8": {8, 32, 0}, "e2-standard-4": {4, 16, 0}, "n1-standard-2": {2, 7.5, 0},
		"n2-highmem-4": {4, 32, 0}, "custom-4-16384": {4, 16, 1}, "n2-custom-2-4096": {2, 4, 1}} {
		_, c, r, custom, ok := MachineSpec(typ)
		if !ok || c != want[0] || r != want[1] || custom != (want[2] == 1) {
			t.Errorf("%s: %v %v %v %v", typ, c, r, custom, ok)
		}
	}
	for _, typ := range []string{"e2-medium", "e2-micro", "n2-custom-2-20480-ext", "a2-highgpu-1g", "m3-ultramem-32"} {
		if _, _, _, _, ok := MachineSpec(typ); ok {
			t.Errorf("%s: sized a machine gcost can't", typ)
		}
	}
}

// The four sample bills' resource parts, with the real table.
func TestSampleBills(t *testing.T) {
	rt := bqTable(t)
	vm := res(t, rt, "gcloud compute instances create vm1 --zone=us-central1-a --machine-type=n2-standard-8")
	vmRate := 8*rate(t, rt, "gce.n2.core") + 32*rate(t, rt, "gce.n2.ram") + 10*rate(t, rt, "gce.pd-ssd") + rate(t, rt, "gce.ip.in-use")
	if vm.Kind != "estimated" || math.Abs(vm.Resource.Rate-vmRate) > 1e-9 {
		t.Errorf("VM: %s %v %s", vm.Kind, vm.Resource, vm.Reason)
	}
	gke := res(t, rt, "gcloud container clusters create c1 --zone=us-central1-a --num-nodes=3 --machine-type=e2-standard-4")
	node := 4*rate(t, rt, "gce.e2.core") + 16*rate(t, rt, "gce.e2.ram") + 100*rate(t, rt, "gce.pd-balanced")
	if gke.Kind != "estimated" || math.Abs(gke.Resource.Rate-(0.10+3*node)) > 1e-9 {
		t.Errorf("GKE: %s %v %s", gke.Kind, gke.Resource, gke.Reason)
	}
	sql := res(t, rt, "gcloud sql instances create db1 --tier=db-custom-4-16384 --region=us-central1 --availability-type=REGIONAL")
	sqlRate := 4*0.0826 + 16*0.014 + 10*0.000465753
	if sql.Kind != "estimated" || math.Abs(sql.Resource.Rate-sqlRate) > 1e-9 || math.Abs(sql.Expected-sqlRate*24) > 1e-9 {
		t.Fatalf("SQL: %s %v %v %s", sql.Kind, sql.Resource, sql.Expected, sql.Reason)
	}
	if sql.Resource.Names[0] != "sql|p|-|db1" || !strings.Contains(sql.Running, "/month while it runs") {
		t.Errorf("%+v %s", sql.Resource, sql.Running)
	}
	t.Log("\n" + vm.Text() + "\n" + gke.Text() + "\n" + sql.Text())
	// A family with no rates (N4) asks and names what's missing.
	n4 := res(t, rt, "gcloud compute instances create v --zone=us-central1-a --machine-type=n4-standard-8")
	if n4.Kind != "not-estimated" || len(SortedMissing([]*Bill{n4})) != 2 || !strings.Contains(n4.Reason, "the parts it can price") {
		t.Errorf("n4: %s %v %s", n4.Kind, n4.Missing, n4.Reason)
	}
	// GKE's default machine, e2-medium, is shared-core: priced per VM.
	if b := res(t, rt, "gcloud container clusters create c --zone=us-central1-a"); b.Kind != "estimated" ||
		math.Abs(b.Resource.Rate-(0.10+3*(rate(t, rt, "gce.shared.e2-medium")+100*rate(t, rt, "gce.pd-balanced")))) > 1e-9 {
		t.Errorf("default GKE: %s %v %s", b.Kind, b.Resource, b.Reason)
	}
}

func TestVMArithmetic(t *testing.T) {
	rt := withVMRates(t)
	// 2 VMs, n2-standard-8 (8 vCPU, 32 GiB), 50 GiB pd-balanced, one local SSD, an external IP.
	b := res(t, rt, "gcloud compute instances create a b --zone=us-central1-a --machine-type=n2-standard-8 --boot-disk-size=50GB --boot-disk-type=pd-balanced --local-ssd=interface=nvme")
	per := 8*rate(t, rt, "gce.n2.core") + 32*rate(t, rt, "gce.n2.ram") + 50*0.000136986 + 375*0.000109589 + 0.005
	if b.Kind != "estimated" || math.Abs(b.Resource.Rate-2*per) > 1e-9 || len(b.Resource.Names) != 2 {
		t.Fatalf("%s %v %s", b.Kind, b.Resource, b.Reason)
	}
	// No --zone and no configured zone: asks.
	if b := (&Estimator{}).Resource(strings.Fields("gcloud compute instances create a --machine-type=n2-standard-8"), rt, Where{}); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "zone") {
		t.Errorf("%s %s", b.Kind, b.Reason)
	}
	// A configured zone counts; a GPU asks; no machine type asks; shared-core asks.
	if b := (&Estimator{}).Resource(strings.Fields("gcloud compute instances create a --machine-type=n2-standard-2"), rt, Where{Zone: "us-central1-b"}); b.Kind != "estimated" {
		t.Errorf("configured zone: %s %s", b.Kind, b.Reason)
	}
	for _, l := range []string{"--machine-type=n2-standard-8 --accelerator=type=nvidia-l4,count=1", "", "--machine-type=n4-standard-2", "--machine-type=n2-standard-8 --create-disk=size=100GB"} {
		if b := res(t, rt, "gcloud compute instances create a --zone=us-central1-a "+l); b.Kind != "not-estimated" {
			t.Errorf("%q: %s", l, b.Kind)
		}
	}
	// A region gcost has no rates for asks.
	if b := res(t, rt, "gcloud compute instances create a --zone=europe-west4-a --machine-type=n2-standard-2"); b.Kind != "not-estimated" {
		t.Errorf("europe: %s", b.Kind)
	}
	// Custom types use the custom rates.
	b = res(t, rt, "gcloud compute instances create a --zone=us-central1-a --machine-type=n2-custom-2-4096 --boot-disk-type=pd-standard --no-address")
	if want := 2*0.02 + 4*0.002 + 10*0.000054795; math.Abs(b.Resource.Rate-want) > 1e-9 {
		t.Errorf("custom: %v want %v", b.Resource.Rate, want)
	}
	// The horizon: GCOST_RUNNING_HORIZON.
	e := &Estimator{Ov: Overrides{Horizon: 72 * time.Hour}}
	b = e.Resource(strings.Fields("gcloud compute instances create a --zone=us-central1-a --machine-type=n2-custom-2-4096 --boot-disk-type=pd-standard --no-address"), rt, Where{})
	if math.Abs(b.Expected-72*b.Resource.Rate) > 1e-9 {
		t.Errorf("horizon: %v", b.Expected)
	}
}

// GKE: --num-nodes is per zone (regional = 3 zones), autoscaling's max is the worst case, plus the fee.
func TestGKEMultipliers(t *testing.T) {
	rt := withVMRates(t)
	node := 4*rate(t, rt, "gce.e2.core") + 16*rate(t, rt, "gce.e2.ram") + 100*0.000136986
	b := res(t, rt, "gcloud container clusters create c --zone=us-central1-a --num-nodes=3 --machine-type=e2-standard-4")
	if math.Abs(b.Resource.Rate-(0.10+3*node)) > 1e-9 {
		t.Errorf("zonal: %v", b.Resource.Rate)
	}
	b = res(t, rt, "gcloud container clusters create c --region=us-central1 --num-nodes=2 --machine-type=e2-standard-4 --enable-autoscaling --max-nodes=5")
	if math.Abs(b.Resource.Rate-(0.10+6*node)) > 1e-9 || math.Abs(b.Resource.WorstRate-(0.10+15*node)) > 1e-9 || b.Worst < b.Resource.WorstRate*24-1e-9 {
		t.Errorf("regional: %v %v %v", b.Resource.Rate, b.Resource.WorstRate, b.Worst)
	}
	if b := res(t, rt, "gcloud container clusters create-auto c --region=us-central1"); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "Autopilot") {
		t.Errorf("autopilot: %s %s", b.Kind, b.Reason)
	}
}

func TestDeleteEnds(t *testing.T) {
	b := (&Estimator{}).Resource(strings.Fields("gcloud compute instances delete a b --zone=us-central1-a"), bqTable(t), Where{Project: "p"})
	if b.Kind != "estimated" || b.Expected != 0 || len(b.Resource.Ends) != 2 || b.Resource.Ends[0] != "instance|p|us-central1-a|a" {
		t.Fatalf("%s %v %+v", b.Kind, b.Expected, b.Resource)
	}
}

// Command lines as people type them: flags gcost doesn't model ask, in either form; GPUs on GKE
// nodes, licensed images and sizes that don't parse ask too.
func TestResourcesFailClosed(t *testing.T) {
	rt := bqTable(t)
	for _, l := range []string{
		"gcloud container node-pools create gpu --cluster c --zone us-central1-a --accelerator type=nvidia-l4,count=1",
		"gcloud compute instances create v --zone=us-central1-a --machine-type=n2-standard-2 --reservation-affinity=any",
		"gcloud compute instances create v --zone=us-central1-a --machine-type=n2-standard-2 --image-family=windows-2022 --image-project=windows-cloud",
		"gcloud compute instances create v --zone=us-central1-a --machine-type=n2-standard-2 --boot-disk-size=lots",
		"gcloud container clusters create c --zone=us-central1-a --num-nodes=three",
		"gcloud container clusters create c --zone=us-central1-a --image-type=WINDOWS_LTSC_CONTAINERD",
		"gcloud sql instances create db --region=us-central1 --tier=db-custom-2-7680 --replica-type=READ",
	} {
		if b := res(t, rt, l); b.Kind != "not-estimated" {
			t.Errorf("%s: %s %v", l, b.Kind, b.Expected)
		}
	}
	// versions isn't a read: starting or creating a version is billed.
	for l, want := range map[string]string{"gcloud app versions start v1": "ask", "gcloud ai-platform versions create v --model m": "ask", "gcloud app versions list": "free"} {
		if k := ResourceKind(strings.Fields(l)); k != want {
			t.Errorf("%s: %s", l, k)
		}
	}
}

// GKE's location: --location or the configured zone or region decides zonal (one zone of nodes)
// or regional (three).
func TestGKELocation(t *testing.T) {
	rt := bqTable(t)
	node := 4*rate(t, rt, "gce.e2.core") + 16*rate(t, rt, "gce.e2.ram") + 100*rate(t, rt, "gce.pd-balanced")
	for _, c := range []struct {
		line  string
		w     Where
		nodes float64
	}{
		{"gcloud container clusters create c --location=us-central1 --machine-type=e2-standard-4", Where{Zone: "us-central1-a"}, 9},
		{"gcloud container clusters create c --machine-type=e2-standard-4", Where{Region: "us-central1"}, 9},
		{"gcloud container clusters create c --location=us-central1-a --machine-type=e2-standard-4", Where{}, 3},
		{"gcloud container clusters create c --machine-type=e2-standard-4", Where{Zone: "us-central1-b"}, 3},
	} {
		b := (&Estimator{}).Resource(strings.Fields(c.line), rt, c.w)
		if b.Kind != "estimated" || math.Abs(b.Resource.Rate-(0.10+c.nodes*node)) > 1e-9 {
			t.Errorf("%s %+v: %s %v %s", c.line, c.w, b.Kind, b.Resource, b.Reason)
		}
	}
	if b := (&Estimator{}).Resource(strings.Fields("gcloud container clusters create c"), rt, Where{}); b.Kind != "not-estimated" {
		t.Errorf("no location: %s", b.Kind)
	}
}

// A delete's keys are the create's: Cloud SQL by project and name; node pools by cluster; a
// cluster's delete ends its pools.
func TestDeleteKeysMatchCreates(t *testing.T) {
	rt := bqTable(t)
	w := Where{Project: "p", Zone: "us-central1-a"}
	e := &Estimator{}
	create := func(l string) []string { return e.Resource(strings.Fields(l), rt, w).Resource.Names }
	ends := func(l string) []string { return e.Resource(strings.Fields(l), rt, w).Resource.Ends }
	if c, d := create("gcloud sql instances create db --region=us-central1 --tier=db-custom-1-3840"), ends("gcloud sql instances delete db"); c[0] != d[0] {
		t.Errorf("sql: %v %v", c, d)
	}
	if c, d := create("gcloud container node-pools create np --cluster=c1 --location=us-central1 --machine-type=e2-standard-4"),
		ends("gcloud container node-pools delete np --cluster=c1 --location=us-central1"); c[0] != d[0] {
		t.Errorf("node pool: %v %v", c, d)
	}
	pool := create("gcloud container node-pools create np --cluster=c1 --machine-type=e2-standard-4")
	d := ends("gcloud container clusters delete c1")
	if len(d) != 2 || !strings.HasPrefix(pool[0], strings.TrimSuffix(d[0], "*")) {
		t.Errorf("cluster delete: %v ends %v", pool, d)
	}
}

// `gcloud run` and `gcloud deploy` are groups, not verbs: their reads are free, and their creates,
// deploys and updates still ask.
func TestRunAndDeployGroups(t *testing.T) {
	for l, want := range map[string]string{
		"gcloud run services list":                                  "free",
		"gcloud run services list --project=p --region=us-central1": "free",
		"gcloud run services describe web --region us-central1":     "free",
		"gcloud run revisions list --service web":                   "free",
		"gcloud run jobs executions list --job j":                   "free",
		"gcloud run services logs read web":                         "free",
		"gcloud run domain-mappings list":                           "free",
		"gcloud deploy releases list --delivery-pipeline=x":         "free",
		"gcloud builds list":                                        "free",
		"gcloud run services delete web":                            "free",
		"gcloud run deploy web --image=x":                           "ask",
		"gcloud run services update web --memory=1Gi":               "ask",
		"gcloud run services replace service.yaml":                  "ask",
		"gcloud run services update-traffic web --to-latest":        "ask",
		"gcloud run jobs create j --image=x":                        "ask",
		"gcloud run jobs execute j":                                 "ask",
		"gcloud run jobs deploy j --image=x":                        "ask",
		"gcloud run worker-pools deploy w --image=x":                "ask",
		"gcloud run compose up":                                     "ask",
		"gcloud builds submit .":                                    "priced",
		"gcloud deploy releases create r --delivery-pipeline=x":     "ask",
		"gcloud deploy apply --file=pipeline.yaml":                  "ask",
	} {
		if k := ResourceKind(strings.Fields(l)); k != want {
			t.Errorf("%s: %s, want %s", l, k, want)
		}
	}
}
