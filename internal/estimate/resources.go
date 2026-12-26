package estimate

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/rates"
)

// Billed resources: gcloud commands that create, start, resize or deploy something that is then
// billed by the hour. gcost prices what it has rates for, from the command's own flags and
// gcloud's configured project, zone and region; it never looks the resource up (its allow-list
// has no such call). Anything it can't price asks.

// Every gcloud command is one of:
//   - free: reads, local commands, IAM, and deletes (a delete of a resource gcost recorded ends it)
//   - priced: a kind in resourceKinds
//   - ask: it creates, starts, resizes, deploys or updates something gcost can't price
//   - unpriced: anything else, which runs with a note
var (
	freeGroups = set("config auth components info version help topic init feedback survey cheat-sheet iam " +
		"organizations resource-manager projects services billing meta emulators")
	readWords = set("describe list read tail logs ssh scp wait search browse get-iam-policy get-credentials " +
		"get-serial-port-output connect-to-serial-port print-access-token print-identity-token")
	stopWords   = set("stop suspend delete remove")
	changeWords = set("create create-auto deploy start resume resize update patch scale set-machine-type clone " +
		"restore import submit execute run failover deploy-model upgrade enable-ha promote-replica add-iam-member " +
		"replace up update-traffic apply")
	// Kinds gcost knows are billed but has no prices for.
	askKinds = []string{"compute instances start", "compute instances resume", "compute instances set-machine-type",
		"compute instance-groups managed create", "compute instance-groups managed resize", "container clusters resize",
		"container node-pools resize", "sql instances patch", "run deploy", "run services update", "functions deploy",
		"redis instances create", "filestore instances create", "alloydb clusters create", "alloydb instances create",
		"spanner instances create", "bigtable instances create", "dataproc clusters create", "ai endpoints deploy-model",
		"builds retry", "builds approve", "builds triggers run"}
	// Deletes that end a running resource gcost recorded, by the kind it was recorded as.
	endKinds = map[string]string{"compute instances delete": "instance", "compute disks delete": "disk",
		"compute addresses delete": "address", "container clusters delete": "cluster", "sql instances delete": "sql",
		"container node-pools delete": "node-pool"}
)

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// otherVerbs end the command words too (the next word is a name).
var otherVerbs = set("publish pull ack seek call reset move rename copy export cancel rollback sign verify attach-disk " +
	"detach-disk invoke trigger send-command acknowledge retry approve")

// gcloud flags that take no value (others with no = take the next word).
var gcloudBools = set("quiet q async suppress-logs no-address preemptible enable-autoscaling no-enable-autoscaling enable-ip-alias " +
	"no-enable-ip-alias no-boot-disk-auto-delete boot-disk-auto-delete can-ip-forward shielded-secure-boot " +
	"shielded-vtpm shielded-integrity-monitoring no-shielded-secure-boot enable-display-device no-restart-on-failure " +
	"restart-on-failure no-service-account no-scopes deletion-protection no-deletion-protection enable-bin-log " +
	"no-assign-ip assign-ip require-ssl enable-point-in-time-recovery allow-unauthenticated no-allow-unauthenticated " +
	"global enable-private-nodes no-enable-basic-auth enable-shielded-nodes keep-disks verbosity-none help h " +
	"log-http user-output-enabled no-user-output-enabled enable-stackdriver-kubernetes regional")

// gcloudArgs is a gcloud command split up: its command words, flags by name, and arguments.
type gcloudArgs struct {
	path    []string // command words: compute instances create
	pos     []string // arguments after the command words (names)
	flags   map[string][]string
	unclear []string
}

func parseGcloud(argv []string) gcloudArgs {
	g := gcloudArgs{flags: map[string][]string{}}
	words := argv[1:]
	known := func(name string) bool { return gcloudBools[name] || strings.HasPrefix(name, "no-") }
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			g.pos = append(g.pos, words[i+1:]...)
			break
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			if len(g.pos) == 0 && (w == "alpha" || w == "beta" || w == "preview") && len(g.path) == 0 {
				continue
			}
			if len(g.pos) == 0 && isCommandWord(g.path, w) {
				g.path = append(g.path, w)
			} else {
				g.pos = append(g.pos, w)
			}
			continue
		}
		name, val, has := strings.Cut(strings.TrimLeft(w, "-"), "=")
		if !has {
			if known(name) || i+1 >= len(words) || strings.HasPrefix(words[i+1], "-") {
				val = "true"
			} else {
				val = words[i+1]
				i++
				if !valueFlag(name) {
					g.unclear = append(g.unclear, w+" "+val)
				}
			}
		}
		g.flags[name] = append(g.flags[name], val)
	}
	return g
}

