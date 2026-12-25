// Package integration runs the built gcost binary end to end against a fake gcloud
// (./fakegcloud) and a fake Cloud Monitoring server on 127.0.0.1. Nothing reaches Google Cloud.
package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/ledger"
)

var bin string // folder holding the built gcost and the fake gcloud

func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" {
		fmt.Println("integration tests run on Linux and macOS (CI runs them on Linux)")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "gcost-integration")
	if err != nil {
		panic(err)
	}
	bin = dir
	for _, b := range [][2]string{{"gcost", ".."}, {"gcloud", "./fakegcloud"}} {
		out, err := exec.Command("go", "build", "-o", filepath.Join(dir, b[0]), b[1]).CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "building %s: %v\n%s", b[0], err, out)
			os.Exit(1)
		}
	}
	// The wrapper tests run gsutil too: the same fake, under that name.
	for _, n := range []string{"gsutil", "bq"} {
		if err := os.Symlink(filepath.Join(dir, "gcloud"), filepath.Join(dir, n)); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// T0 is the fixed clock every test starts at.
var T0 = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

type env struct {
	t     *testing.T
	fake  string // FAKE_GCLOUD_DIR
	work  string // the working directory gcost runs in
	home  string // GCOST_HOME
	now   time.Time
	vars  map[string]string
	mon   *httptest.Server
	mu    sync.Mutex
	count map[string][2]int64 // bucket -> objects, bytes
	deny  bool                // Monitoring answers 403
	hits  atomic.Int64        // Monitoring requests (the fake server counts them on its own goroutines)
	cwd   string              // the hook input's cwd, if not work
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, fake: t.TempDir(), work: t.TempDir(), home: t.TempDir(), now: T0, vars: map[string]string{}, count: map[string][2]int64{}}
	os.MkdirAll(filepath.Join(e.fake, "buckets"), 0o755)
	os.MkdirAll(filepath.Join(e.fake, "objects"), 0o755)
	e.mon = httptest.NewServer(http.HandlerFunc(e.monitoring))
	t.Cleanup(e.mon.Close)
	return e
}

var bucketLabel = regexp.MustCompile(`bucket_name="([^"]+)"`)

// setNow moves the fake clock (GCOST_NOW, and the time the fake Monitoring reports) under the lock
// the fake server's goroutines take.
func (e *env) setNow(t time.Time) {
	e.mu.Lock()
	e.now = t
	e.mu.Unlock()
}

// monitoring answers timeSeries.list for storage/v2/total_count and total_bytes.
func (e *env) monitoring(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hits.Add(1)
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		http.Error(w, "no token", 401)
		return
	}
	if e.deny {
		http.Error(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Permission monitoring.timeSeries.list denied"}}`, 403)
		return
	}
	filter := r.URL.Query().Get("filter")
	m := bucketLabel.FindStringSubmatch(filter)
	c, ok := e.count[m[1]]
	if !ok {
		fmt.Fprint(w, `{"timeSeries":[]}`)
		return
	}
	v := c[0]
	if strings.Contains(filter, "total_bytes") {
		v = c[1]
	}
	end := e.now.Add(-5 * time.Minute).Format(time.RFC3339)
	fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{"type":"live-object"}},"points":[{"interval":{"endTime":%q},"value":{"int64Value":"%d"}}]}]}`, end, v)
}

// bucket makes `gcloud storage buckets describe` answer for name.
func (e *env) bucket(name, class, location, locType string, softDeleteDays int) {
	js := fmt.Sprintf(`{"name":%q,"projectNumber":"1","location":%q,"locationType":%q,"storageClass":%q,"softDeletePolicy":{"retentionDurationSeconds":"%d"}}`,
		name, strings.ToUpper(location), locType, class, softDeleteDays*86400)
	os.WriteFile(filepath.Join(e.fake, "buckets", name+".json"), []byte(js), 0o644)
}

// denyBucket makes the describe fail with a 403.
func (e *env) denyBucket(name string) {
	os.WriteFile(filepath.Join(e.fake, "buckets", name+".err"),
		[]byte("ERROR: (gcloud.storage.buckets.describe) HTTPError 403: x@y does not have storage.buckets.get access to the Google Cloud Storage bucket. Permission 'storage.buckets.get' denied on resource (or it may not exist).\n"), 0o644)
}

func (e *env) objects(name string, objects, bytes int64) {
	e.mu.Lock()
	e.count[name] = [2]int64{objects, bytes}
	e.mu.Unlock()
}

// object makes `gcloud storage objects describe gs://bucket/path` answer.
func (e *env) object(bucket, path, class string, size int64, created time.Time) {
	js := fmt.Sprintf(`{"size":"%d","storageClass":%q,"timeCreated":%q}`, size, class, created.Format(time.RFC3339))
	os.WriteFile(filepath.Join(e.fake, "objects", bucket+"_"+strings.ReplaceAll(path, "/", "_")+".json"), []byte(js), 0o644)
}

