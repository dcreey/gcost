package estimate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/rates"
)

// What each bq command costs, by kind:
//   - free: reads and deletes, priced at $0 and passed silently
//   - query: priced from a dry run
//   - ask: makes or changes something billed that gcost can't price (data loaded or copied, files
//     written to Cloud Storage, reservations, scheduled queries)
//
// Anything else is unpriced: it runs, with a note.
var bqKinds = map[string]string{
	"ls": "free", "show": "free", "head": "free", "help": "free", "version": "free", "wait": "free", "info": "free",
	"cancel": "free", "rm": "free", "init": "free", "mkdef": "free", "get-iam-policy": "free", "set-iam-policy": "free",
	"add-iam-policy-binding": "free", "remove-iam-policy-binding": "free",
	"query": "query", "mk": "mk",
	"load": "ask", "cp": "ask", "extract": "ask", "insert": "ask", "update": "ask", "partition": "ask", "shell": "ask", "truncate": "ask",
}

// mk flags that make something billed.
var bqBilledMk = []string{"reservation", "capacity_commitment", "reservation_assignment", "bi_reservation", "transfer_config",
	"transfer_run", "connection", "materialized_view", "data_source"}

// bq flags that take a value (written --flag value as well as --flag=value).
var bqValueFlags = map[string]bool{}

func init() {
	for _, f := range strings.Fields(`project_id location dataset_id format api apilog bigqueryrc credential_file flagfile
		job_id max_rows_per_request job_property destination_table parameter maximum_bytes_billed label schedule display_name
		target_dataset max_rows n start_row s udf_resource time_partitioning_type time_partitioning_field
		time_partitioning_expiration clustering_fields destination_kms_key request_id connection_property
		external_table_definition min_completion_ratio range_partitioning schema_update_option
		script_statement_timeout_ms reservation_id job_timeout_ms session_id max_results page_token filter
		selected_fields c schema description expiration default_table_expiration default_partition_expiration
		view materialized_view source_format field_delimiter skip_leading_rows max_bad_records encoding
		destination_format compression transfer_location transfer_config_name ca_certificates_file
		httplib2_debuglevel discovery_file service_account service_account_credential_file trace`) {
		bqValueFlags[f] = true
	}
}

// bqArgs is a bq command split up.
type bqArgs struct {
	global, flags []string          // as --name=value
	vals          map[string]string // every flag's value, by name
	cmd           string
	pos           []string
	unclear       []string
}

func parseBQ(argv []string) bqArgs {
	a := bqArgs{vals: map[string]string{}}
	words := argv[1:]
	for i := 0; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") || w == "-" {
			if a.cmd == "" {
				a.cmd = w
			} else {
				a.pos = append(a.pos, w)
			}
			continue
		}
		name, val, has := strings.Cut(strings.TrimLeft(w, "-"), "=")
		if !has {
			switch {
			case bqValueFlags[name] && i+1 < len(words):
				i++
				val = words[i]
			case bqValueFlags[name]:
				a.unclear = append(a.unclear, w)
			case strings.HasPrefix(name, "no"):
				val = "false"
				name = strings.TrimPrefix(name, "no")
			default:
				// A flag gcost doesn't know, followed by a word: is the word its value, or the
				// command (before it) or an argument? Either way gcost can't tell what runs.
				val = "true"
				if i+1 < len(words) && !strings.HasPrefix(words[i+1], "-") && !knownBool(name) {
					a.unclear = append(a.unclear, w+" "+words[i+1])
				}
			}
		}
		a.vals[name] = val
		kv := "--" + name + "=" + val
		if a.cmd == "" {
			a.global = append(a.global, kv)
		} else {
			a.flags = append(a.flags, kv)
		}
	}
	return a
}

func knownBool(name string) bool {
	switch name {
	case "use_legacy_sql", "dry_run", "batch", "append_table", "replace", "allow_large_results", "flatten_results",
		"use_cache", "require_cache", "create_session", "sync", "synchronous_mode", "quiet", "q", "headless", "debug_mode",
		"f", "force", "r", "recursive", "t", "d", "a", "all", "j", "jobs", "p", "projects", "m", "models", "routines",
		"datasets", "table", "dataset", "if_exists", "ignore_unknown_values", "autodetect", "enable_gdrive", "use_gce_service_account":
		return true
	}
	return false
}

// keep returns the flags gcost passes on to its dry run: those that say how to read the query
// and where it runs.
func keep(flags []string) []string {
	var out []string
	for _, f := range flags {
		name, _, _ := strings.Cut(strings.TrimPrefix(f, "--"), "=")
		switch name {
		case "project_id", "location", "dataset_id", "use_legacy_sql", "parameter", "api":
			out = append(out, f)
		}
	}
	return out
}

// BQKind is how gcost treats a bq command, without any lookup: free, query, mk, ask or unpriced.
func BQKind(argv []string) string { return bqKind(parseBQ(argv)) }

