//go:build emulator

// Package emulator runs the real gcloud against fake-gcs-server, through gcost's own entry points,
// and checks gcost's predicted operations against the requests gcloud actually sends.
//
//	GCOST_EMULATOR_URL=http://localhost:4443 go test -tags emulator -count=1 -v ./emulator
//
// gcloud talks to a counting reverse proxy in this test (api_endpoint_overrides/storage), which
// forwards to the emulator and records each request's method, path and status. It runs without
// credentials (auth/disable_credentials) from a temporary CLOUDSDK_CONFIG. Every other request
// gcloud or gcost might make goes to a tripwire proxy (HTTPS_PROXY/HTTP_PROXY), which refuses it
// and fails the test: nothing can reach Google.
//
// See docs/testing.md ("Emulator tests") for what's compared, the tolerances and what's skipped.
package emulator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	emulator string // fake-gcs-server, e.g. http://localhost:4443
	gcloud   string // the real gcloud
	bin      string // the built gcost
	cfgDir   string // CLOUDSDK_CONFIG
	counter  = &recorder{}
	tripped  = &recorder{}
	proxy    *httptest.Server
	tripwire *httptest.Server
	direct   = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}
)

// request is one request gcloud sent, as the proxy saw it.
type request struct {
	Method, Path, Query string
	Status              int
	Op                  string
}

type recorder struct {
	mu   sync.Mutex
	reqs []request
}

func (r *recorder) add(q request) { r.mu.Lock(); r.reqs = append(r.reqs, q); r.mu.Unlock() }
func (r *recorder) reset()        { r.mu.Lock(); r.reqs = nil; r.mu.Unlock() }
func (r *recorder) all() []request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]request(nil), r.reqs...)
}

func TestMain(m *testing.M) {
	emulator = strings.TrimSuffix(os.Getenv("GCOST_EMULATOR_URL"), "/")
	if emulator == "" || runtime.GOOS == "windows" {
		fmt.Println("emulator tests skipped: set GCOST_EMULATOR_URL to a fake-gcs-server")
		os.Exit(0)
	}
	code, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "emulator setup:", err)
		os.Exit(1)
	}
	if code == 0 {
		code = m.Run()
	}
	proxy.Close()
	tripwire.Close()
	if t := tripped.all(); len(t) > 0 {
		fmt.Fprintf(os.Stderr, "requests that tried to leave the machine: %+v\n", t)
		code = 1
	}
	os.Exit(code)
}

func setup() (int, error) {
	gcloud = os.Getenv("GCOST_EMULATOR_GCLOUD")
	if gcloud == "" {
		p, err := exec.LookPath("gcloud")
		if err != nil {
			return 1, fmt.Errorf("gcloud isn't on PATH (or set GCOST_EMULATOR_GCLOUD): %w", err)
		}
		gcloud = p
	}
	dir, err := os.MkdirTemp("", "gcost-emulator")
	if err != nil {
		return 1, err
	}
	bin = filepath.Join(dir, "gcost")
	build := exec.Command("go", "build", "-o", bin, "..")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		return 1, fmt.Errorf("building gcost: %w", err)
	}
	// The emulator must answer before anything else.
	if resp, err := direct.Get(emulator + "/storage/v1/b?project=test"); err != nil {
		return 1, fmt.Errorf("emulator at %s: %w", emulator, err)
	} else {
		resp.Body.Close()
	}
	target, err := url.Parse(emulator)
	if err != nil {
		return 1, err
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = &http.Transport{Proxy: nil}
	rp.ModifyResponse = func(resp *http.Response) error {
		r := resp.Request
		counter.add(request{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Status: resp.StatusCode, Op: opOf(r.Method, r.URL)})
		return nil
	}
	proxy = httptest.NewServer(rp)
	tripwire = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tripped.add(request{Method: r.Method, Path: r.Host + r.URL.String()})
		http.Error(w, "gcost emulator tests: no request may leave the machine", http.StatusBadGateway)
	}))
	cfgDir = filepath.Join(dir, "gcloud-config")
	endpoint := proxy.URL + "/storage/v1/"
	for _, kv := range [][2]string{
		{"auth/disable_credentials", "true"},
		{"api_endpoint_overrides/storage", endpoint},
		{"core/check_gce_metadata", "false"},
		{"core/disable_usage_reporting", "true"},
		{"component_manager/disable_update_check", "true"},
		{"core/project", "test"},
		{"storage/parallel_composite_upload_enabled", "false"},
	} {
		if out, err := gcloudCmd("config", "set", kv[0], kv[1]).CombinedOutput(); err != nil {
			return 1, fmt.Errorf("gcloud config set %s: %v\n%s", kv[0], err, out)
		}
	}
	// The guard: the override and the missing credentials must be in effect, or nothing runs.
	for want, prop := range map[string]string{endpoint: "api_endpoint_overrides/storage", "true": "auth/disable_credentials"} {
		out, err := gcloudCmd("config", "get", prop).Output()
		if got := strings.TrimSpace(string(out)); err != nil || !strings.EqualFold(got, want) {
			return 1, fmt.Errorf("guard: gcloud's %s is %q, want %q (%v); refusing to run", prop, got, want, err)
		}
	}
	return 0, nil
}

