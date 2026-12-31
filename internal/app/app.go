// Package app wires prices, rules and facts into an estimate. Shared by the CLI, the hook and the MCP server.
package app

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/pricing"
	"github.com/dcreey/gcost/internal/rates"
	"github.com/dcreey/gcost/internal/rules"
)

// Version is set at release time with -ldflags "-X github.com/dcreey/gcost/internal/app.Version=v1.2.3".
var Version = "dev"

// CacheDir is where gcost keeps its lookups: $GCOST_HOME/cache.
func CacheDir() (string, error) {
	d, err := ledger.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "cache"), nil
}

// UserPricesPath is where `gcost update` writes fresher prices.
func UserPricesPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "gcost", "prices.json")
}

// LoadPrices returns the newer of the embedded prices and the user's updated copy.
func LoadPrices() (*pricing.Prices, string, error) {
	emb, err := catalog.Parse(data.Prices)
	if err != nil {
		return nil, "", err
	}
	best, src := emb, "embedded"
	if p := UserPricesPath(); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			if u, err := catalog.Parse(b); err == nil && u.FetchedTime().After(emb.FetchedTime()) {
				best, src = u, p
			}
		}
	}
	return pricing.New(best), src, nil
}

// LoadRules reads the embedded ops.yaml.
func LoadRules() (*rules.Ops, error) { return rules.Parse(data.Ops) }

// Flags are gcost's own options.
type Flags struct {
	Yes     bool
	JSON    bool
	MaxCost float64        // negative: not set
	DryRun  bool           // estimate only: runs nothing, records nothing (--dry-run, --no-hold)
	Budget  []ledger.Limit // from --budget: added to GCOST_BUDGET's limits, so it can only tighten them
	Ov      estimate.Overrides
	// CacheTTL is how long gcost reuses its own lookups (GCOST_CACHE_TTL, --cache-ttl; 0: off).
	CacheTTL time.Duration
	Refresh  bool // --refresh: look up again, ignoring the cache (and refill it)
}

// DefaultFlags reads GCOST_MAX.
func DefaultFlags() Flags {
	f := Flags{MaxCost: -1, Ov: estimate.DefaultOverrides(), CacheTTL: facts.CacheTTLFromEnv()}
	if d, err := time.ParseDuration(os.Getenv("GCOST_RUNNING_HORIZON")); err == nil && d > 0 {
		f.Ov.Horizon = d
	}
	if v := os.Getenv("GCOST_MAX"); v != "" {
		if n, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64); err == nil && n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) {
			f.MaxCost = n
		}
	}
	return f
}