// isCommandWord: gcloud's command words come first; the first word after a verb is an argument.
// The first word is always a group (`gcloud run`, `gcloud deploy`), never a verb.
func isCommandWord(path []string, w string) bool {
	if len(path) <= 1 {
		return true
	}
	last := path[len(path)-1]
	if readWords[last] || stopWords[last] || changeWords[last] || otherVerbs[last] || strings.HasPrefix(last, "list") ||
		strings.HasPrefix(last, "add-") || strings.HasPrefix(last, "remove-") || strings.HasPrefix(last, "set-") ||
		strings.HasPrefix(last, "describe") || strings.HasPrefix(last, "get-") || strings.HasPrefix(last, "print-") {
		return false
	}
	return len(path) < 4
}

// valueFlag: flags gcost reads, or that are known to take a value. An unknown flag followed by a
// word is unclear (is the word its value, or a name?), which makes a priced command ask.
func valueFlag(name string) bool {
	switch name {
	case "project", "zone", "region", "machine-type", "boot-disk-size", "boot-disk-type", "local-ssd", "accelerator",
		"provisioning-model", "count", "size", "type", "num-nodes", "max-nodes", "min-nodes", "disk-size", "disk-type",
		"node-locations", "cluster", "tier", "cpu", "memory", "availability-type", "storage-size", "storage-type",
		"edition", "database-version", "image", "image-family", "image-project", "network", "subnet", "tags", "labels",
		"metadata", "metadata-from-file", "scopes", "service-account", "format", "account", "configuration",
		"impersonate-service-account", "billing-project", "verbosity", "description", "location", "cluster-version",
		"release-channel", "root-password", "custom-cpu", "custom-memory", "custom-vm-type", "min-cpu-platform",
		"network-tier", "address", "maintenance-policy", "subnetwork", "addresses", "purpose", "ip-version",
		"workload-pool", "node-version", "image-type", "max-surge-upgrade", "max-unavailable-upgrade", "filter",
		"limit", "page-size", "sort-by", "uri", "flatten", "trace-token", "min-instances", "max-instances",
		"source", "runtime", "trigger-http", "entry-point", "port", "timeout", "concurrency", "set-env-vars",
		// gcloud builds submit
		"tag", "t", "pack", "config", "substitutions", "worker-pool", "worker-release", "default-buckets-behavior",
		"gcs-log-dir", "gcs-source-staging-dir", "ignore-file", "polling-interval", "git-source-dir",
		"git-source-revision", "revision", "dir", "vcpu-count":
		return true
	}
	return false
}

