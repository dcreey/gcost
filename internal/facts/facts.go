// Package facts gathers what an estimate needs without listing any bucket:
// local files (walked on disk, free), bucket metadata (one Class B get via gcloud),
// object counts and bytes (Cloud Monitoring's free bucket metrics), and gcloud's own settings.
package facts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/realbin"
)

// Bucket is what gcost knows about a bucket.
type Bucket struct {
	Name           string           `json:"name"`
	Location       pricing.Location `json:"location"`
	Class          string           `json:"defaultStorageClass"`
	HNS            bool             `json:"hierarchicalNamespace,omitempty"`
	Autoclass      bool             `json:"autoclass,omitempty"`
	Turbo          bool             `json:"turboReplication,omitempty"`
	SoftDeleteDays float64          `json:"softDeleteDays"` // -1: unknown
	Retention      bool             `json:"retentionPolicy,omitempty"`
	EventHold      bool             `json:"defaultEventBasedHold,omitempty"`
	ProjectNumber  string           `json:"projectNumber,omitempty"`
	Objects        int64            `json:"objects"`     // live + noncurrent; -1: unknown
	Bytes          int64            `json:"bytes"`       // -1: unknown
	SoftDeleted    int64            `json:"softDeleted"` // -1: unknown
	CountsAsOf     string           `json:"countsAsOf,omitempty"`
	ClassKnown     bool             `json:"classKnown"`
	LocationKnown  bool             `json:"locationKnown"`
	Source         string           `json:"source"`                 // how gcost learned this
	LookupOps      int              `json:"lookupOps"`              // Class B operations gcost spent learning it
	FromCache      string           `json:"fromCache,omitempty"`    // "from cache, 3h old" for the settings
	CountsCached   string           `json:"countsCached,omitempty"` // the same, for the object counts
}

// Object is a single cloud object.
type Object struct {
	URL     string    `json:"url"`
	Size    int64     `json:"size"`
	Class   string    `json:"storageClass"`
	Created time.Time `json:"created"`
	// FromCache is "from cache, 3h old" when the cache answered (no gcloud call, nothing billed).
	FromCache string `json:"fromCache,omitempty"`
}

// Local is a set of local files.
type Local struct {
	Files   int64    `json:"files"`
	Bytes   int64    `json:"bytes"`
	Sizes   []int64  `json:"-"`
	Assumed bool     `json:"assumed,omitempty"` // from --local-files/--local-bytes, not the disk
	Missing []string `json:"missing,omitempty"`
	// Truncated: the walk stopped at MaxLocalEntries or MaxLocalWalk, so Files and Bytes are a
	// lower bound. Stopped says which.
	Truncated bool   `json:"truncated,omitempty"`
	Stopped   string `json:"stopped,omitempty"`
}

// Source answers questions about the world. The real one calls gcloud; tests use fakes.
type Source interface {
	Bucket(name string) (*Bucket, error) // bucket metadata only (one Class B get)
	Counts(b *Bucket) error              // fills Objects, Bytes, SoftDeleted, CountsAsOf from Cloud Monitoring
	Terraform(name string) *Bucket       // the bucket as declared in local Terraform files, or nil
	Object(u string) (*Object, error)
	Local(paths []string, recursive bool) (*Local, error)
	Gcloud() map[string]string             // gcloud storage/* properties the user set
	DryRun(args []string) (*DryRun, error) // bq query --dry_run
}

// Runner runs gcloud and returns stdout.
type Runner func(args ...string) ([]byte, error)

// GcloudBin is the gcloud gcost runs: GCOST_GCLOUD (a path), or the first gcloud on PATH that
// isn't gcost's own wrapper (realbin.Find), so gcost's lookups never go through the wrapper. If
// there is none, it returns a name no PATH holds, so running it fails as not installed instead of
// finding the wrapper.
func GcloudBin() string {
	if p, err := realbin.Find("gcloud"); err == nil {
		return p
	}
	return "gcloud-not-installed"
}