// ParseFlags reads gcost's flags from the front of args and returns the rest.
func ParseFlags(args []string, f *Flags) ([]string, error) {
	i := 0
	val := func(name string) (string, error) {
		a := args[i]
		if _, v, ok := strings.Cut(a, "="); ok {
			return v, nil
		}
		if i+1 >= len(args) {
			return "", fmt.Errorf("%s needs a value", name)
		}
		i++
		return args[i], nil
	}
	num := func(name string) (int64, error) {
		v, err := val(name)
		if err != nil {
			return 0, err
		}
		n, err := parseCount(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %v", name, err)
		}
		return n, nil
	}
	for ; i < len(args); i++ {
		a := args[i]
		name, _, _ := strings.Cut(a, "=")
		var err error
		switch name {
		case "--":
			return args[i+1:], nil
		case "--yes", "-y":
			f.Yes = true
		case "--json":
			f.JSON = true
		case "--offline":
			f.Ov.NoLookup = true
		case "--refresh":
			f.Refresh = true
		case "--cache-ttl":
			var v string
			if v, err = val(name); err == nil {
				f.CacheTTL, err = facts.ParseTTL(v)
			}
		case "--dry-run", "--no-hold":
			f.DryRun = true
		case "--budget":
			var v string
			var l []ledger.Limit
			if v, err = val(name); err == nil {
				if l, err = ledger.ParseBudget(v); err == nil {
					f.Budget = append(f.Budget, l...)
				}
			}
		case "--max-cost":
			var v string
			if v, err = val(name); err == nil {
				f.MaxCost, err = parseNonNegFloat(name, strings.TrimPrefix(v, "$"))
			}
		case "--class":
			f.Ov.Class, err = val(name)
		case "--location":
			f.Ov.Location, err = val(name)
		case "--location-type":
			f.Ov.LocationType, err = val(name)
		case "--egress":
			f.Ov.EgressDest, err = val(name)
		case "--objects":
			f.Ov.Objects, err = num(name)
		case "--bytes":
			f.Ov.Bytes, err = num(name)
		case "--local-files":
			f.Ov.LocalFiles, err = num(name)
		case "--local-bytes":
			f.Ov.LocalBytes, err = num(name)
		case "--soft-delete-days":
			var v string
			if v, err = val(name); err == nil {
				f.Ov.SoftDeleteDays, err = parseNonNegFloat(name, v)
			}
		default:
			return args[i:], nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func parseNonNegFloat(flag, s string) (float64, error) {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("%s: not a valid amount: %q", flag, s)
	}
	return n, nil
}

// parseCount reads 70000, 70k, 800KB, 56GB, 1.5TiB (decimal units unless "i").
func parseCount(s string) (int64, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	mult := 1.0
	units := []struct {
		suf string
		m   float64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"B", 1}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suf) {
			mult, s = u.m, strings.TrimSuffix(s, u.suf)
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("not a number: %q", s)
	}
	return int64(f * mult), nil
}

// Estimate parses a gcloud storage command line and prices it.
func Estimate(argv []string, f Flags, src facts.Source) (*estimate.Bill, *parse.Command, error) {
	if IsBQ(argv) {
		return estimateBQ(argv, f, src)
	}
	if IsResource(argv) {
		return estimateResource(argv, f)
	}
	cmd, err := parse.Parse(argv)
	if err != nil {
		return nil, nil, err
	}
	p, psrc, err := LoadPrices()
	if err != nil {
		return nil, nil, err
	}
	o, err := LoadRules()
	if err != nil {
		return nil, nil, err
	}
	src, cache := source(f, src)
	e := estimate.New(p, o, src, f.Ov)
	e.Now = ledger.Clock() // GCOST_NOW in the integration tests, else the time now
	b := e.Estimate(cmd)
	if cache != nil && (cmd.Name == "buckets update" || cmd.Name == "buckets create" || cmd.Name == "buckets delete" || cmd.Name == "buckets relocate") {
		// The bucket is about to change: don't price the next command from its old settings.
		for _, bk := range strings.Split(BucketsIn(cmd.Args), ",") {
			if bk != "" {
				cache.Forget(bk)
			}
		}
	}
	if psrc != "embedded" {
		b.PricesSource += " (updated copy " + psrc + ")"
	} else {
		b.PricesSource += " (built into gcost " + Version + ")"
	}
	return b, cmd, nil
}

// source is the live lookups, cached, unless the caller gave one.
func source(f Flags, src facts.Source) (facts.Source, *facts.Cached) {
	if src != nil {
		return src, nil
	}
	src = facts.NewLive()
	if f.CacheTTL > 0 && !f.Ov.NoLookup {
		if dir, err := CacheDir(); err == nil {
			c := &facts.Cached{Inner: src, Dir: dir, TTL: f.CacheTTL, Refresh: f.Refresh, Now: ledger.Clock}
			return c, c
		}
	}
	return src, nil
}

// IsBQ reports a bq command.
func IsBQ(argv []string) bool {
	return len(argv) > 0 && (argv[0] == "bq" || strings.HasSuffix(argv[0], "/bq"))
}

// estimateBQ prices a bq command. Free and unpriced ones return at once, without reading prices.
func estimateBQ(argv []string, f Flags, src facts.Source) (*estimate.Bill, *parse.Command, error) {
	if k := estimate.BQKind(argv); k == "free" || k == "unpriced" || f.Ov.NoLookup && k == "query" {
		return (&estimate.Estimator{}).BigQuery(argv, &rates.Table{}), nil, nil
	}
	rt, err := rates.Load()
	if err != nil {
		return nil, nil, err
	}
	src, _ = source(f, src)
	e := &estimate.Estimator{F: src, Ov: f.Ov, Now: ledger.Clock()}
	return e.BigQuery(argv, rt), nil, nil
}

// IsResource reports a gcloud command other than storage.
func IsResource(argv []string) bool {
	return len(argv) > 1 && (argv[0] == "gcloud" || strings.HasSuffix(argv[0], "/gcloud")) && !parse.HasStorageWord(argv[1:])
}

// estimateResource prices a gcloud command other than storage: free, unpriced and ask ones
// return at once, without reading prices or gcloud's configuration.
func estimateResource(argv []string, f Flags) (*estimate.Bill, *parse.Command, error) {
	e := &estimate.Estimator{Ov: f.Ov, Now: ledger.Clock()}
	k := estimate.ResourceKind(argv)
	if k != "priced" && k != "ends" {
		return e.Resource(argv, &rates.Table{}, estimate.Where{}), nil, nil
	}
	rt, err := rates.Load()
	if err != nil {
		return nil, nil, err
	}
	core, compute, builds, redis := facts.ReadGcloudSection("core"), facts.ReadGcloudSection("compute"), facts.ReadGcloudSection("builds"), facts.ReadGcloudSection("redis")
	return e.Resource(argv, rt, estimate.Where{Project: core["project"], Zone: compute["zone"], Region: compute["region"],
		BuildTimeout: builds["timeout"], BuildRegion: builds["region"], RedisRegion: redis["region"]}), nil, nil
}

// Running is what the ledger records as left running, or ended, by the command (nil if neither).
func Running(b *estimate.Bill) *ledger.Running {
	if b == nil || b.Resource == nil {
		return nil
	}
	return &ledger.Running{Rate: b.Resource.Rate, Names: b.Resource.Names, Ends: b.Resource.Ends}
}

// Charge is what a command counts as in the ledger: its expected and worst cost. A command gcost
// can't price counts at its worst case if it has one and that is higher, otherwise GCOST_UNKNOWN_COST (default
// $0.10), and the note says so. So does one with inputs gcost can't see (Unresolved): its
// expected cost is unknown.
func Charge(b *estimate.Bill) (expected, worst float64, note string) {
	if b.Kind == "estimated" && len(b.Unresolved) > 0 {
		return b.Worst, b.Worst, b.UnresolvedText() + "; counts at its worst case, " + estimate.Money(b.Worst)
	}
	if b.Kind != "not-estimated" {
		return b.Expected, b.Worst, ""
	}
	u := ledger.UnknownCost()
	if b.Worst > u {
		return b.Worst, b.Worst, "gcost can't estimate all of this command; it counts at the worst case of what it priced, " + estimate.Money(b.Worst)
	}
	if b.Worst > 0 {
		// Only part of it is priced (a build's minutes, not what its steps do): at least the
		// cost of a command gcost can't estimate.
		return u, u, "gcost can't estimate all of this command; it counts as " + estimate.Money(u) + " (GCOST_UNKNOWN_COST), above the part it priced, " + estimate.Money(b.Worst)
	}
	return u, u, "gcost can't estimate this command; it counts as " + estimate.Money(u) + " (GCOST_UNKNOWN_COST)"
}

// BucketsIn names the buckets a command touches, comma-separated.
func BucketsIn(words []string) string {
	var out []string
	seen := map[string]bool{}
	for _, w := range words {
		if _, v, ok := strings.Cut(w, "="); ok && strings.HasPrefix(w, "-") {
			w = v
		}
		if !parse.IsCloud(w) {
			continue
		}
		if b, _ := parse.SplitURL(w); b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return strings.Join(out, ",")
}

// GcloudArgs is what gcost passes to gcloud: the person's own words with a leading "gcloud"
// dropped, and "storage" added when they wrote a bare storage command (gcost cp ...).
// A command that isn't a storage command (gcost gcloud config set ...) passes through unchanged.
func GcloudArgs(rest []string, storage bool) []string {
	argv := rest
	if len(argv) > 0 && (argv[0] == "gcloud" || strings.HasSuffix(argv[0], "/gcloud")) {
		argv = argv[1:]
	}
	if storage && !parse.HasStorageWord(argv) {
		argv = append([]string{"storage"}, argv...)
	}
	return argv
}

// Canonical is a storage command as the ledger writes it ("gcloud storage ...", redacted), the
// same whether it came through the wrapper, the hook or the MCP server, so an approval given for
// it in one place is found in another.
func Canonical(words []string) string {
	if IsBQ(words) {
		return ledger.Redact(strings.Join(append([]string{"bq"}, words[1:]...), " "))
	}
	if IsResource(words) {
		return ledger.Redact(strings.Join(append([]string{"gcloud"}, words[1:]...), " "))
	}
	return ledger.Redact(strings.Join(append([]string{"gcloud"}, GcloudArgs(words, true)...), " "))
}

// Key is Canonical plus what the bill says an approval must also match (a query's project,
// location and text): a hold or approval for one doesn't cover the other.
func Key(words []string, b *estimate.Bill) string {
	if b != nil && b.Key != "" {
		return Canonical(words) + " [" + b.Key + "]"
	}
	return Canonical(words)
}
