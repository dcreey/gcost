package facts

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../../testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseBucket(t *testing.T) {
	b, err := ParseBucket("lab-photos", read(t, "bucket-archive.json"))
	if err != nil {
		t.Fatal(err)
	}
	if b.Class != "ARCHIVE" || b.Location.Name != "us-central1" || b.Location.Type != "region" || b.SoftDeleteDays != 7 ||
		b.ProjectNumber != "123456789" || !b.ClassKnown || b.Objects != -1 || b.LookupOps != 1 {
		t.Errorf("%+v", b)
	}
	if _, err := ParseBucket("x", []byte(`{}`)); err == nil {
		t.Error("a bucket without a location must be an error")
	}
}

func TestSumLatest(t *testing.T) {
	r, err := ParseTimeSeries(read(t, "timeseries-count.json"))
	if err != nil {
		t.Fatal(err)
	}
	live, sd, asOf := SumLatest(r)
	if live != 70000 || sd != 12 || asOf != "2026-12-24T12:00:00Z" {
		t.Error(live, sd, asOf)
	}
}

// fakeRun answers gcloud calls from a table; "ERR:" values become errors.
func fakeRun(t *testing.T, answers map[string]string) Runner {
	return func(args ...string) ([]byte, error) {
		key := strings.Join(args, " ")
		for k, v := range answers {
			if strings.HasPrefix(key, k) {
				if strings.HasPrefix(v, "ERR:") {
					return nil, errors.New(strings.TrimPrefix(v, "ERR:"))
				}
				return []byte(v), nil
			}
		}
		t.Fatalf("unexpected gcloud call: %s", key)
		return nil, nil
	}
}

func TestLiveBucketAndCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || !strings.Contains(r.URL.Path, "/projects/123456789/") {
			w.WriteHeader(403)
			return
		}
		if strings.Contains(r.URL.Query().Get("filter"), "total_bytes") {
			w.Write(read(t, "timeseries-bytes.json"))
			return
		}
		w.Write(read(t, "timeseries-count.json"))
	}))
	defer srv.Close()
	l := &Live{HTTP: srv.Client(), Monitoring: srv.URL, Run: fakeRun(t, map[string]string{
		"storage buckets describe gs://lab-photos": string(read(t, "bucket-archive.json")),
		"auth print-access-token":                  "test-token\n",
	})}
	b, err := l.Bucket("lab-photos")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Counts(b); err != nil {
		t.Fatal(err)
	}
	if b.Objects != 70000 || b.Bytes != 56e9 || b.SoftDeleted != 12 {
		t.Errorf("%+v", b)
	}
}

func TestLiveFallbackErrors(t *testing.T) {
	denied := &Live{Run: fakeRun(t, map[string]string{
		"storage buckets describe": "ERR:ERROR: (gcloud.storage.buckets.describe) HTTPError 403: me@example.com does not have storage.buckets.get access",
		"storage objects describe": "ERR:HTTPError 403: Permission denied",
	})}
	_, err := denied.Bucket("b")
	var le *LookupError
	if !errors.As(err, &le) || le.Kind != Denied || le.Permission != "storage.buckets.get" {
		t.Fatalf("got %v", err)
	}
	if _, err := denied.Object("gs://b/o"); Kind(err) != Denied {
		t.Errorf("object: %v", err)
	}
	signedOut := &Live{Run: fakeRun(t, map[string]string{
		"storage buckets describe": "ERR:ERROR: (gcloud.storage.buckets.describe) You do not currently have an active account selected.",
	})}
	if _, err := signedOut.Bucket("b"); Kind(err) != NotSignedIn {
		t.Errorf("signed out: %v", err)
	}
	missing := &Live{Run: func(args ...string) ([]byte, error) {
		return nil, fmt.Errorf("exec: %w", exec.ErrNotFound)
	}}
	if _, err := missing.Bucket("b"); Kind(err) != NoGcloud {
		t.Errorf("no gcloud: %v", err)
	}
	if err := missing.Counts(&Bucket{Name: "b", ProjectNumber: "1"}); Kind(err) != NoGcloud {
		t.Errorf("counts without gcloud: %v", err)
	}
	if err := (&Live{}).Counts(&Bucket{Name: "b"}); Kind(err) != Other {
		t.Errorf("no project: %v", err)
	}
	if err := (&Live{NoMetrics: true}).Counts(&Bucket{}); Kind(err) != Skipped {
		t.Errorf("skipped: %v", err)
	}
}

func TestMonitoringErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{403, `{"error":{"status":"PERMISSION_DENIED"}}`, Denied},
		{403, `{"error":{"message":"Cloud Monitoring API has not been used in project 1","status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`, APIOff},
		{401, `{}`, NotSignedIn},
		{500, `oops`, Other},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		l := &Live{HTTP: srv.Client(), Monitoring: srv.URL, Run: fakeRun(t, map[string]string{"auth print-access-token": "test-token"})}
		err := l.Counts(&Bucket{Name: "b", ProjectNumber: "1"})
		if Kind(err) != c.want {
			t.Errorf("HTTP %d %s: got %v, want %s", c.status, c.body, err, c.want)
		}
		var le *LookupError
		if c.want == Denied && (!errors.As(err, &le) || le.Permission != "monitoring.timeSeries.list") {
			t.Errorf("denied must name monitoring.timeSeries.list: %v", err)
		}
		srv.Close()
	}
	// No points (a new bucket): no data, not a failure to hide.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()
	l := &Live{HTTP: srv.Client(), Monitoring: srv.URL, Run: fakeRun(t, map[string]string{"auth print-access-token": "test-token"})}
	if err := l.Counts(&Bucket{Name: "b", ProjectNumber: "1"}); Kind(err) != NoData {
		t.Errorf("empty: %v", err)
	}
}

func TestGcloudProps(t *testing.T) {
	// gcloud's own files, in its order: installation properties, the active configuration, then
	// CLOUDSDK_STORAGE_* variables. No gcloud is run.
	sdk, cfg := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(sdk, "bin"), 0o755)
	gcloud := filepath.Join(sdk, "bin", "gcloud")
	os.WriteFile(gcloud, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	os.WriteFile(filepath.Join(sdk, "properties"), []byte("[storage]\nresumable_threshold = 8Mi\nsliced_object_download_threshold = 1Gi\n"), 0o644)
	os.MkdirAll(filepath.Join(cfg, "configurations"), 0o755)
	os.WriteFile(filepath.Join(cfg, "active_config"), []byte("work\n"), 0o644)
	os.WriteFile(filepath.Join(cfg, "configurations", "config_work"), []byte("[core]\nproject = p\nresumable_threshold = no\n\n[storage]\nparallel_composite_upload_enabled = False\nresumable_threshold = 16Mi\n"), 0o644)
	os.WriteFile(filepath.Join(cfg, "configurations", "config_other"), []byte("[storage]\nresumable_threshold = 99Mi\n"), 0o644)
	t.Setenv("GCOST_GCLOUD", gcloud)
	t.Setenv("CLOUDSDK_CONFIG", cfg)
	t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "")
	t.Setenv("CLOUDSDK_STORAGE_SLICED_OBJECT_DOWNLOAD_MAX_COMPONENTS", "4")

	called := false
	l := &Live{Run: func(args ...string) ([]byte, error) { called = true; return nil, errors.New("no") }}
	p := l.Gcloud()
	want := map[string]string{"parallel_composite_upload_enabled": "False", "resumable_threshold": "16Mi",
		"sliced_object_download_threshold": "1Gi", "sliced_object_download_max_components": "4"}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, p[k], v, p)
		}
	}
	if called {
		t.Error("reading properties must not run gcloud")
	}
	t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "other")
	if got := ReadGcloudProps()["resumable_threshold"]; got != "99Mi" {
		t.Errorf("CLOUDSDK_ACTIVE_CONFIG_NAME: %q", got)
	}
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	t.Setenv("GCOST_GCLOUD", filepath.Join(t.TempDir(), "missing"))
	if got := ReadGcloudProps(); len(got) != 1 { // only the CLOUDSDK_STORAGE_ variable
		t.Errorf("no files must give only the variables, not fail: %v", got)
	}
}

func TestTerraform(t *testing.T) {
	b := TerraformBucket("../../testdata", "lab-photos")
	if b == nil || b.Class != "ARCHIVE" || b.Location.Name != "us-central1" || !b.ClassKnown || !b.LocationKnown {
		t.Fatalf("%+v", b)
	}
	s := TerraformBucket("../../testdata", "lab-site")
	if s == nil || s.Class != "STANDARD" || s.Location.Type != "multi-region" {
		t.Fatalf("defaults: %+v", s)
	}
	if TerraformBucket("../../testdata", "other") != nil {
		t.Error("found a bucket that isn't declared")
	}
}

