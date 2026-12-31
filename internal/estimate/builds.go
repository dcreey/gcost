package estimate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/rates"
)

// Cloud Build: `gcloud builds submit` is billed per build-minute, by the second, for the time
// the build runs (cloud.google.com/build/pricing, read 2026-12-25). How long a build runs can't
// be known beforehand, so gcost counts its whole timeout, as if the free minutes were used up.
//
// What gcloud does (its own source, lib/googlecloudsdk/command_lib/builds, and the reference
// page): --tag builds the Dockerfile, --pack runs buildpacks, and otherwise it reads the steps
// from --config, which defaults to cloudbuild.yaml in the current directory. --timeout sets the
// builds/timeout property (a bare number is seconds), which overrides any timeout in the config;
// with neither, Cloud Build's default is 60 minutes (cloud.google.com/build/docs/build-config-
// file-schema). --machine-type and --disk-size override the config's options.

const (
	buildDefaultMachine = "e2-standard-2"  // "The default machine type is e2-standard-2"
	buildDefaultTimeout = 60 * time.Minute // "the build uses a default timeout of 60 minutes"
	buildMaxTimeout     = 24 * time.Hour   // "The maximum value for timeout is 24 hours"
	buildFreeDiskGB     = 100              // "The first 100GB is free"
	buildRegionGlobal   = "global"         // rates are one price for every region
	buildFreeMinutes    = "2,500 build-minutes a month"
)

// Flags of `gcloud builds submit` gcost understands. Others (--worker-pool, --worker-release,
// alpha's --memory and --vcpu-count: private pools) ask.
var buildFlags = set("machine-type timeout disk-size region async tag t pack config substitutions no-source " +
	"no-cache default-buckets-behavior dir gcs-log-dir gcs-source-staging-dir ignore-file polling-interval " +
	"suppress-logs service-account git-source-dir git-source-revision revision project quiet q format verbosity " +
	"account configuration impersonate-service-account billing-project help h log-http user-output-enabled " +
	"no-user-output-enabled trace-token flatten")