// environ is what gcloud and gcost run with: the temporary gcloud config, and every proxy
// variable pointing at the tripwire, except for 127.0.0.1 (the counting proxy).
func environ(home string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"CLOUDSDK_CONFIG=" + cfgDir,
		"CLOUDSDK_CORE_DISABLE_PROMPTS=1",
		// The same settings as the config below, as environment variables, so they hold from gcloud's
		// very first call (gcloud checks for updates on its first run unless told not to).
		"CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true",
		"CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK=true",
		"CLOUDSDK_CORE_DISABLE_USAGE_REPORTING=true",
		"CLOUDSDK_CORE_CHECK_GCE_METADATA=false",
		"CLOUDSDK_SURVEY_DISABLE_PROMPTS=true",
		"GCOST_HOME=" + filepath.Join(home, "gcost"),
		"GCOST_GCLOUD=" + gcloud,
		"GCOST_MONITORING_URL=" + tripwire.URL,
		"GCOST_BURST=off",
		"GCOST_CACHE_TTL=0", // the wrapper must make the same lookups as the estimate, to subtract them
		"NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1",
	}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy"} {
		env = append(env, k+"="+tripwire.URL)
	}
	if p := os.Getenv("CLOUDSDK_PYTHON"); p != "" {
		env = append(env, "CLOUDSDK_PYTHON="+p)
	}
	return env
}

func gcloudCmd(args ...string) *exec.Cmd {
	c := exec.Command(gcloud, args...)
	c.Env = environ(os.TempDir())
	return c
}

var (
	reObject = regexp.MustCompile(`^/storage/v1/b/[^/]+/o/[^/]+$`)
	reVerb   = regexp.MustCompile(`^/storage/v1/b/[^/]+/o/[^/]+/(rewriteTo|copyTo|compose|moveTo)/`)
	reCompos = regexp.MustCompile(`^/storage/v1/b/[^/]+/o/[^/]+/compose$`)
)

// opOf names the JSON API method a request is, as gcost's bill names it.
func opOf(method string, u *url.URL) string {
	p, q := u.EscapedPath(), u.Query()
	switch {
	case strings.HasPrefix(p, "/upload/storage/v1/b/"):
		if q.Get("upload_id") != "" {
			return "" // a resumable upload's data: part of the one objects.insert
		}
		return "objects.insert"
	case strings.HasPrefix(p, "/upload/resumable/"):
		return "" // fake-gcs-server's resumable session URL: part of the one objects.insert
	case strings.HasPrefix(p, "/download/storage/v1/b/"):
		return "objects.get"
	case strings.HasPrefix(p, "/batch/"):
		return "batch"
	case p == "/storage/v1/b":
		return map[string]string{"GET": "buckets.list", "POST": "buckets.insert"}[method]
	case reCompos.MatchString(p):
		return "objects.compose"
	case reVerb.MatchString(p):
		return "objects." + map[string]string{"rewriteTo": "rewrite", "copyTo": "copy", "moveTo": "move"}[reVerb.FindStringSubmatch(p)[1]]
	case reObject.MatchString(p):
		return "objects." + map[string]string{"GET": "get", "DELETE": "delete", "PATCH": "patch", "PUT": "update", "POST": "insert"}[method]
	case strings.HasSuffix(p, "/o"):
		return map[string]string{"GET": "objects.list", "POST": "objects.insert"}[method]
	case strings.HasSuffix(p, "/storageLayout"):
		return "buckets.getStorageLayout"
	case strings.HasSuffix(p, "/managedFolders"):
		return "managedFolders.list"
	case strings.HasPrefix(p, "/storage/v1/b/"):
		return "buckets." + map[string]string{"GET": "get", "PATCH": "patch", "DELETE": "delete", "PUT": "update"}[method]
	}
	return "other " + method + " " + p
}

