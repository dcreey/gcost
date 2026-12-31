package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Alerts go to Error Reporting: a log entry on stderr, severity ERROR, typed as a
// ReportedErrorEvent, which Error Reporting takes from Cloud Logging and groups. It notifies
// (email, mobile app) when an error group is new, or reopens after it was resolved:
// https://docs.cloud.google.com/error-reporting/docs/formatting-error-messages
// https://docs.cloud.google.com/error-reporting/docs/notifications
//
// Without a stack trace, Error Reporting groups by the message's first three literal tokens and the
// function name (https://docs.cloud.google.com/error-reporting/docs/grouping-errors). Each reason,
// project and month gets its own function name, so each alerts on its own, again each month, and
// again after the owner resolves it.

// Alert reasons: one error group each, per project.
const (
	ReasonBudget     = "budget"      // a budget notification reached its amount
	ReasonUsage      = "usage"       // the usage check's estimate reached the project's budget
	ReasonUsageTotal = "usage-total" // ... reached the total budget (across the listed projects)
	// The usage check's percentage alerts are "at-50pct" and so on.
	ReasonUnlinkFailed = "unlink-failed" // armed, but unlinking failed
)

// alertEvery is how often the same project and reason is logged again while it stays over. A
// repeat in an open group doesn't notify anyone; it only keeps the group's count moving.
// Percentage alerts ("at-50pct") are logged once a month.
const alertEvery = time.Hour

const reportedErrorEvent = "type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent"

// alert writes one Error Reporting entry, unless the same project and reason was alerted within
// alertEvery (by this instance: a new instance may repeat it once, which doesn't notify).
func (h *Handler) alert(project, reason, message string, f map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.Now()
	month := now.In(pacific()).Format("2006-01") // budgets' months are Pacific time
	key := project + "|" + reason + "|" + month
	if t, ok := h.alerted[key]; ok && (strings.HasPrefix(reason, "at-") || now.Sub(t) < alertEvery) {
		return
	}
	if h.alerted == nil {
		h.alerted = map[string]time.Time{}
	}
	h.alerted[key] = now
	version := os.Getenv("K_REVISION") // set by Cloud Run
	if version == "" {
		version = "dev"
	}
	e := map[string]any{
		"severity": "ERROR",
		"@type":    reportedErrorEvent,
		"message":  message,
		"serviceContext": map[string]string{
			"service": "killswitch",
			"version": version,
		},
		"context": map[string]any{
			"reportLocation": map[string]any{
				"filePath":   "killswitch/" + reason + ".go",
				"lineNumber": 1,
				// One group per reason, project and month: a new month is a new group, so it
				// notifies again.
				"functionName": "killswitch." + reason + "." + project + "." + month,
			},
		},
		"project": project,
		"reason":  reason,
		"mode":    h.Mode,
	}
	for k, v := range f {
		if _, taken := e[k]; !taken {
			e[k] = v
		}
	}
	b, _ := json.Marshal(e)
	w := h.Err
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintln(w, string(b))
}

// metricNames are the short names alert messages use.
var metricNames = map[string]string{
	"storage.googleapis.com/api/request_count":               "storage requests",
	"storage.googleapis.com/network/sent_bytes_count":        "storage egress",
	"run.googleapis.com/container/billable_instance_time":    "Cloud Run instances",
	"run.googleapis.com/request_count":                       "Cloud Run requests",
	"bigquery.googleapis.com/query/scanned_bytes_billed":     "BigQuery scans",
	"compute.googleapis.com/instance/uptime":                 "Compute Engine",
	"compute.googleapis.com/instance/disk/provisioning/size": "persistent disks",
	"cloudsql.googleapis.com/database/disk/quota":            "Cloud SQL storage",
	"cloudsql.googleapis.com/database/cpu/reserved_cores":    "Cloud SQL CPU",
	"cloudsql.googleapis.com/database/memory/quota":          "Cloud SQL memory",
}

// breakdown is "storage requests $5.90, Cloud Run requests $0.30", largest first.
func breakdown(by map[string]float64) string { return formatAmounts(by, metricNames) }

func formatAmounts(by map[string]float64, names map[string]string) string {
	type kv struct {
		k string
		v float64
	}
	var xs []kv
	for k, v := range by {
		xs = append(xs, kv{k, v})
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].v > xs[j].v || xs[i].v == xs[j].v && xs[i].k < xs[j].k })
	var parts []string
	for _, x := range xs {
		name := names[x.k]
		if name == "" {
			name = x.k
		}
		parts = append(parts, fmt.Sprintf("%s $%.2f", name, x.v))
	}
	return strings.Join(parts, ", ")
}