func (g gcloudArgs) flag(name string) string {
	if v := g.flags[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func (g gcloudArgs) has(name string) bool { _, ok := g.flags[name]; return ok }

// Flags a priced command may carry: those gcost prices, and those known not to change the cost.
// Any other flag, in either form, makes the command ask.
var neutralFlags = set("project quiet q format verbosity account configuration impersonate-service-account billing-project " +
	"async help h log-http user-output-enabled no-user-output-enabled trace-token flatten zone region location labels " +
	"description tags metadata metadata-from-file network subnet subnetwork scopes no-scopes service-account " +
	"no-service-account shielded-secure-boot no-shielded-secure-boot shielded-vtpm shielded-integrity-monitoring " +
	"deletion-protection no-deletion-protection enable-display-device maintenance-policy can-ip-forward " +
	"boot-disk-auto-delete no-boot-disk-auto-delete hostname private-network-ip restart-on-failure no-restart-on-failure " +
	"image image-family image-project network-tier")

var pricedFlags = map[string]map[string]bool{
	"compute instances create": set("machine-type custom-cpu custom-memory custom-vm-type boot-disk-size boot-disk-type " +
		"local-ssd accelerator provisioning-model preemptible no-address create-disk disk instance-termination-action address"),
	"compute disks create":     set("size type"),
	"compute addresses create": set("global ip-version purpose addresses"),
	"container clusters create": set("num-nodes machine-type disk-size disk-type enable-autoscaling no-enable-autoscaling " +
		"max-nodes min-nodes node-locations release-channel cluster-version workload-pool enable-ip-alias no-enable-ip-alias " +
		"enable-private-nodes master-ipv4-cidr image-type accelerator spot preemptible enable-shielded-nodes"),
	"container clusters create-auto": set("release-channel cluster-version workload-pool enable-private-nodes master-ipv4-cidr"),
	"container node-pools create": set("cluster num-nodes machine-type disk-size disk-type enable-autoscaling " +
		"no-enable-autoscaling max-nodes min-nodes node-locations image-type accelerator spot preemptible node-version"),
	"sql instances create": set("tier cpu memory availability-type storage-size storage-type edition database-version " +
		"root-password storage-auto-increase no-storage-auto-increase backup backup-start-time enable-bin-log " +
		"require-ssl assign-ip no-assign-ip enable-point-in-time-recovery maintenance-window-day maintenance-window-hour"),
}

func init() {
	pricedFlags["compute instances bulk create"] = set("count name-pattern predefined-names")
	for k := range pricedFlags["compute instances create"] {
		pricedFlags["compute instances bulk create"][k] = true
	}
}

// ResourceKind is how gcost treats a gcloud command other than storage, without any lookup:
// free, priced, ask, ends (a delete gcost tracks), or unpriced.
func ResourceKind(argv []string) string {
	g := parseGcloud(argv)
	k, _ := resourceKind(g)
	return k
}

func resourceKind(g gcloudArgs) (string, string) {
	if len(g.path) == 0 {
		return "free", "gcloud with no command"
	}
	p := strings.Join(g.path, " ")
	if freeGroups[g.path[0]] || g.path[0] == "logging" && len(g.path) > 1 && (g.path[1] == "read" || strings.HasPrefix(g.path[1], "list")) {
		return "free", "a read, local or IAM command"
	}
	last := g.path[len(g.path)-1]
	for _, w := range g.path[1:] {
		if readWords[w] || strings.HasPrefix(w, "list") || strings.HasPrefix(w, "describe") || strings.HasPrefix(w, "get-") || strings.HasPrefix(w, "print-") {
			return "free", "a read"
		}
	}
	if _, ok := endKinds[p]; ok {
		return "ends", "a delete"
	}
	if stopWords[last] {
		return "free", "it stops or removes something"
	}
	if p == "builds submit" {
		return "priced", "" // build decides whether to ask: it reads the build config
	}
	if pricer(p) != nil {
		var flags []string
		for f := range g.flags {
			flags = append(flags, f)
		}
		sort.Strings(flags)
		for _, f := range flags {
			if !neutralFlags[f] && !pricedFlags[p][f] {
				return "ask", "gcost doesn't know what `--" + f + "` does to the cost, so it can't price this"
			}
		}
		if len(g.unclear) > 0 {
			return "ask", "gcost doesn't know the flag in `" + g.unclear[0] + "`, so it can't tell what this creates"
		}
		if g.has("flags-file") {
			return "ask", "it reads flags from a file gcost doesn't interpret"
		}
		return "priced", ""
	}
	switch {
	case p == "run deploy" && (g.has("source") || !g.has("image")):
		return "ask", "`gcloud run deploy` from source builds it with Cloud Build and then deploys a Cloud Run service; gcost has no prices for the service, so it doesn't price the build either"
	case p == "builds retry" || p == "builds triggers run":
		return "ask", "`gcloud " + p + "` starts a build whose steps and machine gcost can't see"
	case p == "builds approve":
		return "ask", "`gcloud builds approve` lets a waiting build run, with steps and a machine gcost can't see"
	}
	for _, a := range askKinds {
		if p == a {
			return "ask", "`gcloud " + p + "` makes or changes something billed, and gcost has no prices for it"
		}
	}
	if changeWords[last] {
		return "ask", "`gcloud " + p + "` creates, starts, resizes, deploys or changes something, and gcost doesn't know what that costs"
	}
	return "unpriced", "gcost doesn't know what `gcloud " + p + "` costs"
}

// Resource is what the bill says runs after the command: its $/hour, one-time charges, and the
// resources it names (kind|project|location|name), so a later delete can end it.
type Resource struct {
	Rate      float64  `json:"ratePerHour"`
	WorstRate float64  `json:"worstRatePerHour,omitempty"`
	OneTime   float64  `json:"oneTime,omitempty"`
	Names     []string `json:"names,omitempty"`
	Ends      []string `json:"ends,omitempty"` // a delete: the resources it ends
}

// Where gcloud would run the command, from its flags or configuration.
// Where is gcloud's configured project, zone and region, and its builds/timeout and builds/region.
type Where struct{ Project, Zone, Region, BuildTimeout, BuildRegion string }

type priceCtx struct {
	g       gcloudArgs
	rt      *rates.Table
	w       Where
	b       *Bill
	rate    float64 // $/hour expected
	worst   float64 // $/hour worst
	missing []string
	unknown []string
}

func (c *priceCtx) charge(what, key, region string, qty, worstQty float64, unit string) {
	r, ok := c.rt.Get(key, region)
	if !ok {
		r, ok = c.rt.Get(key, "global")
	}
	if !ok {
		c.missing = append(c.missing, key+" in "+orQ(region))
		return
	}
	c.rate += qty * r.Price
	c.worst += math.Max(qty, worstQty) * r.Price
	c.b.Lines = append(c.b.Lines, Line{What: what, Count: qty, WorstCount: math.Max(qty, worstQty), Unit: unit + "/hour",
		UnitPrice: r.Price, Cost: qty * r.Price, WorstCost: math.Max(qty, worstQty) * r.Price, SKU: r.SKU, Source: r.Source})
}

func orQ(s string) string {
	if s == "" {
		return "an unknown region"
	}
	return s
}

type pricerFunc func(c *priceCtx) []string // returns the resource names

func pricer(path string) pricerFunc {
	switch path {
	case "compute instances create", "compute instances bulk create":
		return priceInstances
	case "compute disks create":
		return priceDisks
	case "compute addresses create":
		return priceAddresses
	case "container clusters create", "container clusters create-auto":
		return priceCluster
	case "container node-pools create":
		return priceNodePool
	case "sql instances create":
		return priceSQL
	}
	return nil
}

// Resource prices a gcloud command other than storage. Free and unpriced ones need no prices.
func (e *Estimator) Resource(argv []string, rt *rates.Table, w Where) *Bill {
	g := parseGcloud(argv)
	b := &Bill{Command: strings.Join(argv, " "), Currency: "USD", PricesSource: "gcost's rates table (data/rates.json)"}
	if v := g.flag("project"); v != "" {
		w.Project = v
	}
	if v := g.flag("zone"); v != "" {
		w.Zone = v
	}
	if v := g.flag("region"); v != "" {
		w.Region = v
	} else if w.Zone != "" && g.flag("zone") != "" {
		w.Region = regionOf(w.Zone)
	}
	if w.Region == "" && w.Zone != "" {
		w.Region = regionOf(w.Zone)
	}
	kind, why := resourceKind(g)
	p := strings.Join(g.path, " ")
	if p == "builds submit" {
		w.Region = g.flag("region")
		if w.Region == "" {
			w.Region = w.BuildRegion
		}
		e.build(g, rt, w, b)
		b.finish()
		return b
	}
	switch kind {
	case "free":
		b.Kind, b.Reason = "free", why
	case "unpriced":
		b.Kind, b.Reason = "unpriced", why
	case "ask":
		b.Kind, b.Reason = "not-estimated", why
	case "ends":
		// A delete: free, and recorded (with a $0 hold) so that, once it succeeds, it ends what it
		// names in the ledger. Keys are built as the create built them.
		b.Kind, b.Reason = "estimated", "a delete: free"
		b.Resource = &Resource{}
		for _, n := range g.pos {
			var key string
			switch kind := endKinds[p]; kind {
			case "sql":
				key = resourceKey(kind, w.Project, "-", n) // names are unique in a project
			case "address":
				key = resourceKey(kind, w.Project, addressLoc(g, w), n)
			case "cluster":
				loc, _ := gkeLoc(g, w)
				key = resourceKey(kind, w.Project, loc, n)
				b.Resource.Ends = append(b.Resource.Ends, resourceKey("node-pool", w.Project, loc, n+"/*"))
			case "node-pool":
				loc, _ := gkeLoc(g, w)
				key = resourceKey(kind, w.Project, loc, g.flag("cluster")+"/"+n)
			default:
				key = resourceKey(kind, w.Project, w.Zone, n)
			}
			b.Resource.Ends = append(b.Resource.Ends, key)
		}
		b.assume("Deleting it is free. Anything gcost recorded as running under that name stops counting once this succeeds.")
	default:
		c := &priceCtx{g: g, rt: rt, w: w, b: b}
		names := pricer(p)(c)
		horizon := e.Ov.Horizon
		if horizon <= 0 {
			horizon = 24 * time.Hour
		}
		h := horizon.Hours()
		if len(c.missing) > 0 || len(c.unknown) > 0 {
			var parts []string
			if len(c.missing) > 0 {
				parts = append(parts, "gcost has no price for "+strings.Join(c.missing, ", ")+" in data/rates.json")
			}
			parts = append(parts, c.unknown...)
			known := ""
			if c.rate > 0 {
				known = fmt.Sprintf(" (the parts it can price: %s/hour)", Money(c.rate))
			}
			b.Kind, b.Reason = "not-estimated", strings.Join(parts, "; ")+known
			b.Missing = c.missing
			break
		}
		b.Kind = "estimated"
		b.Resource = &Resource{Rate: c.rate, WorstRate: c.worst, Names: names}
		for i := range b.Lines {
			b.Lines[i].Count *= h
			b.Lines[i].WorstCount *= h
			b.Lines[i].Cost *= h
			b.Lines[i].WorstCost *= h
			b.Lines[i].Unit = strings.TrimSuffix(b.Lines[i].Unit, "/hour") + "-hours"
		}
		b.Running = fmt.Sprintf("%s/hour, about %s/month while it runs", Money(c.rate), Money(c.rate*730))
		b.assume(fmt.Sprintf("Billed while it runs: this holds %s of it (GCOST_RUNNING_HORIZON) against your budget. If it's still running after that, gcost keeps counting it, by the hour, until a delete through gcost succeeds.", shortHours(horizon)))
		b.assume("On-demand prices: sustained-use, committed-use and Spot discounts aren't subtracted, so this is an upper bound for them.")
	}
	b.finish()
	if b.Kind == "estimated" && b.Resource != nil && b.Resource.Rate > 0 {
		b.Worst = math.Max(b.Worst, b.Resource.WorstRate*e.horizonHours())
	}
	return b
}

func (e *Estimator) horizonHours() float64 {
	if e.Ov.Horizon <= 0 {
		return 24
	}
	return e.Ov.Horizon.Hours()
}

func shortHours(d time.Duration) string {
	if d%(24*time.Hour) == 0 && d > 24*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	return fmt.Sprintf("%g hours", d.Hours())
}

// gkeLoc is where a GKE command runs (--location, --zone, --region, then gcloud's compute/zone
// or compute/region), and whether that's a region (nodes in every zone) rather than a zone.
func gkeLoc(g gcloudArgs, w Where) (string, bool) {
	loc := g.flag("location")
	for _, x := range []string{g.flag("zone"), g.flag("region"), w.Zone, w.Region} {
		if loc == "" {
			loc = x
		}
	}
	return loc, loc != "" && regionOf(loc) == loc
}

func addressLoc(g gcloudArgs, w Where) string {
	if g.has("global") {
		return "global"
	}
	return w.Region
}

func regionOf(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 && len(zone)-i == 2 {
		return zone[:i]
	}
	return zone
}

func resourceKey(kind, project, loc, name string) string {
	return kind + "|" + orDash(project) + "|" + orDash(loc) + "|" + name
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// names returns the command's resource names (at least one, "?" if none).
func names(c *priceCtx) []string {
	if len(c.g.pos) == 0 {
		return []string{"?"}
	}
	return c.g.pos
}

// sizeGiB reads a size: 10GB, 10GiB, 1TB, 500 (GB). gcloud's GB here are GiB.
func sizeGiB(s string, unit float64) (float64, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	mult := unit
	for _, u := range []struct {
		suf string
		m   float64
	}{{"TIB", 1024}, {"TB", 1024}, {"GIB", 1}, {"GB", 1}, {"MIB", 1.0 / 1024}, {"MB", 1.0 / 1024}} {
		if strings.HasSuffix(s, u.suf) {
			s, mult = strings.TrimSuffix(s, u.suf), u.m
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	return n * mult, err == nil && n >= 0
}

// Machine types: family-shape-vCPUs, or [family-]custom-vCPUs-MiB[-ext].
var (
	predefined = regexp.MustCompile(`^(e2|n2|n2d|n1|t2d|c3|c3d|n4|c4)-(standard|highmem|highcpu)-(\d+)$`)
	customType = regexp.MustCompile(`^(?:(e2|n2|n2d|n1)-)?custom-(\d+)-(\d+)(-ext)?$`)
	ramPerCPU  = map[string]map[string]float64{
		"n1":  {"standard": 3.75, "highmem": 6.5, "highcpu": 0.9},
		"e2":  {"standard": 4, "highmem": 8, "highcpu": 1},
		"n2":  {"standard": 4, "highmem": 8, "highcpu": 1},
		"n2d": {"standard": 4, "highmem": 8, "highcpu": 1},
		"t2d": {"standard": 4},
		"c3":  {"standard": 4, "highmem": 8, "highcpu": 2},
		"c3d": {"standard": 4, "highmem": 8, "highcpu": 2},
		"n4":  {"standard": 4, "highmem": 8, "highcpu": 2},
		"c4":  {"standard": 3.75, "highmem": 7.75, "highcpu": 2},
	}
)

// MachineSpec returns a machine type's family, vCPUs and memory (GiB), and whether it's custom.
func MachineSpec(t string) (family string, cpus, ram float64, custom, ok bool) {
	if m := predefined.FindStringSubmatch(t); m != nil {
		n, _ := strconv.ParseFloat(m[3], 64)
		return m[1], n, n * ramPerCPU[m[1]][m[2]], false, true
	}
	if m := customType.FindStringSubmatch(t); m != nil && m[4] == "" {
		fam := m[1]
		if fam == "" {
			fam = "n1"
		}
		n, _ := strconv.ParseFloat(m[2], 64)
		mb, _ := strconv.ParseFloat(m[3], 64)
		return fam, n, mb / 1024, true, true
	}
	return "", 0, 0, false, false // shared-core (e2-medium...), extended memory, or a family gcost doesn't know
}

// vm prices n VMs (n is expected; worstN the most): cores, memory, boot disk.
func (c *priceCtx) vm(label, machine string, n, worstN float64, diskSize float64, diskType string) {
	fam, cpus, ram, custom, ok := MachineSpec(machine)
	_, shared := c.rt.Get("gce.shared."+machine, c.w.Region)
	switch {
	case ok:
		core, mem := "gce."+fam+".core", "gce."+fam+".ram"
		if custom {
			core, mem = "gce."+fam+".custom-core", "gce."+fam+".custom-ram"
		}
		c.charge(fmt.Sprintf("%s: %g × %s, vCPUs", label, n, machine), core, c.w.Region, n*cpus, worstN*cpus, "vCPU")
		c.charge(fmt.Sprintf("%s: %g × %s, memory", label, n, machine), mem, c.w.Region, n*ram, worstN*ram, "GiB")
	case shared:
		c.charge(fmt.Sprintf("%s: %g × %s (shared core)", label, n, machine), "gce.shared."+machine, c.w.Region, n, worstN, "VM")
	default:
		c.unknown = append(c.unknown, "gcost can't size machine type "+machine+" (extended memory, accelerators, or a family it doesn't know)")
	}
	if diskSize > 0 {
		c.charge(fmt.Sprintf("%s: %g × %g GiB %s boot disk", label, n, diskSize, diskType), "gce."+diskType, c.w.Region, n*diskSize, worstN*diskSize, "GiB")
	}
}

// number reads a count; one that doesn't parse makes the command ask.
func (c *priceCtx) number(flag, v string) float64 {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n < 0 {
		c.unknown = append(c.unknown, "the value of "+flag+" ("+v+")")
		return 0
	}
	return n
}

// size reads a size; one that doesn't parse makes the command ask.
func (c *priceCtx) size(flag, v string) float64 {
	n, ok := sizeGiB(v, 1)
	if !ok {
		c.unknown = append(c.unknown, "the value of "+flag+" ("+v+")")
	}
	return n
}

// paidImage: an image with a licence fee gcost has no price for.
func (c *priceCtx) paidImage() {
	img := strings.ToLower(c.g.flag("image") + " " + c.g.flag("image-family") + " " + c.g.flag("image-project") + " " + c.g.flag("image-type"))
	for _, w := range []string{"windows", "rhel", "sles", "suse", "sql-", "ubuntu-pro"} {
		if strings.Contains(img, w) {
			c.missing = append(c.missing, "the licence of a "+strings.TrimSuffix(w, "-")+" image")
			return
		}
	}
}

// gkeWhere resolves a GKE command's location and prices in its region.
func (c *priceCtx) gkeWhere() bool {
	loc, _ := gkeLoc(c.g, c.w)
	if loc == "" {
		c.unknown = append(c.unknown, "the location (no --location, --zone or --region, and gcloud has no compute/zone or compute/region set)")
		return false
	}
	c.w.Region = regionOf(loc)
	return true
}

func (c *priceCtx) needZone() bool {
	if c.w.Zone == "" && c.w.Region == "" {
		c.unknown = append(c.unknown, "the zone (no --zone, and gcloud has no compute/zone set)")
		return false
	}
	return true
}

func priceInstances(c *priceCtx) []string {
	g := c.g
	ns := names(c)
	n := float64(len(ns))
	if v := g.flag("count"); v != "" {
		n = c.number("--count", v)
	}
	c.paidImage()
	if !c.needZone() {
		return ns
	}
	machine := g.flag("machine-type")
	if g.has("custom-cpu") || g.has("custom-memory") {
		cpu, _ := strconv.Atoi(g.flag("custom-cpu"))
		mem, ok := sizeGiB(g.flag("custom-memory"), 1)
		if strings.HasSuffix(g.flag("custom-memory"), "MB") || strings.HasSuffix(g.flag("custom-memory"), "MiB") {
			ok = ok && mem > 0
		}
		fam := g.flag("custom-vm-type")
		if fam == "" {
			fam = "n1"
		}
		if cpu <= 0 || !ok {
			c.unknown = append(c.unknown, "the custom machine's size")
			return ns
		}
		machine = fmt.Sprintf("%s-custom-%d-%d", fam, cpu, int(mem*1024))
	}
	if machine == "" {
		c.unknown = append(c.unknown, "the machine type (no --machine-type; gcloud's default depends on its version)")
		return ns
	}
	size, dtype := 10.0, "pd-ssd"
	if v := g.flag("boot-disk-size"); v != "" {
		size = c.size("--boot-disk-size", v)
	} else {
		c.b.assume("Boot disk size not given: assumed 10 GiB, gcloud's usual default (bigger images need more).")
	}
	if v := g.flag("boot-disk-type"); v != "" {
		dtype = v
	} else {
		c.b.assume("Boot disk type not given: priced as pd-ssd, the dearest of the usual types, so it isn't under-counted.")
	}
	if g.has("create-disk") {
		c.unknown = append(c.unknown, "the extra disks in --create-disk")
	}
	if g.has("accelerator") {
		c.missing = append(c.missing, "GPUs ("+g.flag("accelerator")+")")
	}
	c.vm("VM", machine, n, n, size, dtype)
	if k := len(g.flags["local-ssd"]); k > 0 {
		c.charge(fmt.Sprintf("Local SSD: %g × %d × 375 GiB", n, k), "gce.local-ssd", c.w.Region, n*float64(k)*375, 0, "GiB")
	}
	if !g.has("no-address") {
		c.charge(fmt.Sprintf("External IPv4 address: %g", n), "gce.ip.in-use", c.w.Region, n, 0, "address")
	}
	if strings.EqualFold(g.flag("provisioning-model"), "spot") || g.has("preemptible") {
		c.b.assume("Spot or preemptible: priced at the on-demand rate, an upper bound (Spot prices change and aren't in gcost's table).")
	}
	for i, x := range ns {
		ns[i] = resourceKey("instance", c.w.Project, c.w.Zone, x)
	}
	return ns
}

func priceDisks(c *priceCtx) []string {
	g := c.g
	ns := names(c)
	if !c.needZone() {
		return ns
	}
	if g.has("region") {
		c.missing = append(c.missing, "regional persistent disks")
		return ns
	}
	size, ok := sizeGiB(g.flag("size"), 1)
	if g.flag("size") == "" || !ok {
		c.unknown = append(c.unknown, "the disk's size (no --size: the default depends on the type and image)")
		return ns
	}
	t := g.flag("type")
	if t == "" {
		t = "pd-standard"
	}
	n := float64(len(ns))
	c.charge(fmt.Sprintf("%g × %g GiB %s disk", n, size, t), "gce."+t, c.w.Region, n*size, 0, "GiB")
	for i, x := range ns {
		ns[i] = resourceKey("disk", c.w.Project, c.w.Zone, x)
	}
	return ns
}

func priceAddresses(c *priceCtx) []string {
	ns := names(c)
	n := float64(len(ns))
	c.charge(fmt.Sprintf("%g static IP address, unused (in use on a VM it costs less)", n), "gce.ip.unused", c.w.Region, n, 0, "address")
	for i, x := range ns {
		ns[i] = resourceKey("address", c.w.Project, addressLoc(c.g, c.w), x)
	}
	return ns
}

// nodes returns the expected and most nodes in a node pool, over all its zones.
func (c *priceCtx) nodes() (float64, float64) {
	g := c.g
	per := 3.0
	if v := g.flag("num-nodes"); v != "" {
		per = c.number("--num-nodes", v)
	}
	most := per
	if v := g.flag("max-nodes"); v != "" && g.has("enable-autoscaling") {
		most = math.Max(c.number("--max-nodes", v), per)
	}
	zones := 1.0
	_, regional := gkeLoc(g, c.w)
	if v := g.flag("node-locations"); v != "" {
		zones = float64(len(strings.Split(v, ",")))
	} else if regional {
		zones = 3
		c.b.assume("A regional cluster: --num-nodes is per zone, and a region has 3 zones unless --node-locations says otherwise.")
	}
	return per * zones, most * zones
}

func (c *priceCtx) nodeVMs(label string) {
	g := c.g
	n, most := c.nodes()
	machine := g.flag("machine-type")
	if machine == "" {
		machine = "e2-medium"
		c.b.assume("Machine type not given: GKE's default, e2-medium.")
	}
	size := 100.0
	if v := g.flag("disk-size"); v != "" {
		size = c.size("--disk-size", v)
	}
	if g.has("accelerator") {
		c.missing = append(c.missing, "GPUs ("+g.flag("accelerator")+")")
	}
	c.paidImage()
	if g.has("spot") || g.has("preemptible") {
		c.b.assume("Spot or preemptible nodes: priced at the on-demand rate, an upper bound.")
	}
	dtype := g.flag("disk-type")
	if dtype == "" {
		dtype = "pd-balanced"
	}
	c.vm(label, machine, n, most, size, dtype)
}

func priceCluster(c *priceCtx) []string {
	ns := names(c)
	if !c.gkeWhere() {
		return ns
	}
	c.charge("GKE cluster management fee", "gke.cluster-fee", "global", float64(len(ns)), 0, "cluster")
	c.b.assume("GKE's free tier ($74.40 a month, one zonal or Autopilot cluster per billing account) isn't subtracted: gcost can't see whether it's used.")
	if c.g.path[len(c.g.path)-1] == "create-auto" {
		c.unknown = append(c.unknown, "what Autopilot bills for the pods you run (per pod resource request)")
	} else {
		c.nodeVMs("Nodes")
	}
	loc, _ := gkeLoc(c.g, c.w)
	for i, x := range ns {
		ns[i] = resourceKey("cluster", c.w.Project, loc, x)
	}
	return ns
}

func priceNodePool(c *priceCtx) []string {
	ns := names(c)
	if !c.gkeWhere() {
		return ns
	}
	c.nodeVMs("Nodes")
	loc, _ := gkeLoc(c.g, c.w)
	for i, x := range ns {
		ns[i] = resourceKey("node-pool", c.w.Project, loc, c.g.flag("cluster")+"/"+x)
	}
	return ns
}

var sqlCustom = regexp.MustCompile(`^db-custom-(\d+)-(\d+)$`)

func priceSQL(c *priceCtx) []string {
	g := c.g
	ns := names(c)
	if c.w.Region == "" {
		c.unknown = append(c.unknown, "the region (no --region, and gcloud has no compute/region set)")
		return ns
	}
	if v := strings.ToUpper(g.flag("database-version")); strings.HasPrefix(v, "SQLSERVER") {
		c.missing = append(c.missing, "SQL Server licences")
	}
	var cpus, ram float64
	if m := sqlCustom.FindStringSubmatch(g.flag("tier")); m != nil {
		cpus, _ = strconv.ParseFloat(m[1], 64)
		mb, _ := strconv.ParseFloat(m[2], 64)
		ram = mb / 1024
	} else if g.flag("tier") == "" && g.has("cpu") && g.has("memory") {
		cpus = c.number("--cpu", g.flag("cpu"))
		ram = c.size("--memory", g.flag("memory"))
	}
	if cpus <= 0 || ram <= 0 {
		c.unknown = append(c.unknown, "the instance's size (gcost prices db-custom-CPUS-MiB tiers or --cpu and --memory; shared-core and Enterprise Plus tiers aren't in its table)")
		return ns
	}
	if e := strings.ToLower(g.flag("edition")); e != "" && e != "enterprise" {
		c.missing = append(c.missing, "Cloud SQL "+e+" edition")
		return ns
	}
	ha := strings.EqualFold(g.flag("availability-type"), "regional")
	sfx, what := "", "zonal"
	if ha {
		sfx, what = ".ha", "high availability"
	}
	c.charge(fmt.Sprintf("Cloud SQL vCPUs (%s): %g", what, cpus), "sql.enterprise.core"+sfx, c.w.Region, cpus, 0, "vCPU")
	c.charge(fmt.Sprintf("Cloud SQL memory (%s): %g GiB", what, ram), "sql.enterprise.ram"+sfx, c.w.Region, ram, 0, "GiB")
	size := 10.0
	if v := g.flag("storage-size"); v != "" {
		size = c.size("--storage-size", v)
	} else {
		c.b.assume("Storage size not given: Cloud SQL's 10 GB minimum. With automatic storage increases on (the default), it grows and costs more.")
	}
	st := "ssd"
	if strings.EqualFold(g.flag("storage-type"), "HDD") {
		st = "hdd"
	}
	c.charge(fmt.Sprintf("Cloud SQL %s storage (%s): %g GiB", strings.ToUpper(st), what, size), "sql."+st+sfx, c.w.Region, size, 0, "GiB")
	c.b.assume("Backups, network egress and read replicas are billed separately and aren't counted.")
	for i, x := range ns {
		ns[i] = resourceKey("sql", c.w.Project, "-", x) // names are unique in a project
	}
	return ns
}

// SortedMissing is every rate key the table lacks for these commands, for reports.
func SortedMissing(bills []*Bill) []string {
	m := map[string]bool{}
	for _, b := range bills {
		for _, x := range b.Missing {
			m[x] = true
		}
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
