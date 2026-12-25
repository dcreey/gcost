//go:build e2e

// End-to-end tests: real gcloud, a real (owner-created) test bucket, real money (well under
// $0.01 a run; see docs/testing.md). Each test is one thing a person does with gcost, and checks
// gcost's predicted operation counts against what Cloud Storage itself counted
// (Cloud Monitoring's storage.googleapis.com/api/request_count, by method).
//
// They never run with `go test ./...`: they need the e2e build tag and these variables:
//
//	GCOST_E2E_BUCKET        an existing, empty-ish Standard bucket in us-central1 used only for this
//	GCOST_E2E_PROJECT       its project id
//	GCOST_E2E_NOPERM_SA     (optional) a service account with no storage or monitoring roles
//	GCOST_E2E_READONLY_SA   (optional) a service account with only roles/storage.legacyBucketReader
//
//	go test -tags e2e -v -timeout 30m ./e2e
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var bin string

func TestMain(m *testing.M) {
	if os.Getenv("GCOST_E2E_BUCKET") == "" || os.Getenv("GCOST_E2E_PROJECT") == "" {
		fmt.Println("e2e: GCOST_E2E_BUCKET and GCOST_E2E_PROJECT not set; skipping (these tests cost money)")
		os.Exit(0)
	}
	dir, _ := os.MkdirTemp("", "gcost-e2e")
	bin = filepath.Join(dir, "gcost")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		fmt.Println("build:", err, string(out))
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type bill struct {
	Kind               string  `json:"kind"`
	Confidence         string  `json:"confidence"`
	Expected           float64 `json:"expected"`
	Max                float64 `json:"max"`
	MissingPermissions []struct {
		Permission string `json:"permission"`
	} `json:"missingPermissions"`
	Lines []struct {
		What   string  `json:"what"`
		Count  float64 `json:"count"`
		Lookup bool    `json:"lookup"`
	} `json:"lines"`
}

func gcost(t *testing.T, env []string, args ...string) (bill, string) {
	t.Helper()
	argv := args
	if args[0] == "estimate" {
		argv = append([]string{"estimate", "--no-hold"}, args[1:]...) // a pure estimate: no hold in the ledger
	}
	cmd := exec.Command(bin, argv...)
	cmd.Env = append(append(os.Environ(), "GCOST_CACHE_TTL=0"), env...) // real lookups, every time
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var b bill
	js := out.Bytes()
	if args[0] != "estimate" {
		js = errb.Bytes() // the wrapper prints its bill on stderr
	}
	if i := bytes.IndexByte(js, '{'); i >= 0 {
		_ = json.NewDecoder(bytes.NewReader(js[i:])).Decode(&b)
	}
	if err != nil {
		t.Fatalf("gcost %s: %v\n%s\n%s", strings.Join(args, " "), err, out.String(), errb.String())
	}
	return b, out.String() + errb.String()
}

func predicted(b bill, prefix string) float64 {
	n := 0.0
	for _, l := range b.Lines {
		if strings.HasPrefix(l.What, prefix) {
			n += l.Count
		}
	}
	return n
}

// requestCounts sums api/request_count by method for the bucket since start. The metric is
// visible up to 210 seconds late, so it polls until the counts stop changing.
func requestCounts(t *testing.T, start time.Time) map[string]float64 {
	t.Helper()
	tok, err := exec.Command("gcloud", "auth", "print-access-token").Output()
	if err != nil {
		t.Fatal(err)
	}
	var last map[string]float64
	for i := 0; i < 12; i++ {
		time.Sleep(30 * time.Second)
		q := url.Values{
			"filter":             {fmt.Sprintf(`metric.type="storage.googleapis.com/api/request_count" AND resource.labels.bucket_name="%s"`, os.Getenv("GCOST_E2E_BUCKET"))},
			"interval.startTime": {start.UTC().Format(time.RFC3339)},
			"interval.endTime":   {time.Now().UTC().Format(time.RFC3339)},
		}
		req, _ := http.NewRequest("GET", "https://monitoring.googleapis.com/v3/projects/"+os.Getenv("GCOST_E2E_PROJECT")+"/timeSeries?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			TimeSeries []struct {
				Metric struct {
					Labels map[string]string `json:"labels"`
				} `json:"metric"`
				Points []struct {
					Value struct {
						Int64Value string `json:"int64Value"`
					} `json:"value"`
				} `json:"points"`
			} `json:"timeSeries"`
		}
		json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		got := map[string]float64{}
		for _, ts := range r.TimeSeries {
			for _, p := range ts.Points {
				var n float64
				fmt.Sscan(p.Value.Int64Value, &n)
				got[ts.Metric.Labels["method"]] += n
			}
		}
		if last != nil && fmt.Sprint(last) == fmt.Sprint(got) && len(got) > 0 {
			t.Logf("request_count by method: %v", got)
			return got
		}
		last = got
	}
	t.Logf("request_count by method (still changing): %v", last)
	return last
}