// build prices `gcloud builds submit`. Image builds (--tag, --pack) are estimated. A build from
// a config runs whatever its steps say (a deploy, a VM, anything), so it is priced for its
// minutes but still asks.
func (e *Estimator) build(g gcloudArgs, rt *rates.Table, w Where, b *Bill) {
	ask := func(why string) { b.Kind, b.Reason = "not-estimated", why }
	for f := range g.flags {
		if !buildFlags[f] {
			switch f {
			case "worker-pool", "worker-release", "memory", "vcpu-count":
				ask("it runs in a private pool (`--" + f + "`), whose price depends on the pool's machines, which gcost can't see")
			default:
				ask("gcost doesn't know what `--" + f + "` does to the cost, so it can't price this")
			}
			return
		}
	}
	if len(g.unclear) > 0 {
		ask("gcost doesn't know the flag in `" + g.unclear[0] + "`, so it can't tell what this builds")
		return
	}
	if e.Ov.Unexpanded {
		for _, w := range g.pos {
			if strings.ContainsAny(w, "$`") {
				ask("gcost can't see what `" + w + "` expands to: it may add flags that change the machine or the timeout")
				return
			}
		}
	}
	n := 0
	for _, f := range []string{"tag", "t", "pack", "config"} {
		if g.has(f) {
			n++
		}
	}
	if n > 1 {
		ask("it names more than one of --tag, --pack and --config, which gcloud rejects")
		return
	}
	c := buildConf{}
	config, sum := "", ""
	if !g.has("tag") && !g.has("t") && !g.has("pack") {
		config = g.flag("config")
		if config == "" {
			config = "cloudbuild.yaml"
		}
		var why string
		c, sum, why = e.readBuildConfig(config)
		if why != "" {
			ask(why)
			return
		}
		if c.pool {
			ask("`" + config + "` runs the build in a private pool, whose price depends on the pool's machines, which gcost can't see")
			return
		}
	}

	// Machine type: the flag, else the config, else the default.
	machine, from := buildDefaultMachine, "Cloud Build's default"
	if v := g.flag("machine-type"); v != "" {
		machine, from = buildMachineName(v), "--machine-type"
	} else if c.machine != "" {
		machine, from = buildMachineName(c.machine), "`"+config+"`"
	}
	// Timeout: --timeout (the builds/timeout property), else the property set in gcloud's
	// configuration, else the config's, else the default.
	timeout, tfrom := buildDefaultTimeout, "Cloud Build's default"
	for _, s := range []struct{ v, from string }{{g.flag("timeout"), "--timeout"}, {w.BuildTimeout, "gcloud's builds/timeout setting"}, {c.timeout, "`" + config + "`"}} {
		if s.v == "" {
			continue
		}
		d, ok := buildDuration(s.v)
		if !ok {
			ask(fmt.Sprintf("gcost can't read the build timeout from %s (%q), and the timeout is what it prices", s.from, s.v))
			return
		}
		timeout, tfrom = d, s.from
		break
	}
	if timeout > buildMaxTimeout {
		ask(fmt.Sprintf("the timeout from %s (%s) is above Cloud Build's maximum of 24 hours", tfrom, buildLen(timeout)))
		return
	}
	disk, dfrom := float64(buildFreeDiskGB), ""
	if v := g.flag("disk-size"); v != "" {
		d, ok := sizeGiB(v, 1)
		if !ok {
			ask("gcost can't read --disk-size (" + v + ")")
			return
		}
		disk, dfrom = d, "--disk-size"
	} else if c.disk != "" {
		d, err := strconv.ParseFloat(c.disk, 64)
		if err != nil || d < 0 || math.IsNaN(d) || math.IsInf(d, 0) {
			ask("gcost can't read diskSizeGb in `" + config + "` (" + c.disk + ")")
			return
		}
		disk, dfrom = d, "`"+config+"`"
	}

	r, ok := rt.Get("build."+machine, buildRegionGlobal)
	if !ok {
		b.Missing = append(b.Missing, "build."+machine)
		ask("gcost has no Cloud Build price for machine type `" + machine + "` (from " + from + ") in data/rates.json")
		return
	}
	// An approval covers this build only: same config file and contents, machine, timeout and disk.
	b.Key = fmt.Sprintf("build %s %s %.0fGB", machine, timeout, disk)
	if config != "" {
		b.Key += " config " + sum
	}
	b.Lasts = timeout
	mins := timeout.Minutes()
	b.add(Line{What: fmt.Sprintf("Cloud Build, %s, whole timeout", machine),
		Count: mins, WorstCount: mins, Unit: "build-minutes", UnitPrice: r.Price, Source: r.Source})
	if disk > buildFreeDiskGB {
		dr, ok := rt.Get("build.disk", buildRegionGlobal)
		if !ok {
			b.Missing = append(b.Missing, "build.disk")
			ask("gcost has no price for Cloud Build disk in data/rates.json")
			return
		}
		gh := (disk - buildFreeDiskGB) * timeout.Hours()
		b.add(Line{What: fmt.Sprintf("build disk beyond the free %d GB (%.0f GB, from %s)", buildFreeDiskGB, disk, dfrom),
			Count: gh, WorstCount: gh, Unit: "GiB-hours", UnitPrice: dr.Price, Source: dr.Source})
	}
	region := w.Region
	if region == "" {
		region = buildRegionGlobal
	}
	b.assume(fmt.Sprintf("How long a build runs can't be known beforehand, so gcost counts the whole timeout (%s, from %s) as both the expected and the worst case. Builds are billed by the second, so a shorter one costs less.", buildLen(timeout), tfrom))
	if machine == buildDefaultMachine {
		b.assume("Each billing account gets " + buildFreeMinutes + " free on e2-standard-2 in the default pool, so this may cost $0. gcost can't see how many are left, so it counts the build as if they were used up.")
	} else {
		b.assume("The free " + buildFreeMinutes + " cover only e2-standard-2, not " + machine + ".")
	}
	b.assume("Cloud Build lists one price for every region; this build runs in " + region + ".")
	b.assume("Not priced: the uploaded source and the image kept in Cloud Storage and Artifact Registry, and the build's logs. They are billed as storage, usually cents or less.")
	if g.has("async") {
		b.assume("--async returns at once, but the build still runs and is billed.")
	}
	if config != "" {
		ask(fmt.Sprintf("the build runs the steps in `%s`, which can deploy or create billed things gcost can't see. gcost priced only the build minutes: up to %s", config, Money(b.linesWorst())))
		return
	}
	// The total is a ceiling (the whole timeout), not a forecast.
	b.lower(Medium)
	b.Kind, b.Reason = "estimated", "a Cloud Build image build, priced by its timeout"
}