// billed counts the requests that succeeded, by op. Failed requests (4xx, 5xx) aren't billed.
func billed(reqs []request) map[string]float64 {
	n := map[string]float64{}
	for _, r := range reqs {
		if r.Op != "" && r.Status < 400 {
			n[r.Op]++
		}
	}
	return n
}

// env is one test's buckets and local folder.
type env struct {
	t    *testing.T
	home string
	work string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, home: t.TempDir(), work: t.TempDir()}
	t.Cleanup(func() {
		if tr := tripped.all(); len(tr) > 0 {
			t.Errorf("requests tried to leave the machine: %+v", tr)
		}
	})
	return e
}

// bucket makes a bucket in the emulator directly (not through gcloud, not counted).
func (e *env) bucket(name string) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name})
	resp, err := direct.Post(emulator+"/storage/v1/b?project=test", "application/json", bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		e.t.Fatalf("creating bucket %s: %d %s", name, resp.StatusCode, b)
	}
}

// object puts an object in the emulator directly.
func (e *env) object(bucket, name string, data []byte) {
	e.t.Helper()
	u := emulator + "/upload/storage/v1/b/" + bucket + "/o?uploadType=media&name=" + url.QueryEscape(name)
	resp, err := direct.Post(u, "application/octet-stream", bytes.NewReader(data))
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		e.t.Fatalf("putting gs://%s/%s: %d %s", bucket, name, resp.StatusCode, b)
	}
}

// metadata reads an object's metadata from the emulator directly.
func (e *env) metadata(bucket, name string) map[string]any {
	e.t.Helper()
	resp, err := direct.Get(emulator + "/storage/v1/b/" + bucket + "/o/" + url.PathEscape(name))
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return m
}

// files writes n small local files under dir.
func (e *env) files(dir string, n int) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Join(e.work, dir), 0o755); err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		os.WriteFile(filepath.Join(e.work, dir, fmt.Sprintf("f%04d.jpg", i)), []byte(fmt.Sprintf("photo %d", i)), 0o644)
	}
}

