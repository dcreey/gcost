package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The December 2026 incident, replayed: a project started writing to an Archive bucket at about
// 85,000 WriteObject calls an hour and kept going (685,682 writes on 23 Dec, $34 on the bill).
// Budget messages hadn't arrived a day later; the usage metrics showed it within minutes.
//
// incidentMonitoring answers timeSeries.list the way Monitoring does for a counter: the writes in
// [start, end], one point, the rate integrated over the overlap with the incident.
type incidentMonitoring struct {
	from    time.Time
	perHour float64
}

func (m incidentMonitoring) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	start, _ := time.Parse(time.RFC3339, q.Get("interval.startTime"))
	end, _ := time.Parse(time.RFC3339, q.Get("interval.endTime"))
	if q.Get("filter") != `metric.type="storage.googleapis.com/api/request_count"` || !strings.HasSuffix(r.URL.Path, "/projects/p1/timeSeries") {
		fmt.Fprint(w, `{}`)
		return
	}
	a := start
	if m.from.After(a) {
		a = m.from
	}
	v := 0.0
	if end.After(a) {
		v = end.Sub(a).Hours() * m.perHour
	}
	fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{"method":"WriteObject"}},"points":[{"interval":{"startTime":%q,"endTime":%q},"value":{"int64Value":"%d"}}]}]}`,
		start.Format(time.RFC3339), end.Format(time.RFC3339), int64(v))
}

// replay runs the 15-minute checks from the start of the incident and returns the first check
// that would switch p1 off, and why.
func replay(t *testing.T, cfg func(*CheckConfig), hourlyMTD bool) (time.Duration, string) {
	t.Helper()
	from := time.Date(2026, 12, 23, 14, 2, 0, 0, time.UTC) // 06:02 Pacific, between two checks
	srv := httptest.NewServer(incidentMonitoring{from: from, perHour: 85_000})
	t.Cleanup(srv.Close)
	h, g, _ := setup(t, "dry-run")
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Checks = &CheckConfig{Monitoring: srv.URL, Burn: 2, Factor: 2, Interval: 15 * time.Minute, RunVCPU: 1, RunGiB: 1,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10}}
	cfg(h.Checks)
	for at := from.Truncate(15 * time.Minute).Add(15 * time.Minute); at.Before(from.Add(4 * time.Hour)); at = at.Add(15 * time.Minute) {
		if hourlyMTD && at.Sub(at.Truncate(time.Hour)) >= h.Checks.Interval {
			// The old behaviour, for comparison: month to date (and so the projection) only on
			// the first check of the hour. Modelled by a budget and factor no figure can reach.
			b, f := h.Checks.Budget, h.Checks.Factor
			h.Checks.Budget, h.Checks.Factor = map[string]float64{"p1": 1e12}, 1e12
			h.Now = func() time.Time { return at }
			h.Check()
			h.Checks.Budget, h.Checks.Factor = b, f
		} else {
			h.Now = func() time.Time { return at }
			h.Check()
		}
		if len(g.calls) > 0 {
			for _, a := range alerts(t, logs.String()) {
				if group(a) == "killswitch.usage.p1" {
					return at.Sub(from), a["message"].(string)
				}
			}
			t.Fatalf("billing read without an alert: %v\n%s", g.calls, logs.String())
		}
	}
	return 0, ""
}

func TestIncidentReplay(t *testing.T) {
	after, msg := replay(t, func(*CheckConfig) {}, false)
	t.Logf("now: alert %v after the writes began: %s", after, msg)
	if after == 0 || after > 15*time.Minute {
		t.Fatalf("no alert on the first check: %v %q", after, msg)
	}
	if !strings.Contains(msg, "projected month") {
		t.Errorf("expected the projection to fire first: %s", msg)
	}

	// The burn limit alone (projection and budget out of reach) fires on the second check.
	after, msg = replay(t, func(c *CheckConfig) { c.Factor = 1e12; c.Budget["p1"] = 1e12 }, false)
	t.Logf("burn limit only: alert %v after: %s", after, msg)
	if after == 0 || after > 30*time.Minute || !strings.Contains(msg, "over the burn limit $2.00") {
		t.Fatalf("burn: %v %q", after, msg)
	}

	// Before this change ($5 burn limit, month to date once an hour) it took far longer.
	after, msg = replay(t, func(c *CheckConfig) { c.Burn = 5 }, true)
	t.Logf("old settings: alert %v after: %s", after, msg)
	if after <= 30*time.Minute {
		t.Fatalf("old settings fired too soon to be a fair comparison: %v", after)
	}
}
