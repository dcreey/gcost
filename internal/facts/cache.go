package facts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultCacheTTL is how long gcost reuses its own lookups (GCOST_CACHE_TTL, --cache-ttl).
const DefaultCacheTTL = 24 * time.Hour

// DeniedTTL is the most a "permission denied" (or "API off") answer is reused, so a permission
// granted since is seen soon.
const DeniedTTL = time.Hour

// ParseTTL reads a cache TTL: a Go duration (90m, 24h) or days (1d). 0 turns the cache off.
func ParseTTL(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(d, 64)
		if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, fmt.Errorf("cache TTL %q: not a number of days", s)
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("cache TTL %q: use a duration such as 24h, 90m or 1d", s)
	}
	return d, nil
}

// CacheTTLFromEnv is GCOST_CACHE_TTL, or DefaultCacheTTL.
func CacheTTLFromEnv() time.Duration {
	if v := os.Getenv("GCOST_CACHE_TTL"); v != "" {
		if d, err := ParseTTL(v); err == nil {
			return d
		}
	}
	return DefaultCacheTTL
}

// Cached is a Source that keeps the answers of another (gcost's own lookups: bucket settings,
// Monitoring counts, object metadata, gcloud's storage settings) under Dir, one small JSON file
// per question, for TTL. Access tokens are never written. A cache hit costs no gcloud call and
// no request, and the bill says the answer came from the cache and how old it is.
type Cached struct {
	Inner   Source
	Dir     string
	TTL     time.Duration // 0: neither read nor written
	Refresh bool          // ask again (and write), don't read
	Now     func() time.Time
	scope   string
}

