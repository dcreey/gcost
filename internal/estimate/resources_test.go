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
		"gcloud compute instance-templates create t --machine-type=n1-standard-4": "priced",
		"gcloud sql instances create db --tier=db-custom-1-3840":                  "priced", "gcloud container clusters create-auto c": "priced",
		"gcloud redis instances create r --size=5 --region=us-central1":              "priced",
		"gcloud spanner instances create sp --config=regional-us-central1 --nodes=1": "priced",
		"gcloud compute instances delete vm":                                         "ends", "gcloud sql instances delete db": "ends",
		"gcloud redis instances delete r": "ends", "gcloud spanner instances delete sp": "ends",
		"gcloud compute instances start vm": "ask", "gcloud run deploy svc --image x": "ask",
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
	sqlRate := 4*rate(t, rt, "sql.enterprise.core.ha") + 16*rate(t, rt, "sql.enterprise.ram.ha") + 10*rate(t, rt, "sql.ssd.ha")
	if sql.Kind != "estimated" || math.Abs(sql.Resource.Rate-sqlRate) > 1e-9 || math.Abs(sql.Expected-sqlRate*24) > 1e-9 {
		t.Fatalf("SQL: %s %v %v %s", sql.Kind, sql.Resource, sql.Expected, sql.Reason)
	}
	if sql.Resource.Names[0] != "sql|p|-|db1" || !strings.Contains(sql.Running, "/month while it runs") {
		t.Errorf("%+v %s", sql.Resource, sql.Running)
	}
	t.Log("\n" + vm.Text() + "\n" + gke.Text() + "\n" + sql.Text())
	// A VM in a region with no rates asks and names what's missing.
	unpriced := res(t, rt, "gcloud compute instances create v --zone=mars-west1-a --machine-type=n4-standard-8")
	if unpriced.Kind != "not-estimated" || len(SortedMissing([]*Bill{unpriced})) < 2 || !strings.Contains(unpriced.Reason, "the parts it can price") {
		t.Errorf("unpriced region n4: %s %v %s", unpriced.Kind, unpriced.Missing, unpriced.Reason)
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
	per := 8*rate(t, rt, "gce.n2.core") + 32*rate(t, rt, "gce.n2.ram") + 50*rate(t, rt, "gce.pd-balanced") + 375*rate(t, rt, "gce.local-ssd") + rate(t, rt, "gce.ip.in-use")
	if b.Kind != "estimated" || math.Abs(b.Resource.Rate-2*per) > 1e-9 || len(b.Resource.Names) != 2 {
		t.Fatalf("%s %v %s", b.Kind, b.Resource, b.Reason)
	}
	// No --zone and no configured zone: asks.
	if b := (&Estimator{}).Resource(strings.Fields("gcloud compute instances create a --machine-type=n2-standard-8"), rt, Where{}); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "zone") {
		t.Errorf("%s %s", b.Kind, b.Reason)
	}
	// A configured zone counts; an unpriced GPU, missing machine type, unpriced family, or extra disk asks.
	if b := (&Estimator{}).Resource(strings.Fields("gcloud compute instances create a --machine-type=n2-standard-2"), rt, Where{Zone: "us-central1-b"}); b.Kind != "estimated" {
		t.Errorf("configured zone: %s %s", b.Kind, b.Reason)
	}
	for _, l := range []string{"--machine-type=n2-standard-8 --accelerator=type=nvidia-b200,count=1", "", "--machine-type=m3-ultramem-32", "--machine-type=n2-standard-8 --create-disk=size=100GB"} {
		if b := res(t, rt, "gcloud compute instances create a --zone=us-central1-a "+l); b.Kind != "not-estimated" {
			t.Errorf("%q: %s", l, b.Kind)
		}
	}
	// A verified European region (europe-west4) is priced at its own region-specific rate.
	eu := res(t, rt, "gcloud compute instances create a --zone=europe-west4-a --machine-type=n2-standard-2 --no-address")
	euCore, _ := rt.Get("gce.n2.core", "europe-west4")
	euRAM, _ := rt.Get("gce.n2.ram", "europe-west4")
	euDisk, _ := rt.Get("gce.pd-ssd", "europe-west4")
	if eu.Kind != "estimated" || math.Abs(eu.Resource.Rate-(2*euCore.Price+8*euRAM.Price+10*euDisk.Price)) > 1e-9 {
		t.Errorf("europe-west4: %s %+v %s", eu.Kind, eu.Resource, eu.Reason)
	}
	// A region gcost has no rates for still asks (never guesses $0 or us-central1).
	if b := res(t, rt, "gcloud compute instances create a --zone=mars-west1-a --machine-type=n2-standard-2"); b.Kind != "not-estimated" || !strings.Contains(b.Reason, "mars-west1") {
		t.Errorf("unpriced region: %s %s", b.Kind, b.Reason)
	}
	// Custom types use the custom rates.
	b = res(t, rt, "gcloud compute instances create a --zone=us-central1-a --machine-type=n2-custom-2-4096 --boot-disk-type=pd-standard --no-address")
	if want := 2*rate(t, rt, "gce.n2.custom-core") + 4*rate(t, rt, "gce.n2.custom-ram") + 10*rate(t, rt, "gce.pd-standard"); math.Abs(b.Resource.Rate-want) > 1e-9 {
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
	node := 4*rate(t, rt, "gce.e2.core") + 16*rate(t, rt, "gce.e2.ram") + 100*rate(t, rt, "gce.pd-balanced")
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
		"gcloud container node-pools create gpu --cluster c --zone us-central1-a --accelerator type=nvidia-b200,count=1",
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

// Multi-region rate resolution across US, Europe, and Asia via --zone, --region, and --location,
// and fail-closed asking when a region isn't in data/rates.json.
func TestMultiRegionResources(t *testing.T) {
	rt := bqTable(t)
	// Same VM in us-central1 vs europe-west2 vs asia-northeast1 must use distinct regional rates.
	us := res(t, rt, "gcloud compute instances create v --zone=us-central1-a --machine-type=e2-standard-4 --no-address")
	uk := res(t, rt, "gcloud compute instances create v --zone=europe-west2-b --machine-type=e2-standard-4 --no-address")
	jp := res(t, rt, "gcloud compute instances create v --zone=asia-northeast1-a --machine-type=e2-standard-4 --no-address")
	for name, b := range map[string]*Bill{"us": us, "uk": uk, "jp": jp} {
		if b.Kind != "estimated" {
			t.Fatalf("%s: %s %s", name, b.Kind, b.Reason)
		}
	}
	if uk.Resource.Rate <= us.Resource.Rate || jp.Resource.Rate <= us.Resource.Rate {
		t.Errorf("expected regional differentiation: us=%v uk=%v jp=%v", us.Resource.Rate, uk.Resource.Rate, jp.Resource.Rate)
	}
	// Cloud SQL in europe-west1 and asia-southeast1.
	sqlEU := res(t, rt, "gcloud sql instances create db --region=europe-west1 --tier=db-custom-2-7680")
	sqlSG := res(t, rt, "gcloud sql instances create db --region=asia-southeast1 --tier=db-custom-2-7680")
	if sqlEU.Kind != "estimated" || sqlSG.Kind != "estimated" || sqlSG.Resource.Rate <= sqlEU.Resource.Rate {
		t.Errorf("sql multi-region: eu=%s/%v sg=%s/%v", sqlEU.Kind, sqlEU.Resource, sqlSG.Kind, sqlSG.Resource)
	}
	// Disk in asia-northeast1 via --zone.
	diskJP := res(t, rt, "gcloud compute disks create d --zone=asia-northeast1-a --size=100GB --type=pd-balanced")
	rJP, _ := rt.Get("gce.pd-balanced", "asia-northeast1")
	if diskJP.Kind != "estimated" || math.Abs(diskJP.Resource.Rate-100*rJP.Price) > 1e-9 {
		t.Errorf("disk jp: %s %v", diskJP.Kind, diskJP.Resource)
	}
	// Unpriced region fails closed for every service.
	for _, cmd := range []string{
		"gcloud compute disks create d --zone=mars-west1-a --size=100GB",
		"gcloud sql instances create db --region=mars-west1 --tier=db-custom-2-7680",
		"gcloud redis instances create r --region=mars-west1 --size=5",
		"gcloud spanner instances create sp --config=regional-mars-west1 --nodes=1",
	} {
		if b := res(t, rt, cmd); b.Kind != "not-estimated" {
			t.Errorf("unpriced region %q: got %s", cmd, b.Kind)
		}
	}
}

// Compute Engine & GKE GPU accelerators (--accelerator=type=...,count=...) and instance templates.
func TestGPUAccelerators(t *testing.T) {
	rt := bqTable(t)
	// 1 VM with 2 × NVIDIA T4 in us-central1 ($0.35/hr each).
	b := res(t, rt, "gcloud compute instances create gpu-vm --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,count=2 --no-address")
	baseVM := 4*rate(t, rt, "gce.n1.core") + 15*rate(t, rt, "gce.n1.ram") + 10*rate(t, rt, "gce.pd-ssd")
	want := baseVM + 2*0.35
	if b.Kind != "estimated" || math.Abs(b.Resource.Rate-want) > 1e-9 {
		t.Fatalf("T4 VM: kind=%s rate=%v want=%v reason=%s", b.Kind, b.Resource, want, b.Reason)
	}
	// Default count=1, full acceleratorType URL, and regional price in asia-northeast1 ($0.37/hr).
	bJP := res(t, rt, "gcloud compute instances create gpu-jp --zone=asia-northeast1-a --machine-type=n1-standard-4 --accelerator=type=zones/asia-northeast1-a/acceleratorTypes/nvidia-tesla-t4 --no-address")
	jpCore, _ := rt.Get("gce.n1.core", "asia-northeast1")
	jpRAM, _ := rt.Get("gce.n1.ram", "asia-northeast1")
	jpDisk, _ := rt.Get("gce.pd-ssd", "asia-northeast1")
	wantJP := 4*jpCore.Price + 15*jpRAM.Price + 10*jpDisk.Price + 0.37
	if bJP.Kind != "estimated" || math.Abs(bJP.Resource.Rate-wantJP) > 1e-9 {
		t.Fatalf("T4 JP: kind=%s rate=%v want=%v reason=%s", bJP.Kind, bJP.Resource, wantJP, bJP.Reason)
	}
	// V100 in us-central1 ($2.48/hr), multiplied by 2 VMs.
	bV100 := res(t, rt, "gcloud compute instances create g1 g2 --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-v100,count=1 --no-address")
	if bV100.Kind != "estimated" || math.Abs(bV100.Resource.Rate-2*(baseVM+2.48)) > 1e-9 {
		t.Fatalf("V100 2 VMs: kind=%s rate=%v reason=%s", bV100.Kind, bV100.Resource, bV100.Reason)
	}
	// GKE GPU node pool with autoscaling: GPU count scales with both expected and max nodes.
	np := res(t, rt, "gcloud container node-pools create gpus --cluster=c1 --region=us-central1 --num-nodes=1 --enable-autoscaling --max-nodes=3 --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,count=2")
	nodeNoGPU := 4*rate(t, rt, "gce.n1.core") + 15*rate(t, rt, "gce.n1.ram") + 100*rate(t, rt, "gce.pd-balanced")
	if np.Kind != "estimated" || math.Abs(np.Resource.Rate-3*(nodeNoGPU+2*0.35)) > 1e-9 || math.Abs(np.Resource.WorstRate-9*(nodeNoGPU+2*0.35)) > 1e-9 {
		t.Fatalf("GKE GPU pool: kind=%s res=%+v reason=%s", np.Kind, np.Resource, np.Reason)
	}
	// Instance template: free to create (Expected=0, Resource=nil), shows per-VM rate including GPU.
	tmpl := res(t, rt, "gcloud compute instance-templates create gpu-tmpl --region=us-central1 --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,count=1 --no-address")
	if tmpl.Kind != "estimated" || tmpl.Expected != 0 || tmpl.Resource != nil || !strings.Contains(tmpl.Running, Money(baseVM+0.35)+"/hour") {
		t.Fatalf("instance template: kind=%s exp=%v res=%+v running=%q", tmpl.Kind, tmpl.Expected, tmpl.Resource, tmpl.Running)
	}
	// Fail-closed: unpriced GPU model (B200), V100 in a region without V100 (europe-west2), bad flag.
	for _, cmd := range []string{
		"gcloud compute instances create a --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=type=nvidia-b200,count=1",
		"gcloud compute instances create a --zone=europe-west2-a --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-v100,count=1",
		"gcloud compute instances create a --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=count=2",
		"gcloud compute instances create a --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,count=1.5",
		"gcloud compute instances create a --zone=us-central1-a --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,mystery=1",
	} {
		if bf := res(t, rt, cmd); bf.Kind != "not-estimated" {
			t.Errorf("GPU fail-closed %q: got %s", cmd, bf.Kind)
		}
	}
}

// Memorystore for Redis: basic & standard tiers, M1..M5 capacity tiers, multi-region, and delete key match.
func TestRedisInstances(t *testing.T) {
	rt := bqTable(t)
	cases := []struct {
		cmd  string
		want float64 // $/hour
	}{
		{"gcloud redis instances create r1 --region=us-central1", 1 * 0.049},                                // default: basic 1 GiB (M1)
		{"gcloud redis instances create r2 --region=us-central1 --size=4 --tier=basic", 4 * 0.049},          // M1 (1-4 GiB)
		{"gcloud redis instances create r3 --region=us-central1 --size=8 --tier=standard", 8 * 0.054},       // M2 (5-10 GiB)
		{"gcloud redis instances create r4 --region=us-central1 --size=20 --tier=standard", 20 * 0.046},     // M3 (11-35 GiB)
		{"gcloud redis instances create r5 --region=us-central1 --size=50 --tier=basic", 50 * 0.019},        // M4 (36-100 GiB)
		{"gcloud redis instances create r6 --region=us-central1 --size=150 --tier=standard", 150 * 0.030},   // M5 (>100 GiB)
		{"gcloud redis instances create r7 --region=europe-west1 --size=2 --tier=basic", 2 * 0.051},         // Europe rate
		{"gcloud redis instances create r8 --region=asia-northeast1 --size=20 --tier=standard", 20 * 0.063}, // Tokyo rate
	}
	for _, tc := range cases {
		b := res(t, rt, tc.cmd)
		if b.Kind != "estimated" || math.Abs(b.Resource.Rate-tc.want) > 1e-9 {
			t.Errorf("%s: kind=%s rate=%v want=%v reason=%s", tc.cmd, b.Kind, b.Resource, tc.want, b.Reason)
		}
	}
	// Configured redis/region works and delete key matches create key.
	e := &Estimator{}
	w := Where{Project: "p", RedisRegion: "europe-west1"}
	cr := e.Resource(strings.Fields("gcloud redis instances create cache1 --size=5 --tier=standard"), rt, w)
	dl := e.Resource(strings.Fields("gcloud redis instances delete cache1"), rt, w)
	if cr.Kind != "estimated" || dl.Kind != "estimated" || cr.Resource.Names[0] != "redis|p|europe-west1|cache1" || cr.Resource.Names[0] != dl.Resource.Ends[0] {
		t.Fatalf("redis keys: create=%+v delete=%+v", cr.Resource, dl.Resource)
	}
	// Fail-closed: no region, read replicas, bad tier, bad size.
	for _, cmd := range []string{
		"gcloud redis instances create r --size=5",
		"gcloud redis instances create r --region=us-central1 --size=10 --tier=standard --replica-count=2",
		"gcloud redis instances create r --region=us-central1 --size=10 --tier=standard --read-replicas-mode=read-replicas-enabled",
		"gcloud redis instances create r --region=us-central1 --size=5 --tier=enterprise",
		"gcloud redis instances create r --region=us-central1 --size=500",
	} {
		if bf := (&Estimator{}).Resource(strings.Fields(cmd), rt, Where{Project: "p"}); bf.Kind != "not-estimated" {
			t.Errorf("redis fail-closed %q: got %s", cmd, bf.Kind)
		}
	}
}

// Cloud Spanner: regional & multi-region configs, --nodes, --processing-units, editions, autoscaling,
// free trial, and delete key matching.
func TestSpannerInstances(t *testing.T) {
	rt := bqTable(t)
	cases := []struct {
		cmd       string
		want      float64 // expected $/hour
		wantWorst float64 // worst $/hour
	}{
		{"gcloud spanner instances create s1 --config=regional-us-central1 --nodes=2", 2 * 0.90, 2 * 0.90},
		{"gcloud spanner instances create s2 --config=projects/p/instanceConfigs/regional-us-central1 --processing-units=500 --edition=ENTERPRISE", 0.5 * 1.23, 0.5 * 1.23},
		{"gcloud spanner instances create s3 --config=regional-asia-northeast1 --processing-units=100 --edition=STANDARD", 0.1 * 1.17, 0.1 * 1.17},
		{"gcloud spanner instances create s4 --config=regional-europe-west2 --nodes=1 --edition=ENTERPRISE_PLUS", 2.052, 2.052},
		{"gcloud spanner instances create s5 --config=nam3 --nodes=1", 2.964, 2.964},
		{"gcloud spanner instances create s6 --config=eur3 --processing-units=2000", 2 * 3.1065, 2 * 3.1065},
		{"gcloud spanner instances create s7 --config=asia1 --nodes=1", 3.705, 3.705},
		{"gcloud spanner instances create s8 --config=regional-us-central1 --autoscaling-min-nodes=1 --autoscaling-max-nodes=4", 0.90, 4 * 0.90},
		{"gcloud spanner instances create s9 --config=regional-us-central1 --autoscaling-min-processing-units=200 --autoscaling-max-processing-units=1000 --edition=ENTERPRISE", 0.2 * 1.23, 1.0 * 1.23},
	}
	for _, tc := range cases {
		b := res(t, rt, tc.cmd)
		if b.Kind != "estimated" || math.Abs(b.Resource.Rate-tc.want) > 1e-6 || math.Abs(b.Resource.WorstRate-tc.wantWorst) > 1e-6 {
			t.Errorf("%s: kind=%s res=%+v want=(%v,%v) reason=%s", tc.cmd, b.Kind, b.Resource, tc.want, tc.wantWorst, b.Reason)
		}
	}
	// Free trial instance: $0, not recorded as running; warns if free-to-provisioned.
	ft := res(t, rt, "gcloud spanner instances create free-sp --config=regional-us-central1 --instance-type=free-instance --expire-behavior=free-to-provisioned")
	if ft.Kind != "estimated" || ft.Expected != 0 || ft.Resource != nil || !has(ft.Warnings, "free-to-provisioned") {
		t.Fatalf("free trial spanner: kind=%s exp=%v res=%+v warnings=%v", ft.Kind, ft.Expected, ft.Resource, ft.Warnings)
	}
	// Delete key matches create key (project-unique, no region required on delete).
	cr := res(t, rt, "gcloud spanner instances create prod-db --config=regional-europe-west1 --nodes=1")
	dl := res(t, rt, "gcloud spanner instances delete prod-db")
	if cr.Resource.Names[0] != "spanner|p|-|prod-db" || cr.Resource.Names[0] != dl.Resource.Ends[0] {
		t.Fatalf("spanner keys: create=%+v delete=%+v", cr.Resource, dl.Resource)
	}
	// Fail-closed: missing config, missing capacity, both nodes & PUs, unpriced config, unknown edition.
	for _, cmd := range []string{
		"gcloud spanner instances create s --nodes=1",
		"gcloud spanner instances create s --config=regional-us-central1",
		"gcloud spanner instances create s --config=regional-us-central1 --nodes=1 --processing-units=1000",
		"gcloud spanner instances create s --config=regional-mars-west1 --nodes=1",
		"gcloud spanner instances create s --config=nam99 --nodes=1",
		"gcloud spanner instances create s --config=regional-us-central1 --nodes=1 --edition=ULTRA",
	} {
		if bf := res(t, rt, cmd); bf.Kind != "not-estimated" {
			t.Errorf("spanner fail-closed %q: got %s", cmd, bf.Kind)
		}
	}
}

// GPUs: --accelerator attaches T4, P4, P100 and V100 to N1 machine types only; L4, A100 and H100
// come built into G2, A2 and A3, which gcost doesn't price. Anything else asks, never a price.
func TestGPUPairings(t *testing.T) {
	rt := bqTable(t)
	z := " --zone=us-central1-a --no-address"
	if b := res(t, rt, "gcloud compute instances create g1 --machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-t4,count=1"+z); b.Kind != "estimated" {
		t.Fatalf("T4 on N1: %s %s", b.Kind, b.Reason)
	}
	for line, why := range map[string]string{
		"--machine-type=n1-standard-4 --accelerator=type=nvidia-l4,count=1":         "built into G2",
		"--machine-type=n1-standard-8 --accelerator=type=nvidia-tesla-a100,count=1": "built into A2",
		"--machine-type=n1-standard-8 --accelerator=type=nvidia-h100-80gb,count=8":  "built into A3",
		"--machine-type=n2-standard-4 --accelerator=type=nvidia-tesla-t4,count=1":   "only to N1",
		"--machine-type=e2-standard-4 --accelerator=type=nvidia-tesla-v100,count=1": "only to N1",
		"--machine-type=g2-standard-4":                                              "can't size machine type g2-standard-4",
		"--machine-type=a2-highgpu-1g":                                              "can't size machine type a2-highgpu-1g",
		"--machine-type=a3-highgpu-8g":                                              "can't size machine type a3-highgpu-8g",
		"--machine-type=n1-standard-4 --accelerator=type=nvidia-tesla-k80,count=1":  "gce.gpu.nvidia-tesla-k80",
	} {
		b := res(t, rt, "gcloud compute instances create g1 "+line+z)
		if b.Kind != "not-estimated" || !strings.Contains(b.Reason, why) {
			t.Errorf("%s: %s %q", line, b.Kind, b.Reason)
		}
	}
}

func TestInvalidMachineAndDiskShapesFailClosed(t *testing.T) {
	for _, typ := range []string{"t2d-highmem-4", "t2d-highcpu-4", "e2-standard-0", "e2-custom-0-4096", "e2-custom-4-0"} {
		if _, _, _, _, ok := MachineSpec(typ); ok {
			t.Errorf("MachineSpec(%q): expected ok=false", typ)
		}
	}
	rt := bqTable(t)
	for _, cmd := range []string{
		"gcloud compute instances create v --zone=us-central1-a --machine-type=t2d-highmem-4",
		"gcloud compute instances create v --zone=us-central1-a --custom-cpu=4 --custom-memory=0GB",
		"gcloud compute disks create d --zone=us-central1-a --size=0GB",
	} {
		if b := res(t, rt, cmd); b.Kind != "not-estimated" {
			t.Errorf("%q: got %s (expected=%v), want not-estimated", cmd, b.Kind, b.Expected)
		}
	}
}