func bqKind(a bqArgs) string {
	k := bqKinds[a.cmd]
	if a.cmd == "" {
		k = "free" // bq alone, or bq --help
	}
	if len(a.unclear) > 0 {
		return "ask" // gcost can't tell which command this is, or what it's given
	}
	if _, ok := a.vals["flagfile"]; ok && !(k == "query" && len(a.pos) == 0) {
		return "ask" // the file may hold the command or more flags
	}
	if k == "" {
		return "unpriced"
	}
	if k == "query" && (a.vals["dry_run"] == "true" || a.vals["dry_run"] == "") && hasFlag(a, "dry_run") {
		return "free" // the person's own dry run
	}
	if k == "mk" {
		for _, f := range bqBilledMk {
			if _, ok := a.vals[f]; ok {
				return "ask"
			}
		}
		return "free"
	}
	return k
}

func hasFlag(a bqArgs, name string) bool { _, ok := a.vals[name]; return ok && a.vals[name] != "false" }

// BigQuery prices a bq command. Queries are priced from `bq query --dry_run` (free), on demand,
// from the rates table; nothing else is looked up.
func (e *Estimator) BigQuery(argv []string, rt *rates.Table) *Bill {
	b := &Bill{Command: strings.Join(argv, " "), Currency: "USD", PricesSource: "gcost's rates table (data/rates.json)"}
	a := parseBQ(argv)
	switch bqKind(a) {
	case "free":
		b.Kind, b.Reason = "free", "a bq read, delete or local command: no charge"
	case "unpriced":
		b.Kind, b.Reason = "unpriced", "gcost doesn't know what `bq "+a.cmd+"` costs"
	case "ask":
		b.Kind, b.Reason = "not-estimated", bqAskReason(a, rt)
	default:
		e.query(b, a, rt)
		return b
	}
	b.finish()
	return b
}

func bqAskReason(a bqArgs, rt *rates.Table) string {
	if len(a.unclear) > 0 {
		return "gcost doesn't know the flag in `" + a.unclear[0] + "`, so it can't tell what this runs"
	}
	if _, ok := a.vals["flagfile"]; ok {
		return "it reads flags from " + a.vals["flagfile"] + ", which gcost doesn't interpret here"
	}
	switch a.cmd {
	case "load", "cp", "partition":
		r := "it adds data to BigQuery, which is stored at a monthly rate on data gcost can't size"
		loc := a.vals["location"]
		if loc == "" {
			loc = "us"
		}
		if s, ok := rt.Get("bq.storage.active-logical", loc); ok {
			r += fmt.Sprintf(" (in %s, about %s per GiB a month while active)", loc, price(s.Price*730))
		} else if s, ok := rt.Get("bq.storage.active-logical", "us"); ok {
			r += fmt.Sprintf(" (in the US, about %s per GiB a month while active)", price(s.Price*730))
		}
		return r
	case "extract":
		return "it writes files to Cloud Storage, whose size, writes and storage gcost can't see"
	case "insert":
		return "streaming inserts are billed per byte, and gcost has no price for them"
	case "shell":
		return "bq shell runs commands gcost can't see"
	case "query":
		return "it creates a scheduled query, which runs and is billed again and again"
	}
	return "it changes a BigQuery resource gcost can't price"
}

const mib = 1 << 20

// analysisPriced: statement types billed at the analysis rate for the bytes they read (DML,
// CTAS) or free (plain DDL). Anything else asks: SCRIPT, CALL, EXPORT_DATA, models, materialized
// views, reservations and capacity commitments, search indexes, an empty type.
var analysisPriced = set("SELECT INSERT UPDATE DELETE MERGE CREATE_TABLE_AS_SELECT TRUNCATE_TABLE CREATE_TABLE " +
	"CREATE_VIEW CREATE_SCHEMA CREATE_FUNCTION CREATE_TABLE_FUNCTION CREATE_PROCEDURE DROP_TABLE DROP_VIEW " +
	"DROP_SCHEMA DROP_FUNCTION DROP_TABLE_FUNCTION DROP_PROCEDURE ALTER_TABLE ALTER_VIEW ALTER_SCHEMA")

func orUnknown(s string) string {
	if s == "" {
		return "statement of unknown type"
	}
	return s
}