func (e *env) gcost(args ...string) (int, string, string) {
	e.t.Helper()
	c := exec.Command(bin, args...)
	c.Dir, c.Env = e.work, environ(e.home)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

type line struct {
	What   string  `json:"what"`
	Count  float64 `json:"count"`
	Worst  float64 `json:"worstCount"`
	Unit   string  `json:"unit"`
	Lookup bool    `json:"lookup"`
}

type bill struct {
	Kind  string `json:"kind"`
	Lines []line `json:"lines"`
}

var reMethod = regexp.MustCompile(`\((objects|buckets)\.([a-zA-Z]+)`)

// predicted is the operations the bill expects the command itself to make (gcost's own lookups
// left out), by op: expected and worst case.
func (b *bill) predicted() (n, worst map[string]float64) {
	n, worst = map[string]float64{}, map[string]float64{}
	for _, l := range b.Lines {
		if l.Lookup || l.Unit != "operations" {
			continue
		}
		if m := reMethod.FindStringSubmatch(l.What); m != nil {
			n[m[1]+"."+m[2]] += l.Count
			w := l.Worst
			if w < l.Count {
				w = l.Count
			}
			worst[m[1]+"."+m[2]] += w
		}
	}
	return n, worst
}

// result is one command run both ways: estimated, then run through the wrapper.
type result struct {
	bill      bill
	predicted map[string]float64
	worst     map[string]float64
	counted   map[string]float64 // the command's own requests: the wrapper's, less gcost's lookups
	overhead  map[string]float64 // gcloud requests gcost doesn't price (storage layout, managed folders)
	code      int
	stderr    string
	requests  []request
}

// run estimates the command (gcost estimate --no-hold), then runs it with the wrapper (gcost
// --yes), and counts what gcloud sent for the command itself. The wrapper makes the same lookups
// as the estimate, so those are subtracted.
func (e *env) run(flags []string, cmd ...string) result {
	e.t.Helper()
	counter.reset()
	code, out, errs := e.gcost(append(append([]string{"estimate", "--json", "--no-hold"}, flags...), cmd...)...)
	if code != 0 {
		e.t.Fatalf("estimate %v: %d %s", cmd, code, errs)
	}
	var r result
	if err := json.Unmarshal([]byte(out), &r.bill); err != nil {
		e.t.Fatal(err, out)
	}
	lookups := billed(counter.all())
	counter.reset()
	r.code, _, r.stderr = e.gcost(append(append([]string{"--yes"}, flags...), cmd...)...)
	r.requests = counter.all()
	r.counted, r.overhead = map[string]float64{}, map[string]float64{}
	for op, n := range billed(r.requests) {
		n -= lookups[op]
		switch {
		case n <= 0:
		case op == "buckets.getStorageLayout" || op == "managedFolders.list":
			r.overhead[op] = n
		default:
			r.counted[op] = n
		}
	}
	r.predicted, r.worst = r.bill.predicted()
	return r
}

// tolerance is what gcloud may legitimately send beyond gcost's prediction, with the reason.
// upToWorst: gcost can't count the objects (a prefix), so anything from the expected count to the
// bill's worst case is right.
type tolerance struct {
	extra     map[string]float64
	reason    string
	upToWorst bool
}

// compare checks every op: counted must be at least predicted and at most predicted plus the
// documented extra. It logs a table either way.
func (e *env) compare(name string, r result, tol tolerance) {
	e.t.Helper()
	ops := map[string]bool{}
	for op := range r.predicted {
		ops[op] = true
	}
	for op := range r.counted {
		ops[op] = true
	}
	var names []string
	for op := range ops {
		names = append(names, op)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "%s: op, predicted, worst, counted\n", name)
	for _, op := range names {
		p, c, x := r.predicted[op], r.counted[op], tol.extra[op]
		hi := p
		if tol.upToWorst {
			hi = r.worst[op]
		}
		mark := ""
		if c < p || c > hi+x {
			mark = "  <-- differs"
			e.t.Errorf("%s: %s predicted %v (worst %v), gcloud sent %v (allowed extra %v: %s)", name, op, p, r.worst[op], c, x, tol.reason)
		}
		fmt.Fprintf(&b, "  %-18s %6v %6v %6v%s\n", op, p, r.worst[op], c, mark)
	}
	if len(r.overhead) > 0 {
		fmt.Fprintf(&b, "  gcloud overhead gcost doesn't price: %v\n", r.overhead)
	}
	e.t.Log(b.String())
}

func (e *env) mustRun(name string, r result) {
	e.t.Helper()
	if r.code != 0 {
		e.t.Fatalf("%s: the wrapper exited %d\n%s\nrequests: %+v", name, r.code, r.stderr, r.requests)
	}
}

func none() tolerance { return tolerance{} }

// extraLists: listings gcloud sends beyond those gcost prices.
func extraLists(n float64, why string) tolerance {
	return tolerance{extra: map[string]float64{"objects.list": n}, reason: why}
}

// prefix: gcost can't count a prefix's objects without listing, so it expects 0 objects (at least
// one listing page) and puts the whole bucket in the worst case. gcloud also expands the prefix
// with a delimiter listing.
func prefix(lists float64, why string) tolerance {
	t := extraLists(lists, why)
	t.upToWorst = true
	return t
}

// Uploads: one file, several named files, and a folder.
func TestUploads(t *testing.T) {
	e := newEnv(t)
	e.bucket("up-one")
	e.files("photos", 25)
	os.WriteFile(filepath.Join(e.work, "a.txt"), []byte("hello"), 0o644)
	flags := []string{"--objects", "0", "--bytes", "0"}

	r := e.run(flags, "cp", "a.txt", "gs://up-one/")
	e.mustRun("one file", r)
	e.compare("cp one file up", r, none())

	r = e.run(flags, "cp", "photos/f0000.jpg", "photos/f0001.jpg", "photos/f0002.jpg", "gs://up-one/three/")
	e.mustRun("three files", r)
	e.compare("cp three named files up", r, none()) // the destination-folder listing is priced (gcloud-checks)

	r = e.run(flags, "cp", "-r", "photos", "gs://up-one/")
	e.mustRun("folder", r)
	e.compare("cp -r folder up (25 files)", r, none())
}

// Downloads: a named object (a metadata read and the media read) and a prefix.
func TestDownloads(t *testing.T) {
	e := newEnv(t)
	e.bucket("down")
	e.bucket("down-many")
	e.object("down", "a.txt", []byte("hello"))
	for i := 0; i < 25; i++ {
		e.object("down-many", fmt.Sprintf("photos/f%04d.jpg", i), []byte(fmt.Sprintf("photo %d", i)))
	}
	os.MkdirAll(filepath.Join(e.work, "out"), 0o755)
	os.MkdirAll(filepath.Join(e.work, "out2"), 0o755)
	// Whole buckets, so --objects is the count: gcost can't count part of a bucket (a prefix) without
	// listing, so for a prefix it expects 0 and puts the whole bucket in the worst case.
	r := e.run([]string{"--objects", "1", "--bytes", "5"}, "cp", "gs://down/a.txt", "out/")
	e.mustRun("named", r)
	e.compare("cp named object down", r, none())

	r = e.run([]string{"--objects", "25", "--bytes", "200"}, "cp", "-r", "gs://down-many", "out2/")
	e.mustRun("bucket", r)
	e.compare("cp -r bucket down (25 objects)", r, none())

	e.object("down", "photos/p1.jpg", []byte("1"))
	e.object("down", "photos/p2.jpg", []byte("2"))
	os.MkdirAll(filepath.Join(e.work, "out3"), 0o755)
	r = e.run([]string{"--objects", "3", "--bytes", "7"}, "cp", "-r", "gs://down/photos", "out3/")
	e.mustRun("prefix", r)
	e.compare("cp -r prefix down (2 of 3 objects)", r, prefix(0, ""))

	r = e.run([]string{"--objects", "1", "--bytes", "5"}, "cat", "gs://down/a.txt")
	e.mustRun("cat", r)
	e.compare("cat named object", r, none())
}

// Bucket to bucket: one rewrite per object.
func TestBucketToBucket(t *testing.T) {
	e := newEnv(t)
	e.bucket("b2b-src")
	e.bucket("b2b-dst")
	for i := 0; i < 25; i++ {
		e.object("b2b-src", fmt.Sprintf("photos/f%04d.jpg", i), []byte(fmt.Sprintf("photo %d", i)))
	}
	r := e.run([]string{"--objects", "25", "--bytes", "200"}, "cp", "-r", "gs://b2b-src", "gs://b2b-dst/")
	e.mustRun("b2b", r)
	e.compare("cp -r bucket to bucket (25 objects)", r,
		none()) // gcloud lists the source twice: priced

	e.object("b2b-src", "other.txt", []byte("x"))
	r = e.run([]string{"--objects", "26", "--bytes", "201"}, "cp", "-r", "gs://b2b-src/photos", "gs://b2b-dst/again/")
	e.mustRun("b2b prefix", r)
	e.compare("cp -r prefix bucket to bucket (25 of 26 objects)", r,
		prefix(3, "copying a prefix into a folder, gcloud lists more: up to 3 pages beyond the two source listings and the expansion (seen against the test fake; to be confirmed against fake-gcs-server)"))
}

// rsync: new files, a run with nothing to do, one new file, and one deletion.
func TestRsync(t *testing.T) {
	e := newEnv(t)
	e.bucket("sync")
	e.files("photos", 25)

	r := e.run([]string{"--objects", "0", "--bytes", "0"}, "rsync", "-r", "photos", "gs://sync/p")
	e.mustRun("first", r)
	e.compare("rsync to an empty bucket (25 files)", r, extraLists(1, "gcloud lists the destination prefix and checks it is a folder"))

	md := e.metadata("sync", "p/f0000.jpg")
	meta, _ := md["metadata"].(map[string]any)
	if _, ok := meta["goog-reserved-file-mtime"]; !ok {
		t.Skipf("fake-gcs-server didn't keep gcloud's file-time metadata (%v), so rsync can't tell unchanged files; this case stays in the fake-gcloud suite", md["metadata"])
	}
	flags := []string{"--objects", "25", "--bytes", "200"}
	r = e.run(flags, "rsync", "-r", "photos", "gs://sync/p")
	e.mustRun("again", r)
	e.compare("rsync again, nothing changed", r, extraLists(1, "gcloud lists the destination prefix and checks it is a folder"))

	os.WriteFile(filepath.Join(e.work, "photos", "new.jpg"), []byte("new"), 0o644)
	r = e.run(flags, "rsync", "-r", "photos", "gs://sync/p")
	e.mustRun("one new", r)
	e.compare("rsync with one new file", r, extraLists(1, "gcloud lists the destination prefix and checks it is a folder"))

	os.Remove(filepath.Join(e.work, "photos", "new.jpg"))
	r = e.run([]string{"--objects", "26", "--bytes", "203"}, "rsync", "-r", "--delete-unmatched-destination-objects", "photos", "gs://sync/p")
	if deleteUnsupported(t, "rsync delete", r) {
		return
	}
	e.mustRun("delete", r)
	e.compare("rsync --delete-unmatched-destination-objects, one to delete", r, extraLists(1, "gcloud lists the destination prefix and checks it is a folder"))
}

// Listing: one level, recursive, du, and more than one page.
func TestListing(t *testing.T) {
	e := newEnv(t)
	e.bucket("list")
	for i := 0; i < 1200; i++ {
		e.object("list", fmt.Sprintf("f%04d", i), []byte("x"))
	}
	flags := []string{"--objects", "1200", "--bytes", "1200"}
	for _, c := range []struct {
		name string
		cmd  []string
	}{
		{"ls one level (1,200 objects)", []string{"ls", "gs://list"}},
		{"ls -r (1,200 objects)", []string{"ls", "-r", "gs://list"}},
		{"du (1,200 objects)", []string{"du", "gs://list"}},
	} {
		r := e.run(flags, c.cmd...)
		e.mustRun(c.name, r)
		tol := none()
		if c.cmd[1] == "gs://list" {
			// gcost can't know how many entries one level holds: it expects 1 page, worst case all.
			tol = tolerance{extra: map[string]float64{"objects.list": 1}, reason: "one level of 1,200 flat objects is 2 pages; gcost expects 1 (worst case 2)"}
		}
		e.compare(c.name, r, tol)
	}
}

// rm and mv.
func TestRemoveAndMove(t *testing.T) {
	e := newEnv(t)
	e.bucket("rm")
	e.bucket("rm-all")
	e.bucket("mv-dst")
	e.object("rm", "one.txt", []byte("1"))
	e.object("rm", "move.txt", []byte("2"))
	for i := 0; i < 25; i++ {
		e.object("rm-all", fmt.Sprintf("photos/f%04d.jpg", i), []byte("x"))
	}
	flags := []string{"--objects", "2", "--bytes", "2"}

	r := e.run(flags, "rm", "gs://rm/one.txt")
	if !deleteUnsupported(t, "rm one", r) {
		e.mustRun("rm one", r)
		e.compare("rm named object", r, none())
	}

	r = e.run(flags, "mv", "gs://rm/move.txt", "gs://mv-dst/move.txt")
	if !deleteUnsupported(t, "mv across buckets (it deletes the source)", r) {
		e.mustRun("mv across buckets", r)
		e.compare("mv to another bucket", r, none()) // gcloud's name checks are priced (gcloud-checks)
	}

	r = e.run([]string{"--objects", "25", "--bytes", "25"}, "rm", "gs://rm-all/**")
	if deleteUnsupported(t, "rm", r) {
		// covered in integration/
	} else if r.code != 0 && strings.Contains(r.stderr, "managedFolders") {
		t.Logf("gcloud's managed-folder listing isn't in fake-gcs-server: %s", lastLine(r.stderr))
	} else {
		e.mustRun("rm -r", r)
		e.compare("rm every object (25)", r, none())
	}

	e.object("rm", "photos/a.jpg", []byte("1"))
	e.object("rm", "photos/b.jpg", []byte("2"))
	r = e.run([]string{"--objects", "3", "--bytes", "4"}, "rm", "-r", "gs://rm/photos")
	if deleteUnsupported(t, "rm -r prefix", r) {
		return // covered in integration/
	} else if r.code != 0 && strings.Contains(r.stderr, "managedFolders") {
		t.Skipf("gcloud's managed-folder listing isn't in this emulator: %s", lastLine(r.stderr))
	}
	e.mustRun("rm -r prefix", r)
	e.compare("rm -r prefix (2 of 3 objects)", r, prefix(2, "gcloud lists a prefix again (with versions) before deleting it recursively: up to 2 more pages"))
}

// mv within a bucket: gcloud 588 uses objects.move (one Class A), where gcost prices a rewrite
// (one Class A) and a free delete: the same cost.
func TestRename(t *testing.T) {
	e := newEnv(t)
	e.bucket("ren")
	e.object("ren", "a.txt", []byte("hello"))
	r := e.run([]string{"--objects", "1", "--bytes", "5"}, "mv", "gs://ren/a.txt", "gs://ren/b.txt")
	if r.code != 0 || e.metadata("ren", "b.txt")["name"] == nil {
		// fake-gcs-server 1.56.1 has no objects.move route; a POST to .../moveTo/... reaches its
		// object update instead. Cross-bucket mv (rewrite + delete) is in TestRemoveAndMove.
		t.Skipf("the emulator didn't rename with objects.move (fake-gcs-server 1.56.1 has no moveTo route): %s", lastLine(r.stderr+" "))
	}
	if n := r.counted["objects.move"]; n > 0 {
		delete(r.counted, "objects.move")
		r.counted["objects.rewrite"] += n
		r.counted["objects.delete"] += n
		t.Logf("gcloud renamed with objects.move ×%v (counted here as rewrite + delete, the same cost)", n)
	}
	e.compare("mv within a bucket", r, none()) // gcloud's name checks are priced (gcloud-checks)
}

// What fake-gcs-server can't show; these stay in the fake-gcloud suite (integration/).
func TestNotInTheEmulator(t *testing.T) {
	for name, why := range map[string]string{
		"parallel composite uploads":  "turned off here (storage/parallel_composite_upload_enabled=false); fake-gcs-server's compose doesn't match Cloud Storage's billing of parts",
		"storage classes and pricing": "fake-gcs-server ignores storage classes, retrieval and early delete",
		"soft delete":                 "fake-gcs-server has no soft delete",
		"sliced downloads":            "needs objects above 10 MiB; kept small here to stay fast",
	} {
		t.Run(name, func(t *testing.T) { t.Skip(why) })
	}
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return l[len(l)-1]
}

// deleteUnsupported reports (and logs) gcloud failing client-side on fake-gcs-server's delete responses: gcloud 588
// stops with "'NoneType' object has no attribute 'items'" there, so deletes stay covered by the fake-gcloud suite.
func deleteUnsupported(t *testing.T, name string, r result) bool {
	t.Helper()
	if r.code != 0 && strings.Contains(r.stderr, "'NoneType' object has no attribute 'items'") {
		t.Logf("%s: gcloud can't delete against fake-gcs-server (%s); deletes are checked in integration/ instead", name, lastLine(r.stderr))
		return true
	}
	return false
}