// ExecRunner runs the real gcloud.
func ExecRunner(args ...string) ([]byte, error) { return realbin.Run("gcloud", args...) }

// Live is the real Source.
type Live struct {
	Run        Runner
	HTTP       *http.Client
	Monitoring string // base URL, for tests
	NoMetrics  bool
	cache      map[string]*Bucket
	props      map[string]string
}

// NewLive returns a Source that uses gcloud and Cloud Monitoring.
func NewLive() *Live {
	return &Live{Run: ExecRunner, HTTP: &http.Client{Timeout: 20 * time.Second}, Monitoring: monitoringURL()}
}

// monitoringURL is Cloud Monitoring, or GCOST_MONITORING_URL for the integration tests. The
// override is accepted only for a server on this machine, so the access token never goes elsewhere.
func monitoringURL() string {
	if v := os.Getenv("GCOST_MONITORING_URL"); v != "" {
		if u, err := url.Parse(v); err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
			return strings.TrimSuffix(v, "/")
		}
	}
	return "https://monitoring.googleapis.com"
}

type rawBucket struct {
	Location              string `json:"location"`
	LocationType          string `json:"locationType"`
	StorageClass          string `json:"storageClass"`
	ProjectNumber         string `json:"projectNumber"`
	Rpo                   string `json:"rpo"`
	DefaultEventBasedHold bool   `json:"defaultEventBasedHold"`
	Autoclass             *struct {
		Enabled bool `json:"enabled"`
	} `json:"autoclass"`
	HierarchicalNamespace *struct {
		Enabled bool `json:"enabled"`
	} `json:"hierarchicalNamespace"`
	SoftDeletePolicy *struct {
		RetentionDurationSeconds string `json:"retentionDurationSeconds"`
	} `json:"softDeletePolicy"`
	RetentionPolicy *struct {
		RetentionPeriod string `json:"retentionPeriod"`
	} `json:"retentionPolicy"`
}

// ParseBucket reads `gcloud storage buckets describe --raw --format=json` output.
func ParseBucket(name string, b []byte) (*Bucket, error) {
	var r rawBucket
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("bucket %s: %w", name, err)
	}
	if r.Location == "" {
		return nil, fmt.Errorf("bucket %s: no location in gcloud's answer", name)
	}
	bk := &Bucket{
		Name: name, Location: pricing.ParseLocation(r.Location, r.LocationType),
		Class: pricing.NormalizeClass(r.StorageClass), ProjectNumber: r.ProjectNumber,
		Turbo: r.Rpo == "ASYNC_TURBO", EventHold: r.DefaultEventBasedHold,
		HNS:            r.HierarchicalNamespace != nil && r.HierarchicalNamespace.Enabled,
		Autoclass:      r.Autoclass != nil && r.Autoclass.Enabled,
		Retention:      r.RetentionPolicy != nil && r.RetentionPolicy.RetentionPeriod != "" && r.RetentionPolicy.RetentionPeriod != "0",
		SoftDeleteDays: 0, Objects: -1, Bytes: -1, SoftDeleted: -1,
		ClassKnown: r.StorageClass != "", LocationKnown: true,
		Source: "gcloud storage buckets describe", LookupOps: 1,
	}
	if r.SoftDeletePolicy != nil {
		if s, err := strconv.ParseFloat(r.SoftDeletePolicy.RetentionDurationSeconds, 64); err == nil && s >= 0 {
			bk.SoftDeleteDays = s / 86400
		} else {
			bk.SoftDeleteDays = -1
		}
	}
	return bk, nil
}