// linesWorst is the worst case of the lines so far (before finish totals them).
func (b *Bill) linesWorst() float64 {
	t := 0.0
	for _, l := range b.Lines {
		t += l.WorstCost
	}
	return t
}

// buildLen says how long a timeout is: "60 minutes", "1.5 hours".
func buildLen(d time.Duration) string {
	if d < 2*time.Hour {
		return fmt.Sprintf("%g minutes", d.Minutes())
	}
	return fmt.Sprintf("%g hours", d.Hours())
}

// buildMachineName turns the config's E2_HIGHCPU_8 into gcloud's e2-highcpu-8.
func buildMachineName(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "_", "-"))
}

var (
	// A value that starts with an anchor, alias or tag, or is written in flow style.
	yamlSpecial     = regexp.MustCompile(`^[&*!{\[]`)
	unitDuration    = regexp.MustCompile(`^(?i)(\d+(?:\.\d+)?[dhms])+$`)
	unitPart        = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)([dhms])`)
	isoDuration     = regexp.MustCompile(`^(?i)P(?:(\d+(?:\.\d+)?)D)?(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)
	unitMultipliers = map[string]time.Duration{"d": 24 * time.Hour, "h": time.Hour, "m": time.Minute, "s": time.Second}
)

// buildDuration reads a build timeout as gcloud does: a bare number is seconds; otherwise a
// duration like 2h15m5s or 660s (the config's form), or ISO 8601 (PT1H). Zero is unreadable.
func buildDuration(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	const maxSeconds = 1e9
	var secs float64
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 || n > maxSeconds {
			return 0, false
		}
		secs = n
	} else if unitDuration.MatchString(s) {
		for _, m := range unitPart.FindAllStringSubmatch(s, -1) {
			n, _ := strconv.ParseFloat(m[1], 64)
			secs += n * unitMultipliers[strings.ToLower(m[2])].Seconds()
		}
	} else if m := isoDuration.FindStringSubmatch(s); m != nil && s != "P" && !strings.HasSuffix(strings.ToUpper(s), "T") {
		for i, u := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second} {
			if m[i+1] != "" {
				n, _ := strconv.ParseFloat(m[i+1], 64)
				secs += n * u.Seconds()
			}
		}
	} else {
		return 0, false
	}
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 || secs > maxSeconds {
		return 0, false
	}
	d := time.Duration(secs * float64(time.Second))
	return d, d > 0
}

// buildConf is what a build config sets that changes the price.
type buildConf struct {
	timeout, machine, disk string
	pool                   bool
}

