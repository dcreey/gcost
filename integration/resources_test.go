package integration

import (
	"strings"
	"testing"
)

// Billed resources, end to end with the fake gcloud. gcost never looks a resource up: the only
// gcloud calls in the log are the person's own.

const sqlCreate = "gcloud sql instances create db1 --tier=db-custom-4-16384 --region=us-central1 --availability-type=REGIONAL"

func TestResourcesThroughWrapper(t *testing.T) {
	e, _ := wrapEnv(t)
	e.vars["GCOST_BUDGET"] = "20/day"
	e.vars["CLOUDSDK_CORE_PROJECT"] = "p"

	// Reads: silent, not held.
	if code, _, errs := e.sh("gcloud compute instances list && gcloud config list && gcloud container clusters get-credentials c --zone z", ""); code != 0 || errs != "" {
		t.Fatalf("%d %q", code, errs)
	}
	// Unknown: runs with a note, not held.
	if code, _, errs := e.sh("gcloud pubsub topics publish t --message hi", ""); code != 0 || !strings.Contains(errs, "doesn't know what `gcloud pubsub topics publish` costs") {
		t.Fatalf("%d %q", code, errs)
	}
	if len(e.entries()) != 0 {
		t.Fatalf("held: %+v", e.entries())
	}
	// Cloud SQL, HA, 4 vCPU / 16 GiB: $0.5591/hour, 24 hours held = $13.42, above GCOST_MAX ($1): asks.
	if code, _, errs := e.sh(sqlCreate, ""); code != 6 || !strings.Contains(errs, "$13.42") {
		t.Fatalf("%d %s", code, errs)
	}
	e.vars["GCOST_MAX"] = "50"
	code, _, errs := e.sh(sqlCreate, "")
	if code != 0 || !strings.Contains(errs, "$0.5591/hour, about $408.11/month") {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 1 || es[0].Running == nil || es[0].Running.Names[0] != "sql|p|-|db1" {
		t.Fatalf("%+v", es)
	}
	// It's running: spend lists it; a second one goes over the day's $20 and asks.
	if _, out, _ := e.gcost("", "spend"); !strings.Contains(out, "sql|p|-|db1") || !strings.Contains(out, "$13.42 a day") {
		t.Fatalf("spend:\n%s", out)
	}
	if code, _, errs := e.sh(strings.Replace(sqlCreate, "db1", "db2", 1), ""); code != 6 || !strings.Contains(errs, "goes over your budget") {
		t.Fatalf("second: %d %s", code, errs)
	}
	// The delete is free, says what it saves, and ends it once it succeeds.
	code, _, errs = e.sh("gcloud sql instances delete db1", "")
	if code != 0 || !strings.Contains(errs, "saves $13.42 a day") {
		t.Fatalf("delete: %d %s", code, errs)
	}
	if _, out, _ := e.gcost("", "spend"); strings.Contains(out, "Running") {
		t.Fatalf("still running after the delete:\n%s", out)
	}
	// A VM of a family with no rates (M3): it asks and says what's missing.
	if code, _, errs := e.sh("gcloud compute instances create vm1 --zone=us-central1-a --machine-type=m3-ultramem-32", ""); code != 6 || !strings.Contains(errs, "m3-ultramem-32") {
		t.Fatalf("VM: %d %s", code, errs)
	}
	// Starting something gcost can't price asks.
	if code, _, _ := e.sh("gcloud compute instances start vm1 --zone=us-central1-a", ""); code != 6 {
		t.Fatalf("start: %d", code)
	}
	// gcost made no lookup at all: every gcloud call in the log was the person's.
	for _, l := range e.log() {
		if strings.Contains(l, "describe") || strings.HasPrefix(l, "auth ") {
			t.Errorf("gcost described something: %q", l)
		}
	}
}

func TestResourcesHookAndMCP(t *testing.T) {
	e := newEnv(t)
	e.vars["GCOST_BUDGET"] = "100/day"
	if d, _ := e.hook(false, "s", "t1", "gcloud compute instances list", nil); d != "" || len(e.entries()) != 0 {
		t.Fatalf("list: %q", d)
	}
	if d, r := e.hook(false, "s", "t2", "gcloud compute instances create vm1 --zone=us-central1-a --machine-type=m3-ultramem-32", nil); d != "ask" || !strings.Contains(r, "m3-ultramem-32") {
		t.Fatalf("VM: %q %s", d, r)
	}
	if d, r := e.hook(false, "s", "t3", sqlCreate, nil); d != "ask" || !strings.Contains(r, "$13.42") {
		t.Fatalf("SQL over GCOST_MAX: %q %s", d, r)
	}
	sc := mcpEstimate(t, e, sqlCreate, "")
	if sc["kind"] != "estimated" || sc["expected"].(float64) < 13.41 || sc["expected"].(float64) > 13.43 {
		t.Fatalf("%v", sc)
	}
	if sc := mcpEstimate(t, e, "gcloud compute instances list", ""); sc["kind"] != "free" {
		t.Fatalf("%v", sc)
	}
	if len(e.log()) != 0 {
		t.Fatalf("gcost ran gcloud: %q", e.log())
	}
}

// At the default GCOST_MAX ($1) a create needs the person: approved once, it runs, is listed as
// running, and its delete ends it, even when the budget is already spent (a delete adds nothing).
func TestResourceApprovedThenDeletedOverBudget(t *testing.T) {
	e, _ := wrapEnv(t)
	e.vars["GCOST_BUDGET"] = "20/day"
	e.vars["CLOUDSDK_CORE_PROJECT"] = "p"
	code, _, errs := e.sh(sqlCreate, "")
	m := requestID.FindStringSubmatch(errs)
	if code != 6 || m == nil {
		t.Fatalf("%d %s", code, errs)
	}
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 {
		t.Fatalf("approve: %d %s", c, out)
	}
	if code, _, errs := e.sh(sqlCreate, ""); code != 0 {
		t.Fatalf("approved run: %d %s", code, errs)
	}
	if _, out, _ := e.gcost("", "spend"); !strings.Contains(out, "sql|p|-|db1") {
		t.Fatalf("not running after an approved create:\n%s", out)
	}
	e.vars["GCOST_BUDGET"] = "5/day" // now over
	if code, _, errs := e.sh("gcloud sql instances delete db1", ""); code != 0 || !strings.Contains(errs, "saves $13.42 a day") {
		t.Fatalf("delete over budget: %d %s", code, errs)
	}
	if _, out, _ := e.gcost("", "spend"); strings.Contains(out, "Running") {
		t.Fatalf("still running:\n%s", out)
	}
}

// Memorystore for Redis and Cloud Spanner creates are priced, tracked as running in spend, and
// ended when deleted through the wrapper.
func TestRedisAndSpannerRunningLifecycle(t *testing.T) {
	e, _ := wrapEnv(t)
	e.vars["GCOST_BUDGET"] = "200/day"
	e.vars["GCOST_MAX"] = "100"
	e.vars["CLOUDSDK_CORE_PROJECT"] = "p"

	if code, _, errs := e.sh("gcloud redis instances create cache1 --region=europe-west1 --size=5 --tier=standard", ""); code != 0 || !strings.Contains(errs, "/hour") {
		t.Fatalf("redis create: %d %s", code, errs)
	}
	if code, _, errs := e.sh("gcloud spanner instances create sp1 --config=regional-us-central1 --processing-units=500", ""); code != 0 || !strings.Contains(errs, "/hour") {
		t.Fatalf("spanner create: %d %s", code, errs)
	}
	if _, out, _ := e.gcost("", "spend"); !strings.Contains(out, "redis|p|europe-west1|cache1") || !strings.Contains(out, "spanner|p|-|sp1") {
		t.Fatalf("spend missing running redis/spanner:\n%s", out)
	}
	if code, _, errs := e.sh("gcloud redis instances delete cache1 --region=europe-west1", ""); code != 0 || !strings.Contains(errs, "saves ") {
		t.Fatalf("redis delete: %d %s", code, errs)
	}
	if code, _, errs := e.sh("gcloud spanner instances delete sp1", ""); code != 0 || !strings.Contains(errs, "saves ") {
		t.Fatalf("spanner delete: %d %s", code, errs)
	}
	if _, out, _ := e.gcost("", "spend"); strings.Contains(out, "\nRunning") || strings.Contains(out, "redis|p|europe-west1|cache1") || strings.Contains(out, "spanner|p|-|sp1") {
		t.Fatalf("still running after deletes:\n%s", out)
	}
}