// Bucket describes a bucket (one Class B operation) and reads its object counts from Cloud Monitoring.
func (l *Live) Bucket(name string) (*Bucket, error) {
	if b, ok := l.cache[name]; ok {
		return b, nil
	}
	out, err := l.Run("storage", "buckets", "describe", "gs://"+name, "--raw", "--format=json")
	if err != nil {
		return nil, Classify(err, "storage.buckets.get")
	}
	b, err := ParseBucket(name, out)
	if err != nil {
		return nil, err
	}
	if l.cache == nil {
		l.cache = map[string]*Bucket{}
	}
	l.cache[name] = b
	return b, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

type tsResponse struct {
	TimeSeries []struct {
		Metric struct {
			Labels map[string]string `json:"labels"`
		} `json:"metric"`
		Points []struct {
			Interval struct {
				EndTime string `json:"endTime"`
			} `json:"interval"`
			Value struct {
				Int64Value  string  `json:"int64Value"`
				DoubleValue float64 `json:"doubleValue"`
			} `json:"value"`
		} `json:"points"`
	} `json:"timeSeries"`
}

// SumLatest adds the newest point of each series, split by the v2 "type" label.
func SumLatest(r *tsResponse) (live, softDeleted float64, asOf string) {
	for _, ts := range r.TimeSeries {
		if len(ts.Points) == 0 {
			continue
		}
		p := ts.Points[0] // the API returns points newest first
		v := p.Value.DoubleValue
		if p.Value.Int64Value != "" {
			n, _ := strconv.ParseFloat(p.Value.Int64Value, 64)
			v = n
		}
		if p.Interval.EndTime > asOf {
			asOf = p.Interval.EndTime
		}
		switch ts.Metric.Labels["type"] {
		case "soft-deleted-object":
			softDeleted += v
		case "multipart-upload":
		default:
			live += v
		}
	}
	return
}

// ParseTimeSeries reads a timeSeries.list response.
func ParseTimeSeries(b []byte) (*tsResponse, error) {
	var r tsResponse
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Counts reads the bucket's object count and bytes from Cloud Monitoring (free up to 1M series a month).
func (l *Live) Counts(b *Bucket) error {
	if l.NoMetrics {
		return &LookupError{Kind: Skipped, Msg: "metrics lookups turned off"}
	}
	if b.ProjectNumber == "" {
		return &LookupError{Kind: Other, Msg: "the bucket's project is unknown"}
	}
	tok, err := l.Run("auth", "print-access-token")
	if err != nil {
		return Classify(err, "")
	}
	token := strings.TrimSpace(string(tok))
	query := func(metric string) (*tsResponse, error) {
		now := time.Now().UTC()
		q := url.Values{
			"filter":             {fmt.Sprintf(`metric.type="storage.googleapis.com/%s" AND resource.labels.bucket_name="%s"`, metric, b.Name)},
			"interval.startTime": {now.Add(-48 * time.Hour).Format(time.RFC3339)},
			"interval.endTime":   {now.Format(time.RFC3339)},
		}
		req, _ := http.NewRequest("GET", l.Monitoring+"/v3/projects/"+b.ProjectNumber+"/timeSeries?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := l.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if resp.StatusCode != 200 {
			return nil, ClassifyHTTP(resp.StatusCode, string(body), "monitoring.timeSeries.list")
		}
		return ParseTimeSeries(body)
	}
	cnt, err := query("storage/v2/total_count")
	if err != nil {
		return err
	}
	byt, err := query("storage/v2/total_bytes")
	if err != nil {
		return err
	}
	if len(cnt.TimeSeries) == 0 {
		return &LookupError{Kind: NoData, Msg: "no metric points in the last 48 hours (a new or empty bucket, or metrics not yet published)"}
	}
	n, sd, asOf := SumLatest(cnt)
	b.Objects, b.SoftDeleted, b.CountsAsOf = int64(n), int64(sd), asOf
	if len(byt.TimeSeries) > 0 || n == 0 {
		by, _, _ := SumLatest(byt)
		b.Bytes = int64(by)
	} else {
		b.Bytes = -1
	}
	b.Source += "; object counts from Cloud Monitoring storage/v2/total_count, total_bytes"
	return nil
}

type rawObject struct {
	Size         string `json:"size"`
	StorageClass string `json:"storageClass"`
	TimeCreated  string `json:"timeCreated"`
}

// ParseObject reads `gcloud storage objects describe --raw --format=json` output.
func ParseObject(u string, b []byte) (*Object, error) {
	var r rawObject
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("object %s: %w", u, err)
	}
	size, err := strconv.ParseInt(r.Size, 10, 64)
	if err != nil || size < 0 {
		return nil, fmt.Errorf("object %s: unreadable size %q", u, r.Size)
	}
	t, _ := time.Parse(time.RFC3339, r.TimeCreated)
	return &Object{URL: u, Size: size, Class: pricing.NormalizeClass(r.StorageClass), Created: t}, nil
}

// Object describes one object (one Class B operation).
func (l *Live) Object(u string) (*Object, error) {
	out, err := l.Run("storage", "objects", "describe", u, "--raw", "--format=json")
	if err != nil {
		return nil, Classify(err, "storage.objects.get")
	}
	return ParseObject(u, out)
}

// Terraform finds the bucket in Terraform files under the working directory.
func (l *Live) Terraform(name string) *Bucket {
	wd, err := os.Getwd()
	if err != nil {
		return nil
	}
	return TerraformBucket(wd, name)
}

// Gcloud returns the user's storage/* gcloud properties. It reads gcloud's own property files
// rather than running `gcloud config list`: the answer is the same, but starting gcloud (Python)
// takes about 200 ms, and reading two small files takes well under one.
func (l *Live) Gcloud() map[string]string {
	if l.props == nil {
		l.props = ReadGcloudProps()
	}
	return l.props
}

// ReadGcloudProps reads the storage section of gcloud's properties in gcloud's order: the
// installation's properties file, then the active configuration (CLOUDSDK_ACTIVE_CONFIG_NAME,
// else active_config, else "default"), then CLOUDSDK_STORAGE_* variables.
func ReadGcloudProps() map[string]string { return ReadGcloudSection("storage") }

// ReadGcloudSection reads one section of gcloud's properties (storage, core, compute), the same way.
func ReadGcloudSection(section string) map[string]string {
	props := map[string]string{}
	if root := sdkRoot(); root != "" {
		readSection(filepath.Join(root, "properties"), section, props)
	}
	dir := gcloudDir()
	name := os.Getenv("CLOUDSDK_ACTIVE_CONFIG_NAME")
	if name == "" {
		b, _ := os.ReadFile(filepath.Join(dir, "active_config"))
		name = strings.TrimSpace(string(b))
	}
	if name == "" {
		name = "default"
	}
	readSection(filepath.Join(dir, "configurations", "config_"+name), section, props)
	pre := "CLOUDSDK_" + strings.ToUpper(section) + "_"
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, pre) {
			props[strings.ToLower(strings.TrimPrefix(k, pre))] = v
		}
	}
	return props
}