func TestWalkLocal(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a", "1.jpg"), make([]byte, 100), 0o644)
	os.WriteFile(filepath.Join(dir, "a", "b", "2.jpg"), make([]byte, 50), 0o644)
	os.WriteFile(filepath.Join(dir, "top.txt"), make([]byte, 7), 0o644)
	l, err := WalkLocal([]string{filepath.Join(dir, "a")}, true)
	if err != nil || l.Files != 2 || l.Bytes != 150 {
		t.Fatalf("%+v %v", l, err)
	}
	l, _ = WalkLocal([]string{filepath.Join(dir, "a")}, false)
	if l.Files != 0 {
		t.Error("a directory without -r uploads nothing")
	}
	l, _ = WalkLocal([]string{filepath.Join(dir, "*.txt"), filepath.Join(dir, "nope")}, false)
	if l.Files != 1 || l.Bytes != 7 || len(l.Missing) != 1 {
		t.Errorf("%+v", l)
	}
}

// A tree bigger than the bounds: the walk stops, says so, and gives what it counted.
func TestWalkStopsAtItsBounds(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 50; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d", i)), []byte("x"), 0o644)
	}
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	for i := 0; i < 50; i++ {
		os.WriteFile(filepath.Join(dir, "sub", fmt.Sprintf("g%02d", i)), []byte("xx"), 0o644)
	}
	l, err := WalkLocal([]string{dir}, true)
	if err != nil || l.Truncated || l.Files != 100 || l.Bytes != 150 {
		t.Fatalf("whole walk: %+v %v", l, err)
	}
	defer func(n int) { MaxLocalEntries = n }(MaxLocalEntries)
	MaxLocalEntries = 20
	l, _ = WalkLocal([]string{dir}, true)
	if !l.Truncated || l.Files > 20 || l.Files == 0 || l.Stopped != "20 entries" {
		t.Fatalf("capped walk: files %d truncated %v stopped %q", l.Files, l.Truncated, l.Stopped)
	}
	MaxLocalEntries = 1_000_000
	defer func(d time.Duration) { MaxLocalWalk = d }(MaxLocalWalk)
	MaxLocalWalk = 0
	big := t.TempDir()
	for i := 0; i < 3000; i++ {
		os.WriteFile(filepath.Join(big, fmt.Sprintf("h%04d", i)), nil, 0o644)
	}
	l, _ = WalkLocal([]string{big}, true)
	if !l.Truncated || l.Files >= 3000 {
		t.Fatalf("timed walk: files %d truncated %v", l.Files, l.Truncated)
	}
}

// BenchmarkWalkLocal sizes a 10,000-file tree (100 folders of 100 files).
func BenchmarkWalkLocal(b *testing.B) {
	dir := b.TempDir()
	for i := 0; i < 100; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%03d", i))
		os.Mkdir(sub, 0o755)
		for j := 0; j < 100; j++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%03d", j)), []byte("x"), 0o644)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if l, _ := WalkLocal([]string{dir}, true); l.Files != 10000 {
			b.Fatal(l.Files)
		}
	}
}

func TestRule37UnreadableMetadata(t *testing.T) {
	b, err := ParseBucket("b", []byte(`{"location":"us-central1","locationType":"region","softDeletePolicy":{"retentionDurationSeconds":"bad"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if b.ClassKnown {
		t.Error("missing storageClass must not set ClassKnown=true")
	}
	if b.SoftDeleteDays != -1 {
		t.Errorf("unparseable softDeletePolicy must leave SoftDeleteDays=-1, got %v", b.SoftDeleteDays)
	}
	for _, raw := range []string{`{"storageClass":"STANDARD"}`, `{"size":"abc","storageClass":"STANDARD"}`, `{"size":"-5","storageClass":"STANDARD"}`} {
		if _, err := ParseObject("gs://b/o", []byte(raw)); err == nil {
			t.Errorf("ParseObject(%s): expected error for missing/invalid size", raw)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("filter"), "total_bytes") {
			w.Write([]byte(`{}`))
			return
		}
		w.Write(read(t, "timeseries-count.json"))
	}))
	defer srv.Close()
	l := &Live{HTTP: srv.Client(), Monitoring: srv.URL, Run: fakeRun(t, map[string]string{"auth print-access-token": "tok"})}
	bk := &Bucket{Name: "lab-photos", ProjectNumber: "1", Objects: -1, Bytes: -1, SoftDeleted: -1}
	if err := l.Counts(bk); err != nil {
		t.Fatal(err)
	}
	if bk.Objects != 70000 || bk.Bytes != -1 {
		t.Errorf("empty total_bytes with non-zero count must keep Bytes=-1, got objects=%d bytes=%d", bk.Objects, bk.Bytes)
	}
}