func sum(m map[string]float64, words ...string) float64 {
	n := 0.0
	for k, v := range m {
		for _, w := range words {
			if strings.Contains(k, w) {
				n += v
				break
			}
		}
	}
	return n
}

func photos(t *testing.T, n int) string {
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("photo-%03d.jpg", i)), bytes.Repeat([]byte{byte(i)}, 2000), 0o644)
	}
	return dir
}

// Back up a folder of 20 small photos, then check Google counted the writes gcost predicted.
func TestBackUpTwentyPhotosAndCompareWithGooglesCount(t *testing.T) {
	dir := photos(t, 20)
	prefix := fmt.Sprintf("gs://%s/e2e-%d/", os.Getenv("GCOST_E2E_BUCKET"), time.Now().Unix())
	start := time.Now()
	b, out := gcost(t, nil, "--json", "--max-cost", "0.01", "cp", "-r", dir, prefix)
	if b.Kind != "estimated" || b.Confidence == "low" {
		t.Fatalf("estimate: %s", out)
	}
	want := predicted(b, "Uploads")
	got := requestCounts(t, start)
	writes := sum(got, "WriteObject", "InsertObject", "Insert")
	if writes != want {
		t.Errorf("gcost predicted %v writes, Cloud Storage counted %v (%v)", want, writes, got)
	}
	// Listing what was just written: one page.
	b, _ = gcost(t, nil, "estimate", "--json", "ls", prefix)
	if p := predicted(b, "List"); p != 1 {
		t.Errorf("one-level ls predicted %v pages", p)
	}
	// Clean up: rm is free as operations; check gcost says so and run it.
	b, _ = gcost(t, nil, "--json", "--max-cost", "0.01", "rm", "-r", prefix)
	if b.Kind != "estimated" {
		t.Errorf("rm: %+v", b)
	}
}

// Download what was backed up and compare predicted reads with Google's count.
func TestRestorePhotosAndCompareReads(t *testing.T) {
	dir := photos(t, 5)
	prefix := fmt.Sprintf("gs://%s/e2e-dl-%d/", os.Getenv("GCOST_E2E_BUCKET"), time.Now().Unix())
	gcost(t, nil, "--yes", "cp", "-r", dir, prefix)
	start := time.Now()
	b, _ := gcost(t, nil, "--json", "--max-cost", "0.01", "cp", prefix+"*", t.TempDir())
	want := predicted(b, "Downloads")
	got := requestCounts(t, start)
	if reads := sum(got, "ReadObject", "GetObjectMedia"); reads < 5 || reads > want {
		t.Errorf("predicted up to %v reads, counted %v (%v)", want, reads, got)
	}
	gcost(t, nil, "--yes", "rm", "-r", prefix)
}

// Someone with no permissions still gets an estimate, a low confidence and the permissions to ask for.
func TestNoPermissionAccountStillGetsAnEstimate(t *testing.T) {
	sa := os.Getenv("GCOST_E2E_NOPERM_SA")
	if sa == "" {
		t.Skip("GCOST_E2E_NOPERM_SA not set")
	}
	dir := photos(t, 3)
	b, out := gcost(t, []string{"CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT=" + sa}, "estimate", "--json", "cp", "-r", dir, "gs://"+os.Getenv("GCOST_E2E_BUCKET")+"/x/")
	if b.Kind != "estimated" || b.Confidence != "low" || len(b.MissingPermissions) == 0 || b.MissingPermissions[0].Permission != "storage.buckets.get" {
		t.Errorf("%s", out)
	}
}

// Someone who can read bucket settings but not Monitoring gets the class right and a note about counts.
func TestReadOnlyAccount(t *testing.T) {
	sa := os.Getenv("GCOST_E2E_READONLY_SA")
	if sa == "" {
		t.Skip("GCOST_E2E_READONLY_SA not set")
	}
	b, out := gcost(t, []string{"CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT=" + sa}, "estimate", "--json", "du", "gs://"+os.Getenv("GCOST_E2E_BUCKET"))
	found := false
	for _, p := range b.MissingPermissions {
		found = found || p.Permission == "monitoring.timeSeries.list"
	}
	if b.Kind != "estimated" || !found {
		t.Errorf("%s", out)
	}
}