func (e *Estimator) query(b *Bill, a bqArgs, rt *rates.Table) {
	if hasFlag(a, "schedule") {
		b.Kind, b.Reason = "not-estimated", bqAskReason(a, rt)
		b.finish()
		return
	}
	b.Kind = "estimated"
	text := strings.Join(a.pos, " ")
	unreadable := ""
	if f := a.vals["flagfile"]; f != "" && text == "" {
		body, err := os.ReadFile(f)
		switch {
		case err != nil:
			unreadable = "the query in " + f + " (gcost can't read the file from here)"
		case strings.Contains("\n"+string(body), "\n-"):
			unreadable = "the query in " + f + " (the file also sets bq flags, which gcost doesn't read)"
		default:
			text = strings.TrimSpace(string(body))
		}
	}
	var mbb int64 = -1
	if v := a.vals["maximum_bytes_billed"]; v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			mbb = n // 0 or less means no limit
		}
	}
	location := a.vals["location"]
	if location == "" {
		location = "us"
	}
	rate, priced := rt.Get("bq.analysis", location)
	tib := func(bytes int64) float64 { return float64(bytes) / (1 << 40) }
	billed := func(bytes int64, tables int) int64 {
		n := max(bytes, int64(max(tables, 1))*10*mib)
		return (n + mib - 1) / mib * mib
	}
	worst := func(why string) {
		b.unresolved(why)
		if mbb >= 0 && priced {
			b.add(Line{What: "Query, up to --maximum_bytes_billed", Count: 0, WorstCount: tib(billed(mbb, 1)), Unit: "TiB", UnitPrice: rate.Price, Source: rate.Source})
		} else {
			b.Kind, b.Reason = "not-estimated", why+"; add --maximum_bytes_billed to cap it"
		}
	}
	var d *facts.DryRun
	var err error
	switch {
	case unreadable != "":
		worst(unreadable)
	case text == "":
		worst("the query (it comes from stdin, which gcost can't read without taking it from bq)")
	case e.Ov.Unexpanded && strings.ContainsAny(text, "$`"):
		// Seen before the shell runs it: $X or `...` may still expand (and a quoted `table`
		// can't be told apart). Through the wrapper the text is final, and this doesn't apply.
		worst("the query `" + text + "` (it has $ or `, which the shell may still expand)")
	default:
		d, err = e.F.DryRun(facts.DryRunArgs(keep(a.global), keep(a.flags), text))
		if err != nil {
			b.warn("bq's dry run didn't answer: " + err.Error())
			worst("how much the query reads (the dry run failed)")
		}
	}
	if d != nil {
		if d.Location != "" {
			location = d.Location
			rate, priced = rt.Get("bq.analysis", location)
		}
		if d.From != "" {
			b.assume("The dry run is " + d.From + " (GCOST_CACHE_TTL; --refresh looks again).")
			b.lower(Medium)
		}
		switch {
		case !priced:
			b.Kind, b.Reason = "not-estimated", "gcost has no BigQuery on-demand price for location "+location+" in its rates table"
		case !analysisPriced[d.Statement]:
			worst("the cost of a " + orUnknown(d.Statement) + " (it may run more than the dry run shows, or be billed at another rate)")
		case d.Accuracy == "LOWER_BOUND" || d.Accuracy == "UNKNOWN":
			worst("how much the query reads (the dry run gives only a " + strings.ToLower(d.Accuracy) + " figure)")
		case d.Bytes == 0 && d.Tables > 0:
			worst("how much the query reads (the dry run said 0 bytes, as it does for tables with row-level security and some external tables)")
		default:
			n := billed(d.Bytes, d.Tables)
			b.add(Line{What: fmt.Sprintf("Query: %s scanned, billed as %s (10 MB minimum per table)", HumanBytes(d.Bytes), HumanBytes(n)),
				Count: tib(n), Unit: "TiB", UnitPrice: rate.Price, SKU: rate.SKU, Source: rate.Source})
		}
		switch {
		case d.Statement == "CREATE_TABLE_AS_SELECT" || a.vals["destination_table"] != "":
			b.assume("The result is kept as a table, which is then billed for storage every month (not counted here).")
		case d.Statement == "INSERT" || d.Statement == "UPDATE" || d.Statement == "DELETE" || d.Statement == "MERGE":
			b.assume("DML: billed for the bytes it reads, as priced; the rows it writes change the table's stored size.")
		}
	}
	if priced {
		b.assume(fmt.Sprintf("On-demand pricing (%s per TiB in %s, %s). The first %.0f TiB a month is free, but gcost can't see how much of it is used, so it's not subtracted.", Money(rate.Price), location, rate.Source, rate.Free))
	}
	b.assume("Projects on reservations or editions pay for slots instead, so this per-query price is an upper bound for them.")
	if strings.Contains(strings.ToUpper(text), "LIMIT") {
		b.assume("LIMIT doesn't reduce the bytes a query reads, or its cost.")
	}
	if mbb < 0 {
		b.assume("Add --maximum_bytes_billed: BigQuery then refuses to run the query if it would read more, which caps the cost.")
	}
	proj := a.vals["project_id"]
	if d != nil {
		proj = d.Project
	}
	// The hash of the exact text: the canonical command is redacted, and two queries must never
	// share an approval.
	h := sha256.Sum256([]byte(text))
	b.Key = "project=" + proj + " location=" + strings.ToLower(location) + " query=" + hex.EncodeToString(h[:6])
	b.finish()
	if b.Kind == "estimated" && math.IsNaN(b.Expected) {
		b.Kind = "not-estimated"
	}
}