// sdkRoot is the gcloud installation's root (the folder above bin/), or "" if gcloud isn't found.
func sdkRoot() string {
	bin, err := exec.LookPath(GcloudBin())
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(bin); err == nil {
		bin = real
	}
	return filepath.Dir(filepath.Dir(bin))
}

// readSection adds the keys of one [section] of an INI file (gcloud's format) to props.
func readSection(path, section string, props map[string]string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[':
			in = strings.EqualFold(strings.Trim(line, "[] \t"), section)
		case in:
			if k, v, ok := strings.Cut(line, "="); ok {
				props[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
}

// Local walks local paths (free). Wildcards are expanded with filepath.Glob.
func (l *Live) Local(paths []string, recursive bool) (*Local, error) {
	return WalkLocal(paths, recursive)
}

// Bounds on walking local files. Walking is free, but a huge tree mustn't stall an agent: past
// these gcost stops, reports what it counted as a lower bound and lowers its confidence. Variables
// so the tests can shrink them.
var (
	MaxLocalEntries = 1_000_000       // directory entries visited
	MaxLocalWalk    = 2 * time.Second // time spent walking
	errStop         = errors.New("stop")
	// WalkWorkers is how many directories are read at once. Sizing files is lstat calls, which
	// the kernel serializes per volume past a few threads: on an APFS SSD 100,000 files take
	// about 117 ms with 1 worker, 78 ms with 4 and 85 ms with 8.
	WalkWorkers = 4
)

// WalkLocal sizes local files. Directories are read in parallel (sizing a file is one lstat, and
// on a big tree those dominate), in batches, so one huge flat directory can't hold it past its
// bounds.
func WalkLocal(paths []string, recursive bool) (*Local, error) {
	out := &Local{}
	start := time.Now()
	maxEntries := MaxLocalEntries
	if n, err := strconv.Atoi(os.Getenv("GCOST_MAX_LOCAL_FILES")); err == nil && n > 0 {
		maxEntries = n // a lower bound for a slow disk, or for testing; past it the count is unknown
	}
	var seen atomic.Int64
	var stopped atomic.Bool
	var mu sync.Mutex // guards out
	stop := func(why string) {
		if stopped.CompareAndSwap(false, true) {
			mu.Lock()
			out.Truncated, out.Stopped = true, why
			mu.Unlock()
		}
	}
	tick := func() error {
		if stopped.Load() {
			return errStop
		}
		n := seen.Add(1)
		if n > int64(maxEntries) {
			stop(fmt.Sprintf("%d entries", maxEntries))
			return errStop
		}
		if n%1024 == 0 && time.Since(start) > MaxLocalWalk {
			stop(MaxLocalWalk.String())
			return errStop
		}
		return nil
	}
	merge := func(files, bytes int64, sizes []int64) {
		mu.Lock()
		out.Files += files
		out.Bytes += bytes
		out.Sizes = append(out.Sizes, sizes...)
		mu.Unlock()
	}
	add := func(size int64) { merge(1, size, []int64{size}) }

	// At most `workers` directories are read at once; a directory found when all are busy is read
	// by the goroutine that found it, so the walk never waits on itself.
	workers := min(WalkWorkers, runtime.GOMAXPROCS(0))
	sem := make(chan struct{}, max(workers-1, 0)) // the calling goroutine is one of them
	var wg sync.WaitGroup
	var walk func(dir string)
	walk = func(dir string) {
		f, err := os.Open(dir)
		if err != nil {
			return
		}
		defer f.Close()
		var files, bytes int64
		var sizes []int64
		defer func() { merge(files, bytes, sizes) }()
		for {
			batch, err := f.ReadDir(1024)
			for _, d := range batch {
				if tick() != nil {
					return
				}
				switch {
				case d.Type().IsRegular():
					if info, err := d.Info(); err == nil {
						files, bytes = files+1, bytes+info.Size()
						sizes = append(sizes, info.Size())
					}
				case d.IsDir():
					path := filepath.Join(dir, d.Name())
					select {
					case sem <- struct{}{}:
						wg.Add(1)
						go func() {
							defer func() { <-sem; wg.Done() }()
							walk(path)
						}()
					default:
						walk(path)
					}
				case d.Type()&fs.ModeSymlink != 0:
					if info, err := os.Stat(filepath.Join(dir, d.Name())); err == nil && info.Mode().IsRegular() {
						files, bytes = files+1, bytes+info.Size()
						sizes = append(sizes, info.Size())
					}
				}
			}
			if err != nil || len(batch) == 0 {
				return
			}
		}
	}
	for _, p := range paths {
		p = strings.TrimPrefix(p, "file://")
		matches := []string{p}
		if strings.ContainsAny(p, "*?[") {
			m, err := filepath.Glob(p)
			if err != nil {
				return nil, err
			}
			matches = m
		}
		if len(matches) == 0 {
			out.Missing = append(out.Missing, p)
		}
		for _, m := range matches {
			if err := tick(); err != nil {
				return out, nil
			}
			st, err := os.Stat(m)
			if err != nil {
				out.Missing = append(out.Missing, m)
				continue
			}
			if !st.IsDir() {
				add(st.Size())
				continue
			}
			if !recursive {
				continue // gcloud skips directories without -r
			}
			walk(m)
			wg.Wait()
			if stopped.Load() {
				return out, nil
			}
		}
	}
	return out, nil
}