type cacheEntry struct {
	Time  time.Time       `json:"time"`
	TTL   time.Duration   `json:"ttl,omitempty"` // shorter than the cache's for a denied answer
	Err   *LookupError    `json:"error,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

type countsValue struct {
	Objects, Bytes, SoftDeleted int64
	CountsAsOf                  string
}

// gcloudDir is gcloud's configuration folder.
func gcloudDir() string {
	if d := os.Getenv("CLOUDSDK_CONFIG"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("APPDATA"), "gcloud")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "gcloud")
}

// Scope identifies whose view of the cloud a lookup is: gcloud's configuration (the active
// configuration file, which names the account and project, and when it last changed) and every
// CLOUDSDK_ variable. Switching account or project starts a fresh cache, and finding it costs no
// gcloud call.
func Scope() string {
	h := sha256.New()
	dir := gcloudDir()
	fmt.Fprintln(h, dir, GcloudBin())
	active, _ := os.ReadFile(filepath.Join(dir, "active_config"))
	name := strings.TrimSpace(string(active))
	if name == "" {
		name = "default"
	}
	fmt.Fprintln(h, name)
	for _, f := range []string{filepath.Join(dir, "configurations", "config_"+name), filepath.Join(dir, "credentials.db"), filepath.Join(dir, "access_tokens.db")} {
		if st, err := os.Stat(f); err == nil {
			fmt.Fprintln(h, f, st.Size(), st.ModTime().UnixNano())
		}
	}
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CLOUDSDK_") {
			env = append(env, kv)
		}
	}
	sort.Strings(env)
	fmt.Fprintln(h, strings.Join(env, "\n"))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func (c *Cached) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// path is the file for a question: its kind, the bucket (so a bucket's entries can be dropped),
// and a hash of the scope and the question.
func (c *Cached) path(kind, bucket string, q ...string) string {
	if c.scope == "" {
		c.scope = Scope()
	}
	h := sha256.Sum256([]byte(c.scope + "\x00" + strings.Join(q, "\x00")))
	return filepath.Join(c.Dir, kind+"-"+safe(bucket)+"-"+hex.EncodeToString(h[:8])+".json")
}

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, strings.ToLower(s))
}

// get returns the entry for path if it's fresh, and how old it is. A file that doesn't parse
// counts as missing (and is replaced on the next write).
func (c *Cached) get(path string) (*cacheEntry, string) {
	if c.TTL <= 0 || c.Refresh {
		return nil, ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, ""
	}
	var e cacheEntry
	if json.Unmarshal(b, &e) != nil || e.Time.IsZero() || (e.Err == nil && len(e.Value) == 0) {
		return nil, ""
	}
	ttl := c.TTL
	if e.TTL > 0 && e.TTL < ttl {
		ttl = e.TTL
	}
	age := c.now().Sub(e.Time)
	if age < 0 || age >= ttl {
		return nil, ""
	}
	return &e, "from cache, " + Age(age) + " old"
}

// Age is a short age: 40s, 12m, 3h, 2d.
func Age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// put writes an answer atomically (a temporary file renamed over the old one), so parallel
// writers and a crash leave a whole file or none. Only successes and denied or API-off answers
// are kept; not found, not signed in, gcloud missing and network errors never are.
func (c *Cached) put(path string, v any, err error) {
	if c.TTL <= 0 {
		return
	}
	e := cacheEntry{Time: c.now()}
	if err != nil {
		le, ok := err.(*LookupError)
		if !ok || (le.Kind != Denied && le.Kind != APIOff) {
			return
		}
		e.Err, e.TTL = le, min(DeniedTTL, c.TTL)
	} else {
		b, merr := json.Marshal(v)
		if merr != nil {
			return
		}
		e.Value = b
	}
	b, _ := json.Marshal(e)
	if os.MkdirAll(c.Dir, 0o700) != nil {
		return
	}
	f, ferr := os.CreateTemp(c.Dir, ".tmp-*")
	if ferr != nil {
		return
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr != nil || cerr != nil {
		os.Remove(f.Name())
		return
	}
	if os.Rename(f.Name(), path) != nil {
		os.Remove(f.Name())
	}
}

func (c *Cached) Bucket(name string) (*Bucket, error) {
	p := c.path("bucket", name, "bucket", name)
	if e, age := c.get(p); e != nil {
		if e.Err != nil {
			return nil, e.Err
		}
		var b Bucket
		if json.Unmarshal(e.Value, &b) == nil && b.Name == name {
			b.LookupOps, b.FromCache = 0, age
			b.Source += " (" + age + ")"
			return &b, nil
		}
	}
	b, err := c.Inner.Bucket(name)
	if err == nil {
		c.put(p, b, nil) // before Counts adds to it
	} else {
		c.put(p, nil, err)
	}
	return b, err
}

func (c *Cached) Counts(b *Bucket) error {
	p := c.path("counts", b.Name, "counts", b.ProjectNumber, b.Name)
	if e, age := c.get(p); e != nil {
		if e.Err != nil {
			return e.Err
		}
		var v countsValue
		if json.Unmarshal(e.Value, &v) == nil {
			b.Objects, b.Bytes, b.SoftDeleted, b.CountsAsOf = v.Objects, v.Bytes, v.SoftDeleted, v.CountsAsOf
			b.CountsCached = age
			b.Source += "; object counts from Cloud Monitoring (" + age + ")"
			return nil
		}
	}
	err := c.Inner.Counts(b)
	if err == nil {
		c.put(p, countsValue{b.Objects, b.Bytes, b.SoftDeleted, b.CountsAsOf}, nil)
	} else {
		c.put(p, nil, err)
	}
	return err
}

func (c *Cached) Object(u string) (*Object, error) {
	bucket, _, _ := strings.Cut(strings.TrimPrefix(u, "gs://"), "/")
	p := c.path("object", bucket, "object", u)
	if e, age := c.get(p); e != nil {
		if e.Err != nil {
			return nil, e.Err
		}
		var o Object
		if json.Unmarshal(e.Value, &o) == nil && o.URL == u {
			o.FromCache = age
			return &o, nil
		}
	}
	o, err := c.Inner.Object(u)
	if err == nil {
		c.put(p, o, nil)
	} else {
		c.put(p, nil, err)
	}
	return o, err
}

func (c *Cached) Gcloud() map[string]string {
	p := c.path("config", "", "gcloud storage properties")
	if e, _ := c.get(p); e != nil && e.Err == nil {
		var m map[string]string
		if json.Unmarshal(e.Value, &m) == nil {
			return m
		}
	}
	m := c.Inner.Gcloud()
	c.put(p, m, nil)
	return m
}

func (c *Cached) Terraform(name string) *Bucket { return c.Inner.Terraform(name) }

func (c *Cached) Local(paths []string, recursive bool) (*Local, error) {
	return c.Inner.Local(paths, recursive)
}

// Forget drops what the cache holds about a bucket (after gcost runs a command that changes it).
func (c *Cached) Forget(bucket string) {
	for _, kind := range []string{"bucket", "counts", "object"} {
		m, _ := filepath.Glob(filepath.Join(c.Dir, kind+"-"+safe(bucket)+"-*.json"))
		for _, f := range m {
			os.Remove(f)
		}
	}
}

// ClearCache removes every cached lookup under dir.
func ClearCache(dir string) (int, error) {
	m, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range m {
		if os.Remove(f) == nil {
			n++
		}
	}
	tmp, _ := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	for _, f := range tmp {
		os.Remove(f)
	}
	return n, nil
}