// files makes n sparse files of size bytes under dir (in the working directory).
func (e *env) files(dir string, n int, size int64) {
	d := filepath.Join(e.work, dir)
	os.MkdirAll(d, 0o755)
	for i := 0; i < n; i++ {
		f, err := os.Create(filepath.Join(d, fmt.Sprintf("f%05d.jpg", i)))
		if err != nil {
			e.t.Fatal(err)
		}
		f.Truncate(size)
		f.Close()
	}
}

func (e *env) exitCode(code int) {
	os.WriteFile(filepath.Join(e.fake, "exit"), []byte(fmt.Sprint(code)), 0o644)
}

func (e *env) environ() []string {
	vars := map[string]string{
		"PATH":                 bin,
		"HOME":                 e.home,
		"XDG_CONFIG_HOME":      e.home,
		"GCOST_HOME":           e.home,
		"GCOST_NOW":            e.now.Format(time.RFC3339),
		"GCOST_MONITORING_URL": e.mon.URL,
		"FAKE_GCLOUD_DIR":      e.fake,
		"GCOST_BURST":          "off",
		"GCOST_CACHE_TTL":      "0", // every test sees gcost's real lookups; cache_test.go turns it on
		// Tripwire: nothing may reach Google. Any request through a proxy goes to a closed port;
		// gcloud and bq settings come from an empty folder.
		"HTTPS_PROXY": "http://127.0.0.1:9", "HTTP_PROXY": "http://127.0.0.1:9", "ALL_PROXY": "http://127.0.0.1:9",
		"NO_PROXY": "127.0.0.1,localhost", "CLOUDSDK_CONFIG": filepath.Join(e.home, "cloudsdk-empty"),
		"GCOST_GCLOUD": filepath.Join(bin, "gcloud"), "GCOST_BQ": filepath.Join(bin, "bq"),
	}
	for k, v := range e.vars {
		vars[k] = v
	}
	var out []string
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	return out
}