// readBuildConfig reads the local build config gcloud would send: the build's timeout, machine
// type, disk and pool. why says what gcost can't read; then the command asks.
func (e *Estimator) readBuildConfig(path string) (c buildConf, sum, why string) {
	if strings.Contains(path, "://") {
		return buildConf{}, "", "the build's steps come from `" + path + "`, which isn't a local file gcost can read"
	}
	if e.Ov.Unexpanded && strings.ContainsAny(path, "$`") {
		return buildConf{}, "", "gcost can't see which build config `" + path + "` is"
	}
	if !filepath.IsAbs(path) {
		if e.Ov.DirUnknown != "" {
			return buildConf{}, "", "gcost can't follow `" + e.Ov.DirUnknown + "`, so it can't find the build config `" + path + "`"
		}
		path = filepath.Join(e.Ov.Dir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return buildConf{}, "", "gcloud reads the build's steps from `" + path + "` (--config, else cloudbuild.yaml in the current directory), and gcost can't read it"
	}
	if strings.HasSuffix(strings.ToLower(path), ".json") {
		c, err = buildJSON(data)
	} else {
		c, err = buildYAML(data)
	}
	if err != nil {
		return buildConf{}, "", "gcost can't read the timeout and machine type in `" + path + "` (" + err.Error() + ")"
	}
	for _, v := range []string{c.timeout, c.machine, c.disk} {
		if strings.Contains(v, "$") {
			return buildConf{}, "", "`" + path + "` sets its timeout, machine type or disk from a substitution (" + v + "), which gcost can't resolve"
		}
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	h := sha256.Sum256(data)
	return c, fmt.Sprintf("%s sha256:%x", path, h[:6]), ""
}

func buildJSON(data []byte) (buildConf, error) {
	var v struct {
		Timeout json.RawMessage `json:"timeout"`
		Options struct {
			MachineType json.RawMessage `json:"machineType"`
			DiskSizeGb  json.RawMessage `json:"diskSizeGb"`
			Pool        json.RawMessage `json:"pool"`
			WorkerPool  json.RawMessage `json:"workerPool"`
		} `json:"options"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return buildConf{}, err
	}
	str := func(r json.RawMessage) string { return strings.Trim(strings.TrimSpace(string(r)), `"`) }
	return buildConf{timeout: str(v.Timeout), machine: str(v.Options.MachineType), disk: str(v.Options.DiskSizeGb),
		pool: len(v.Options.Pool) > 0 || len(v.Options.WorkerPool) > 0}, nil
}

// buildYAML reads the few keys gcost needs from a YAML build config: the top-level timeout, and
// machineType, diskSizeGb and pool under the top-level options. It reads block style only and
// gives up on anything else (flow style, anchors, aliases, merge keys, tags), rather than guess.
func buildYAML(data []byte) (buildConf, error) {
	var c buildConf
	inOptions, optIndent := false, -1
	for i, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := raw
		if j := strings.Index(line, " #"); j >= 0 {
			line = line[:j]
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") || strings.TrimSpace(line) == "" || strings.TrimSpace(line) == "---" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		key = strings.Trim(key, `'"`)
		val = strings.TrimSpace(val)
		if indent == 0 && strings.HasPrefix(line, "-") {
			continue // an item of a top-level list (steps written without indenting)
		}
		relevant := indent == 0 && (key == "timeout" || key == "options") || inOptions && (optIndent < 0 || indent == optIndent)
		if relevant && yamlSpecial.MatchString(val) || indent == 0 && (strings.HasPrefix(key, "<<") || strings.HasPrefix(key, "?")) {
			return c, fmt.Errorf("line %d uses YAML gcost doesn't read (anchors, aliases, tags or flow style)", i+1)
		}
		val = strings.Trim(val, `'"`)
		if indent == 0 {
			if !ok {
				return c, fmt.Errorf("line %d isn't a top-level key", i+1)
			}
			inOptions, optIndent = key == "options", -1
			if key == "timeout" {
				c.timeout = val
			}
			continue
		}
		if !inOptions || !ok {
			continue
		}
		if optIndent < 0 {
			optIndent = indent
		}
		if indent != optIndent {
			continue
		}
		switch key {
		case "machineType", "machine_type":
			c.machine = val
		case "diskSizeGb", "disk_size_gb":
			c.disk = val
		case "pool", "workerPool", "worker_pool":
			c.pool = true
		}
	}
	return c, nil
}
