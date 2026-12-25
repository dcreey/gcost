package facts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func cached(t *testing.T, f *Fake, ttl time.Duration, now *time.Time) *Cached {
	t.Helper()
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	return &Cached{Inner: f, Dir: filepath.Join(t.TempDir(), "cache"), TTL: ttl, Now: func() time.Time { return *now }}
}

func cacheFake() *Fake {
	return &Fake{Buckets: map[string]*Bucket{"b": {Name: "b", Class: "ARCHIVE", ClassKnown: true, ProjectNumber: "7", SoftDeleteDays: -1, Objects: -1, Bytes: -1, SoftDeleted: -1, LookupOps: 1, Source: "gcloud storage buckets describe"}},
		Count:   map[string][3]int64{"b": {10, 1000, 0}},
		Objects: map[string]*Object{"gs://b/o": {URL: "gs://b/o", Size: 5, Class: "ARCHIVE"}},
		Props:   map[string]string{"parallel_composite_upload_enabled": "False"}}
}

func ask(c *Cached) (*Bucket, error) {
	b, err := c.Bucket("b")
	if err == nil {
		err = c.Counts(b)
	}
	c.Object("gs://b/o")
	c.Gcloud()
	return b, err
}

func TestCacheHitMissExpiry(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f := cacheFake()
	c := cached(t, f, 24*time.Hour, &now)
	if _, err := ask(c); err != nil {
		t.Fatal(err)
	}
	if len(f.Calls) != 3 {
		t.Fatalf("first run: %v", f.Calls)
	}
	now = now.Add(3 * time.Hour)
	f.Calls = nil
	c2 := &Cached{Inner: f, Dir: c.Dir, TTL: c.TTL, Now: c.Now}
	b, err := ask(c2)
	if err != nil || len(f.Calls) != 0 {
		t.Fatalf("hit: calls %v err %v", f.Calls, err)
	}
	// Unknowns stay unknown (-1, not 0); the project survives; nothing billed for the hit.
	if b.SoftDeleteDays != -1 || b.ProjectNumber != "7" || b.Objects != 10 || b.LookupOps != 0 ||
		b.FromCache != "from cache, 3h old" || b.CountsCached != "from cache, 3h old" || !strings.Contains(b.Source, "(from cache, 3h old)") {
		t.Fatalf("cached bucket: %+v", b)
	}
	if o, _ := c2.Object("gs://b/o"); o.FromCache == "" || o.Size != 5 {
		t.Fatalf("cached object: %+v", o)
	}
	now = now.Add(21 * time.Hour) // 24h: expired
	ask(c2)
	if len(f.Calls) != 3 {
		t.Fatalf("after the TTL: %v", f.Calls)
	}
}

func TestCacheTTLZeroAndRefresh(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f := cacheFake()
	c := cached(t, f, 0, &now)
	ask(c)
	ask(c)
	if len(f.Calls) != 6 {
		t.Fatalf("TTL 0 must look up every time: %v", f.Calls)
	}
	if _, err := os.Stat(c.Dir); err == nil {
		t.Fatal("TTL 0 wrote the cache")
	}
	c.TTL = time.Hour
	ask(c) // fills it
	f.Calls = nil
	c.Refresh = true
	f.Buckets["b"].Class = "STANDARD"
	b, _ := ask(c)
	if len(f.Calls) != 3 || b.Class != "STANDARD" {
		t.Fatalf("--refresh: %v %s", f.Calls, b.Class)
	}
	c.Refresh = false
	f.Calls = nil
	if b, _ := ask(c); len(f.Calls) != 0 || b.Class != "STANDARD" {
		t.Fatalf("--refresh must refill the cache: %v %s", f.Calls, b.Class)
	}
	if n, err := ClearCache(c.Dir); err != nil || n != 4 {
		t.Fatalf("clear: %d %v", n, err)
	}
	ask(c)
	if len(f.Calls) != 3 {
		t.Fatalf("after clear: %v", f.Calls)
	}
}

func TestCacheFailures(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f := cacheFake()
	f.BucketErr = map[string]error{"b": ErrDenied("storage.buckets.get")}
	c := cached(t, f, 24*time.Hour, &now)
	c.Bucket("b")
	now = now.Add(30 * time.Minute)
	if _, err := c.Bucket("b"); Kind(err) != Denied || len(f.Calls) != 1 {
		t.Fatalf("a denial is kept for a while: %v %v", err, f.Calls)
	}
	now = now.Add(31 * time.Minute)
	delete(f.BucketErr, "b")
	if _, err := c.Bucket("b"); err != nil || len(f.Calls) != 2 {
		t.Fatalf("a denial is kept at most %v: %v %v", DeniedTTL, err, f.Calls)
	}
	// Not found, not signed in and network errors are never kept.
	for _, e := range []error{&LookupError{Kind: NotFound}, &LookupError{Kind: NotSignedIn}, os.ErrDeadlineExceeded} {
		f.BucketErr = map[string]error{"x": e}
		n := len(f.Calls)
		c.Bucket("x")
		c.Bucket("x")
		if len(f.Calls) != n+2 {
			t.Errorf("%v was cached", e)
		}
	}
}

func TestCorruptCacheFileIsReplaced(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f := cacheFake()
	c := cached(t, f, time.Hour, &now)
	p := c.path("bucket", "b", "bucket", "b")
	os.MkdirAll(c.Dir, 0o700)
	os.WriteFile(p, []byte(`{"time":"2026-12-24T11:59:00Z","value":{"na`), 0o600)
	if b, err := c.Bucket("b"); err != nil || b.Class != "ARCHIVE" || len(f.Calls) != 1 {
		t.Fatalf("%+v %v %v", b, err, f.Calls)
	}
	var e cacheEntry
	if raw, _ := os.ReadFile(p); json.Unmarshal(raw, &e) != nil {
		t.Fatalf("not replaced: %s", raw)
	}
}

func TestCacheParallelWriters(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &Cached{Inner: cacheFake(), Dir: dir, TTL: time.Hour, Refresh: true, Now: func() time.Time { return now }}
			for j := 0; j < 20; j++ {
				ask(c)
			}
		}()
	}
	wg.Wait()
	f := cacheFake()
	c := &Cached{Inner: f, Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }}
	if _, err := ask(c); err != nil || len(f.Calls) != 0 {
		t.Fatalf("after parallel writes: %v %v", err, f.Calls)
	}
	if tmp, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(tmp) > 0 {
		t.Errorf("temporary files left: %v", tmp)
	}
}

func TestParseTTL(t *testing.T) {
	for in, want := range map[string]time.Duration{"0": 0, "24h": 24 * time.Hour, "90m": 90 * time.Minute, "1d": 24 * time.Hour, "0.5d": 12 * time.Hour} {
		if got, err := ParseTTL(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	if _, err := ParseTTL("soon"); err == nil {
		t.Error("soon")
	}
}