// gcost runs the built binary.
func (e *env) gcost(stdin string, args ...string) (int, string, string) {
	e.t.Helper()
	cmd := exec.Command(filepath.Join(bin, "gcost"), args...)
	cmd.Dir, cmd.Env, cmd.Stdin = e.work, e.environ(), strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

// gcostDevNull runs the built binary with stdin from /dev/null, as an agent's shell does.
func (e *env) gcostDevNull(args ...string) (int, string, string) {
	e.t.Helper()
	null, err := os.Open(os.DevNull)
	if err != nil {
		e.t.Fatal(err)
	}
	defer null.Close()
	cmd := exec.Command(filepath.Join(bin, "gcost"), args...)
	cmd.Dir, cmd.Env, cmd.Stdin = e.work, e.environ(), null
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

// Bill is the part of `--json` the tests read.
type Bill struct {
	Kind       string  `json:"kind"`
	Confidence string  `json:"confidence"`
	Expected   float64 `json:"expected"`
	Worst      float64 `json:"max"`
	Min        float64 `json:"min"`
	Committed  float64 `json:"committed"`
	BigGap     bool    `json:"bigGap"`
	Warnings   []string
	Missing    []struct {
		Permission string `json:"permission"`
	} `json:"missingPermissions"`
	Lines   []Line `json:"lines"`
	Buckets []struct {
		Source       string `json:"source"`
		FromCache    string `json:"fromCache"`
		CountsCached string `json:"countsCached"`
	} `json:"buckets"`
	Assumptions []string `json:"assumptions"`
}

type Line struct {
	What       string  `json:"what"`
	Count      float64 `json:"count"`
	WorstCount float64 `json:"worstCount"`
	UnitPrice  float64 `json:"unitPrice"`
	Cost       float64 `json:"cost"`
	SKU        string  `json:"sku"`
	SKUName    string  `json:"skuDescription"`
	Committed  bool    `json:"committed"`
	Lookup     bool    `json:"lookup"`
}

func (b *Bill) line(t *testing.T, prefix string) Line {
	t.Helper()
	for _, l := range b.Lines {
		if strings.HasPrefix(l.What, prefix) {
			return l
		}
	}
	t.Fatalf("no line %q in %+v", prefix, b.Lines)
	return Line{}
}

// estimate runs `gcost estimate --json --no-hold` and decodes the bill: a pure estimate.
func (e *env) estimate(args ...string) *Bill {
	e.t.Helper()
	code, out, errs := e.gcost("", append([]string{"estimate", "--json", "--no-hold"}, args...)...)
	if code != 0 {
		e.t.Fatalf("estimate %v: %d %s", args, code, errs)
	}
	var b Bill
	if err := json.Unmarshal([]byte(out), &b); err != nil {
		e.t.Fatal(err, out)
	}
	return &b
}

// log is every gcloud invocation so far.
func (e *env) log() []string {
	b, _ := os.ReadFile(filepath.Join(e.fake, "log"))
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// ran is the gcloud invocations that were the person's own commands, not gcost's lookups.
func (e *env) ran() []string {
	var out []string
	for _, l := range e.log() {
		if strings.HasPrefix(l, "config list") || strings.HasPrefix(l, "auth print-access-token") ||
			strings.HasPrefix(l, "storage buckets describe") || strings.HasPrefix(l, "storage objects describe") ||
			strings.HasPrefix(l, "bq ") && strings.Contains(l+" ", " --dry_run ") {
			continue
		}
		out = append(out, l)
	}
	return out
}

// lookupsOnly checks that gcost ran nothing but its own free or Class B lookups: no command of
// the person's, and no listing to find out a count (listing is billed).
func (e *env) lookupsOnly() {
	e.t.Helper()
	if r := e.ran(); len(r) > 0 {
		e.t.Errorf("gcost ran %q", r)
	}
}

func (e *env) entries() []ledger.Entry {
	e.t.Helper()
	l := &ledger.Ledger{Path: filepath.Join(e.home, "ledger.jsonl")}
	es, err := l.Read()
	if err != nil {
		e.t.Fatal(err)
	}
	return es
}

// hook runs `gcost hook` (or --post) with Claude Code's hook JSON.
func (e *env) hook(post bool, session, toolUse, command string, response any) (decision, reason string) {
	e.t.Helper()
	cwd := e.work
	if e.cwd != "" {
		cwd = e.cwd
	}
	in := map[string]any{"session_id": session, "transcript_path": "/tmp/t.jsonl", "cwd": cwd, "tool_name": "Bash",
		"tool_input": map[string]any{"command": command, "description": "run it"}}
	if toolUse != "" {
		in["tool_use_id"] = toolUse
	}
	args := []string{"hook"}
	if post {
		args = append(args, "--post")
		in["hook_event_name"] = "PostToolUse"
		in["tool_response"] = response
	} else {
		in["hook_event_name"] = "PreToolUse"
		in["permission_mode"] = "default"
	}
	js, _ := json.Marshal(in)
	code, out, errs := e.gcost(string(js), args...)
	if code != 0 {
		e.t.Fatalf("hook exit %d: %s", code, errs)
	}
	if post {
		if out != "" {
			e.t.Fatalf("post hook printed %q", out)
		}
		return "", ""
	}
	if out == "" {
		return "", ""
	}
	var o struct {
		H struct {
			D string `json:"permissionDecision"`
			R string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &o); err != nil {
		e.t.Fatal(err, out)
	}
	return o.H.D, o.H.R
}

// near fails unless got is within 0.01% (or a hundredth of a cent) of want.
func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	d := got - want
	if d < 0 {
		d = -d
	}
	if d > 1e-6 && d > want*1e-4 {
		t.Errorf("%s: got %.8f, want %.8f", what, got, want)
	}
}
